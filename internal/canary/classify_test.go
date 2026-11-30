package canary

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/chimera/chimera/internal/providers/webapi"
)

// Every row below is either a real error string observed live on 2026-12-01
// (after two weeks unattended, 1 of 7 browserless providers worked; classes
// as root-caused live that day) or the
// exact error value the transport builds for that answer. Each real failure is
// tested twice: as the typed error the transport returns, and flattened to
// text, because the gateway and the logs only ever see the text.
func TestClassify(t *testing.T) {
	glm10061 := `{"status":10061,"message":"当前访客资源不足，请登录后再试"}`
	geminiE4 := `)]}' 104 [["wrb.fr",null,null,null,null,[3]],["di",57],["af.httprm",56,"-3170316707013536716",0]] 25 [["e",4,null,null,140]]`

	cases := []struct {
		name string
		err  error
		want Class
	}{
		{"nil", nil, OK},

		// ── session expired ───────────────────────────────────────────
		{"deepseek 40003 flattened (pre-fix shape)", errors.New("deepseek error 40003: INVALID_TOKEN"), SessionExpired},
		{"deepseek 40003 through the gateway", errors.New("provider error: deepseek error 40003: INVALID_TOKEN"), SessionExpired},
		{"deepseek 40003 typed (post-fix shape)",
			fmt.Errorf("%w: deepseek error 40003: INVALID_TOKEN (re-export with: chimera auth login deepseek)", webapi.ErrSessionExpired), SessionExpired},
		{"kimi refresh 401 typed",
			fmt.Errorf("kimi session rejected (re-export /x/kimi.json): %w",
				fmt.Errorf("%w: refresh rejected (HTTP 401) — re-export the kimi session", webapi.ErrSessionExpired)), SessionExpired},
		{"kimi refresh 401 flattened", errors.New("kimi refresh: HTTP 401: "), SessionExpired},
		{"bare HTTPError 401", &webapi.HTTPError{Status: 401, Body: `{"detail":"nope"}`}, SessionExpired},
		{"gemini nonce missing", errors.New("no SNlM0e on /app — jar not authenticated (re-export the session) or page changed"), SessionExpired},
		{"chatgpt session endpoint error", fmt.Errorf("%w: session endpoint reported %q", webapi.ErrSessionExpired, "RefreshAccessTokenError"), SessionExpired},
		// GLM's 429 guest wall: root-caused live to a token with
		// is_guest=true — a session problem, not a rate limit, and not drift.
		{"glm guest wall 429 typed (not rate_limited)", &webapi.HTTPError{Status: 429, Body: glm10061}, SessionExpired},
		{"glm guest wall flattened", errors.New("HTTP 429: " + glm10061), SessionExpired},
		// Gemini's /app redirected to sign-in (post-fix transport shape).
		{"gemini signin redirect typed", fmt.Errorf("%w: /app redirected to accounts.google.com/v3/signin/identifier", webapi.ErrSessionExpired), SessionExpired},
		{"gemini signin redirect flattened", errors.New("gemini: /app redirected to https://accounts.google.com/v3/signin/identifier?continue=..."), SessionExpired},

		// ── entitlement: session alive, plan does not include the mode ─
		{"grok model not found (transport shape)",
			errors.New(`grok model unavailable for this account (modeId "see GROK_WEB_MODEL"?): Model is not found`), Entitlement},
		{"grok 403 body with code 7 model not found (not session_expired)",
			&webapi.HTTPError{Status: 403, Body: `{"error":{"code":7,"message":"Model is not found"}}`}, Entitlement},

		// ── protocol drift: session alive, request rejected ───────────
		// A bare [["e",…]] frame with no session evidence: the canary only
		// reaches a turn after the session check passed, so it is drift.
		{"gemini 400 error frame", &webapi.HTTPError{Status: 400, Body: geminiE4}, ProtocolDrift},
		{"gemini 400 flattened", errors.New("HTTP 400: " + geminiE4), ProtocolDrift},
		{"pow failed", fmt.Errorf("%w: sentinel difficulty 0x00 unsolved", webapi.ErrPowFailed), ProtocolDrift},
		{"bare HTTPError 400", &webapi.HTTPError{Status: 400, Body: `{}`}, ProtocolDrift},
		{"bare HTTPError 422", &webapi.HTTPError{Status: 422, Body: `invalid type: string, expected u32`}, ProtocolDrift},
		{"unexpected content type", errors.New(`unexpected content-type "application/json": {}`), ProtocolDrift},
		{"empty answer", errors.New("deepseek returned an empty response (thinking=false; set DEEPSEEK_SSE_DUMP to capture the wire)"), ProtocolDrift},
		{"unknown text", errors.New("something nobody has seen before"), ProtocolDrift},

		// ── WAF / captcha ─────────────────────────────────────────────
		{"qwen baxia typed", fmt.Errorf("%w: FAIL_SYS_USER_VALIDATE RGV587_ERROR", webapi.ErrWAF), WAFChallenge},
		{"qwen baxia flattened", errors.New("waf challenge: FAIL_SYS_USER_VALIDATE RGV587_ERROR"), WAFChallenge},
		{"cloudflare html", fmt.Errorf("%w: completion blocked (HTML, 5123 bytes)", webapi.ErrWAF), WAFChallenge},
		{"google sorry", errors.New("turn rate-walled (google.com/sorry)"), WAFChallenge},

		// ── rate limited ──────────────────────────────────────────────
		{"deepseek too frequent", errors.New("deepseek: Messages too frequent. Try again later. (rate_limit_reached)"), RateLimited},
		{"bare HTTPError 429", &webapi.HTTPError{Status: 429, Body: "slow down"}, RateLimited},
		{"grok usage limit", &webapi.HTTPError{Status: 429, Body: "You've reached your usage limit"}, RateLimited},

		// ── unreachable ───────────────────────────────────────────────
		{"dns", &url.Error{Op: "Post", URL: "https://chat.deepseek.com/api", Err: &net.DNSError{Err: "no such host", Name: "chat.deepseek.com", IsNotFound: true}}, Unreachable},
		{"refused", &url.Error{Op: "Get", URL: "https://www.kimi.ai", Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: connection refused")}}, Unreachable},
		{"network error quoting a rate-limits URL", &url.Error{Op: "Post", URL: "https://grok.com/rest/rate-limits", Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: connection refused")}}, Unreachable},
		{"deadline", fmt.Errorf("glm turn: %w", context.DeadlineExceeded), Unreachable},
		{"flattened i/o timeout", errors.New("kimi turn: read tcp 10.0.0.2:5555->1.2.3.4:443: i/o timeout"), Unreachable},
		{"bad gateway", &webapi.HTTPError{Status: 502, Body: "<bad gateway>"}, Unreachable},
		{"canary timeout", errors.New("no answer within 1m30s (timed out)"), Unreachable},

		// ── no session ────────────────────────────────────────────────
		{"missing file", &fs.PathError{Op: "open", Path: "/a/grok.json", Err: os.ErrNotExist}, NoSession},
		{"empty token", fmt.Errorf("%w: /a/qwen.json: access_token is empty", webapi.ErrNoSession), NoSession},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Classify(tc.err); got != tc.want {
				t.Fatalf("Classify(%v) = %s, want %s", tc.err, got, tc.want)
			}
		})
	}
}

// The typed sentinel beats the text: a wrapped ErrSessionExpired whose text
// happens to mention a rate limit is still a dead session.
func TestClassifySentinelPrecedence(t *testing.T) {
	err := fmt.Errorf("%w: refresh rejected after rate limit", webapi.ErrSessionExpired)
	if got := Classify(err); got != SessionExpired {
		t.Fatalf("got %s", got)
	}
}

func TestHintEveryFailureClassIsActionable(t *testing.T) {
	for _, c := range Classes {
		h := Hint(c, "deepseek")
		if c == OK {
			if h != "" {
				t.Errorf("ok should carry no hint, got %q", h)
			}
			continue
		}
		if h == "" {
			t.Errorf("%s has no hint", c)
		}
	}
	if h := Hint(SessionExpired, "deepseek"); !strings.Contains(h, "chimera auth login deepseek") {
		t.Errorf("session_expired hint must name the re-export command: %q", h)
	}
	if h := Hint(ProtocolDrift, "deepseek"); !strings.Contains(h, "DEEPSEEK_SSE_DUMP") {
		t.Errorf("drift hint should name the wire dump: %q", h)
	}
}

func TestDescribeCarriesReexportForDeepSeek40003(t *testing.T) {
	msg := Describe("deepseek", errors.New("deepseek error 40003: INVALID_TOKEN"))
	for _, want := range []string{"session_expired", "40003", "chimera auth login deepseek"} {
		if !strings.Contains(msg, want) {
			t.Errorf("Describe = %q, missing %q", msg, want)
		}
	}
}
