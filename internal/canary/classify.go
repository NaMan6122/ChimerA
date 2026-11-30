// Package canary answers one question per provider — "does a real turn work
// right now, and if not, why?" — and owns the small, fixed vocabulary that
// answer is expressed in.
//
// The vocabulary is shared: `chimera canary`, `chimera doctor --probe` and the
// gateway's error path all classify provider failures with Classify, so a dead
// session reads as session_expired everywhere instead of a generic
// provider_error in one place and "OK" in another.
package canary

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"regexp"
	"strconv"
	"strings"

	"github.com/chimera/chimera/internal/providers/webapi"
)

// Class is the outcome of one canary probe (or the class of one provider
// failure). The set is closed: dashboards and alerts key on these strings.
type Class string

const (
	// OK: a real turn came back with content (and, with --continuity, the
	// upstream thread remembered the previous turn).
	OK Class = "ok"
	// SessionExpired: the stored credential was rejected — or is a guest
	// (visitor) credential that can never chat. Fix: re-export it.
	SessionExpired Class = "session_expired"
	// ProtocolDrift: the session looks alive, but the vendor rejected or
	// garbled the request — its web protocol moved under the transport. This
	// is also the catch-all for "the vendor answered, but not in a shape we
	// recognize", because a network failure and a credential failure are both
	// detectable and anything else is an engineering problem.
	ProtocolDrift Class = "protocol_drift"
	// Entitlement: the session is alive, but the account's plan does not
	// include what was asked for (grok's "Model is not found" for a mode that
	// is locked behind SuperGrok on a free account). Fix: pick a model the
	// plan includes, or upgrade the plan — re-exporting changes nothing.
	Entitlement Class = "entitlement"
	// WAFChallenge: an anti-bot wall (captcha, Cloudflare, Alibaba baxia,
	// google.com/sorry) answered instead of the API.
	WAFChallenge Class = "waf_challenge"
	// RateLimited: the account is being throttled. Wait, then retry.
	RateLimited Class = "rate_limited"
	// Unreachable: the vendor could not be reached at all (DNS, TCP, TLS,
	// timeout, 5xx gateway errors).
	Unreachable Class = "unreachable"
	// NoSession: there is no usable session file for the provider.
	NoSession Class = "no_session"
)

// Classes lists every class in a stable order (for metrics that set one gauge
// per class and for docs).
var Classes = []Class{OK, SessionExpired, ProtocolDrift, Entitlement, WAFChallenge, RateLimited, Unreachable, NoSession}

// IsClass reports whether c is one of Classes.
func IsClass(c Class) bool {
	for _, k := range Classes {
		if k == c {
			return true
		}
	}
	return false
}

// Markers are matched against the lower-cased error text. They exist because
// many failures cross package boundaries flattened to a string (the gateway
// error path, a %v wrap, a vendor message embedded in an HTTP body), so the
// sentinel chain alone cannot be trusted to survive.
//
// Order matters and is fixed by the real failures they were written from
// (2026-12-01, root-caused live):
//   - entitlement before session and before the status: grok's locked mode
//     answers 403 "Model is not found", and a bare 403 reads as a credential
//     verdict.
//   - GLM's 429 {"status":10061,"message":"当前访客资源不足，请登录后再试"} is a
//     SESSION problem, not a rate limit: the stored token carries
//     is_guest=true (a visitor session), so the turn is refused even though
//     the token refresh one call earlier succeeded. Session markers are
//     therefore checked before the 429 status.
//   - gemini's 400 [["e",4,…]] turned out to be an expired jar whose /app
//     request was redirected to the sign-in page (which also carries an
//     SNlM0e, so the nonce check passed). The transport now reports that
//     redirect as ErrSessionExpired; a bare [["e",…]] frame with no other
//     evidence stays protocol_drift, because the canary only reaches a turn
//     after the session check passed.
var (
	entitlementMarkers = []string{
		"model is not found", // grok 403: mode locked behind SuperGrok on a free account
		"model not found",
		"model unavailable for this account",
	}
	driftMarkers = []string{
		`[["e",`, // gemini StreamGenerate error frame, e.g. [["e",4,null,null,140]]
		"unexpected content-type",
		"non-json",
		"empty response",
		"no conversation and no content",
		"no element found for selectors", // DOM transports: the UI moved
	}
	sessionMarkers = []string{
		"invalid_token", // deepseek 40003
		"missing_token",
		"token_expired",
		"token expired",
		"token-expired",
		"session expired",
		"session_expired",
		"authorization failed",
		"no snlm0e", // gemini: /app served without the nonce = jar not authenticated
		"not login",
		"unauthorized",
		`"status":10061`, // glm: guest (is_guest=true) session refused a turn
		"访客",             // glm: "visitor" — same wall, message form
		"请登录",            // "please log in"
		"is_guest",
		"accounts.google.com/v3/signin", // gemini: /app redirected to sign-in
	}
	wafMarkers = []string{
		"waf challenge",
		"rgv587",                 // alibaba baxia (qwen)
		"fail_sys_user_validate", // alibaba baxia (qwen)
		"captcha",
		"anti-bot",
		"cf-chl",
		"just a moment", // cloudflare interstitial title
		"google.com/sorry",
	}
	rateMarkers = []string{
		"too frequent", // deepseek "Messages too frequent. Try again later."
		"rate_limit",
		"rate limit",
		"too many requests",
		"usage limit",
		"usage quota",
	}
	unreachableMarkers = []string{
		"no such host",
		"connection refused",
		"connection reset",
		"network is unreachable",
		"i/o timeout",
		"tls handshake",
		"deadline exceeded",
		"timed out",
		"timeout",
	}
	// httpStatusRe recovers a status from a flattened HTTPError ("HTTP 401: …").
	httpStatusRe = regexp.MustCompile(`\bHTTP (\d{3})\b`)
	// deepseekAuthCodeRe matches deepseek's envelope auth codes when only the
	// text survived ("deepseek error 40003: INVALID_TOKEN").
	deepseekAuthCodeRe = regexp.MustCompile(`deepseek (?:biz )?error 4000[123]\b`)
)

// Classify maps a provider error onto the fixed vocabulary. nil is OK.
//
// Precedence: sentinels from the webapi vocabulary first (the transport knew
// what happened), then text markers (the transport flattened it, or a vendor
// message carries the meaning), then the HTTP status, then network errors.
// Anything left is ProtocolDrift: the vendor answered and we did not
// understand it.
func Classify(err error) Class {
	if err == nil {
		return OK
	}
	var gerr *GatewayError
	if errors.As(err, &gerr) && gerr.Class != "" {
		return gerr.Class // already classified by (or on the way to) the gateway
	}
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, webapi.ErrNoSession):
		return NoSession
	case errors.Is(err, webapi.ErrSessionExpired):
		return SessionExpired
	case errors.Is(err, webapi.ErrWAF):
		return WAFChallenge
	case errors.Is(err, webapi.ErrPowFailed):
		// The proof of work is protocol: a solver the server rejects means
		// the algorithm or its parameters moved.
		return ProtocolDrift
	}

	// A transport-level failure (DNS, dial, TLS, read timeout) never reached
	// the vendor's application, so its text — which quotes the URL, e.g.
	// grok's /rest/rate-limits — must not be marker-matched.
	var ne net.Error
	if errors.As(err, &ne) || errors.Is(err, context.DeadlineExceeded) {
		return Unreachable
	}

	text := err.Error()
	lower := strings.ToLower(text)
	if c, ok := classifyText(lower); ok {
		return c
	}

	status := 0
	var he *webapi.HTTPError
	if errors.As(err, &he) {
		status = he.Status
	} else if m := httpStatusRe.FindStringSubmatch(text); m != nil {
		status, _ = strconv.Atoi(m[1])
	}
	if status != 0 {
		return classifyStatus(status)
	}

	if containsAny(lower, unreachableMarkers) {
		return Unreachable
	}
	return ProtocolDrift
}

// classifyText applies the marker tables in precedence order.
func classifyText(lower string) (Class, bool) {
	switch {
	case containsAny(lower, entitlementMarkers):
		return Entitlement, true
	case containsAny(lower, wafMarkers):
		return WAFChallenge, true
	case deepseekAuthCodeRe.MatchString(lower), containsAny(lower, sessionMarkers):
		return SessionExpired, true
	case containsAny(lower, driftMarkers):
		return ProtocolDrift, true
	case containsAny(lower, rateMarkers):
		return RateLimited, true
	}
	return "", false
}

// classifyStatus maps a bare HTTP status with no telling body.
func classifyStatus(status int) Class {
	switch {
	case status == 401 || status == 403:
		// A JSON 401/403 is a credential verdict; HTML walls were already
		// turned into ErrWAF by the transports.
		return SessionExpired
	case status == 429:
		return RateLimited
	case status == 408 || status == 502 || status == 503 || status == 504 || status >= 520:
		return Unreachable
	case status >= 400:
		// 400/404/405/409/415/422/500: the endpoint exists and refused the
		// request we built — the shape moved.
		return ProtocolDrift
	}
	return ProtocolDrift
}

func containsAny(s string, needles []string) bool {
	for _, n := range needles {
		if strings.Contains(s, n) {
			return true
		}
	}
	return false
}

// dumpEnv names the wire-capture switch per transport, for drift hints.
var dumpEnv = map[string]string{
	"chatgpt":  "CHATGPT_DUMP",
	"deepseek": "DEEPSEEK_SSE_DUMP",
	"qwen":     "QWEN_DUMP",
	"gemini":   "GEMINI_DUMP",
	"grok":     "GROK_DUMP",
	"glm":      "GLM_DUMP",
	"kimi":     "KIMI_DUMP",
}

// Hint is the concrete next action for a class. Empty for OK.
func Hint(c Class, provider string) string {
	switch c {
	case SessionExpired:
		return "re-export the session: chimera auth login " + provider
	case NoSession:
		return "log in first: chimera auth login " + provider
	case WAFChallenge:
		return "clear the human check in a browser: chimera auth verify " + provider
	case RateLimited:
		return "the account is throttled — wait, then retry; reduce traffic on this account"
	case Unreachable:
		return "the vendor did not answer — check connectivity, then retry"
	case ProtocolDrift:
		h := "the session looks alive but the vendor rejected the request shape — upgrade chimera or report it"
		if env, ok := dumpEnv[provider]; ok {
			h += " (capture the wire with " + env + "=<file>)"
		}
		return h
	case Entitlement:
		return "the account's plan does not include the requested model/mode — select one it includes (" +
			strings.ToUpper(provider) + "_WEB_MODEL) or upgrade the plan; re-exporting will not help"
	}
	return ""
}

// Describe renders a provider failure for an API client or a log line: the
// class, the error, and the next action. It is what turns a generic
// "provider error: deepseek error 40003: INVALID_TOKEN" into a message that
// says to re-export the session.
func Describe(provider string, err error) string {
	c := Classify(err)
	msg := "provider error (" + string(c) + "): " + err.Error()
	if h := Hint(c, provider); h != "" {
		msg += " — " + h
	}
	return msg
}
