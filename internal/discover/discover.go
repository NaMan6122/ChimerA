// Package discover finds Chimera gateways listening on this machine and works
// out what each one serves. It is shared by every client binary (chimera-chat,
// chimera-ask, `chimera ask`) and is stdlib-only on purpose: a client that
// links it must stay small enough to drop into a minimal container.
package discover

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// Backend is one discovered gateway: where it listens and what it serves.
type Backend struct {
	Provider string `json:"provider"` // chatgpt | deepseek | qwen | ...
	BaseURL  string `json:"base_url"`
	// Model is the id the chat opens with; Models is everything the gateway
	// serves. They differ on a pooled gateway (PROVIDER=all), which lists one
	// model per provider.
	Model  string   `json:"model"`
	Models []string `json:"models,omitempty"`
	// Owners runs parallel to Models: the gateway's own claim about which
	// provider each id belongs to, which is the only answer that survives a
	// pooled gateway serving several.
	Owners []string `json:"owners,omitempty"`
	Up     bool     `json:"up"`
	// Err explains an address that did not answer; Note explains one that
	// answered but could not describe itself (rate limited, token rejected).
	Err  string `json:"err,omitempty"`
	Note string `json:"note,omitempty"`
}

// NormalizeBase turns whatever the user typed into something probeable: a
// scheme-less "127.0.0.1:8010" gets http://, and a bare origin gets the /v1 path
// the gateway serves. Without this url.Parse rejects "127.0.0.1:8010", so the
// address the user named is recorded dead while another gateway is adopted.
func NormalizeBase(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return strings.TrimRight(raw, "/")
	}
	if strings.TrimRight(u.Path, "/") == "" {
		u.Path = "/v1"
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return strings.TrimRight(u.String(), "/")
}

// CanonicalKey is an address's identity for dedupe and comparison. localhost
// and 127.0.0.1 are the same gateway: without this, `-base-url 127.0.0.1:8010`
// is probed twice and then fails to match the row the scan found, so the flag
// silently means nothing.
func CanonicalKey(raw string) string {
	n := NormalizeBase(raw)
	u, err := url.Parse(n)
	if err != nil || u.Host == "" {
		return strings.ToLower(n)
	}
	// Fold only the IPv4 loopback spellings: ::1 is a different listener, and a
	// gateway bound to 127.0.0.1 is genuinely not reachable as [::1].
	host := strings.ToLower(u.Hostname())
	switch host {
	case "127.0.0.1", "0.0.0.0", "localhost.":
		host = "localhost"
	}
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return u.Scheme + "://" + host + ":" + port + strings.TrimRight(u.Path, "/")
}

// ProbeTargets is the set of addresses /backends inspects: the well-known local
// ports plus wherever the session already points. A gateway serves one provider,
// so switching providers means switching addresses — there is no endpoint that
// changes a gateway's provider at runtime.
func ProbeTargets(current string, ports []int) []string {
	seen := map[string]bool{}
	out := []string{}
	add := func(u string) {
		u = NormalizeBase(u)
		if u == "" {
			return
		}
		key := CanonicalKey(u)
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, u)
	}
	add(current)
	for _, p := range ports {
		add(fmt.Sprintf("http://localhost:%d/v1", p))
	}
	return out
}

// Scan probes each base URL in parallel and returns what answered, sorted by
// provider then address. Unreachable targets are included so the user can see
// that port 8010 exists but nothing is listening on it.
func Scan(client *http.Client, baseURLs []string, token string) []Backend {
	var (
		mu   sync.Mutex
		wg   sync.WaitGroup
		list []Backend
	)
	for _, base := range baseURLs {
		wg.Add(1)
		go func(base string) {
			defer wg.Done()
			b := Probe(client, base, token)
			mu.Lock()
			list = append(list, b)
			mu.Unlock()
		}(base)
	}
	wg.Wait()
	sort.Slice(list, func(i, j int) bool {
		if list[i].Up != list[j].Up {
			return list[i].Up
		}
		if list[i].Provider != list[j].Provider {
			return list[i].Provider < list[j].Provider
		}
		return list[i].BaseURL < list[j].BaseURL
	})
	return list
}

// Probe asks one address the two questions a gateway answers on different terms:
// whether anything is listening, and what it serves.
//
// Liveness comes from /health because the gateway leaves that path open. It used
// to come from /v1/models, which sits behind the global limiter (burst 1 per
// RATE_LIMIT_SECONDS) and the quota path — so a single recent request was enough
// to make a healthy gateway look absent, and the scan would then quietly open a
// different provider's gateway, or report "nothing is running" with one live.
func Probe(client *http.Client, base, token string) Backend {
	b := Backend{BaseURL: base}

	alive, conclusive := ProbeHealth(client, base)
	if conclusive && !alive {
		b.Err = "no gateway"
		return b
	}

	ids, owners, err := ProbeModels(client, base, token)
	if len(ids) > 0 {
		b.Up = true
		b.Models = ids
		b.Owners = owners
		b.Model = ids[0]
		b.Provider = ProviderFor(ids[0], owners[0])
		return b
	}
	if conclusive && alive {
		// Listening, but not describing itself: the limiter answered 429, or the
		// token was rejected. Still a backend, and the model can be adopted once
		// the bucket refills.
		b.Up = true
		b.Note = describeModelsFailure(err)
		return b
	}
	b.Err = describeModelsFailure(err)
	return b
}

// ProbeHealth checks the one path that is neither authenticated nor rate
// limited. It reports conclusive=false for a non-200/404 answer, which is how a
// non-chimera OpenAI-compatible server (no /health) falls back to /v1/models
// deciding liveness on its own.
func ProbeHealth(client *http.Client, base string) (alive, conclusive bool) {
	url := HealthURL(base)
	if url == "" {
		return false, false
	}
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return false, false
	}
	resp, err := client.Do(req)
	if err != nil {
		// A timeout or a TLS failure says nothing about whether a gateway is
		// there: the client deadline is shorter than a busy gateway takes, and
		// self-signed certs are a configuration mistake, not an absence. Only a
		// refused or unreachable connection is conclusive.
		if slowOrTLS(err) {
			return false, false
		}
		return false, true
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	switch resp.StatusCode {
	case http.StatusOK:
		return true, true
	case http.StatusNotFound:
		return false, false // not a chimera gateway: let /v1/models decide
	default:
		return true, true
	}
}

// HealthURL addresses the un-prefixed /health: the API path is dropped, but any
// mount prefix is kept, because a gateway served under /gw/v1 exposes
// /gw/health — stripping to the origin would probe a path it does not have and
// then treat a busy gateway as absent.
func HealthURL(base string) string {
	n := NormalizeBase(base)
	if n == "" {
		return ""
	}
	mount := strings.TrimSuffix(n, "/v1")
	if mount == n { // not an API path: assume the base is the mount
		mount = n
	}
	return strings.TrimRight(mount, "/") + "/health"
}

// slowOrTLS reports errors that leave liveness undecided: the request timed out,
// or the TLS handshake failed on a certificate a human has to look at.
func slowOrTLS(err error) bool {
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "x509") ||
		strings.Contains(msg, "tls:") ||
		strings.Contains(msg, "certificate")
}

// ProbeModels reads the model list, returning every id and the gateway's own
// owner claim for each. Errors are returned rather than folded into the backend
// so the caller can distinguish "nothing there" from "would not say".
func ProbeModels(client *http.Client, base, token string) (ids, owners []string, err error) {
	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(base, "/")+"/models", nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var out struct {
		Data []struct {
			ID      string `json:"id"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if uerr := json.Unmarshal(raw, &out); uerr != nil {
		return nil, nil, fmt.Errorf("bad model list: %v", uerr)
	}
	for _, d := range out.Data {
		if d.ID == "" {
			continue
		}
		ids = append(ids, d.ID)
		owners = append(owners, d.OwnedBy)
	}
	if len(ids) == 0 {
		return nil, nil, fmt.Errorf("no models")
	}
	return ids, owners, nil
}

// describeModelsFailure keeps 429 legible: it is the limiter, not a fault, and
// calling it "down" is what made a busy gateway look missing.
func describeModelsFailure(err error) string {
	if err == nil {
		return "no models"
	}
	msg := err.Error()
	if strings.Contains(msg, "429") {
		return "busy (HTTP 429): the gateway rate-limits model discovery"
	}
	return msg
}

// ProviderFor names the provider behind a model id: owned_by when the gateway
// states it (it does, and it is the only field that survives a pooled gateway
// listing one model per provider), else the chimera-<provider> convention.
func ProviderFor(id, ownedBy string) string {
	if o := strings.ToLower(strings.TrimSpace(ownedBy)); o != "" && o != strings.ToLower(id) {
		return o
	}
	return strings.ToLower(strings.TrimPrefix(id, "chimera-"))
}

// ServedModels is every id a backend serves, whichever way it was discovered.
func ServedModels(b Backend) []string {
	if len(b.Models) > 0 {
		return b.Models
	}
	if b.Model != "" {
		return []string{b.Model}
	}
	return nil
}

// ServesModel reports whether a gateway serves a model id — or a provider, so
// `-model deepseek` reads naturally. On a pooled gateway the provider has to be
// read per model: the backend's own Provider is only the first one listed.
func ServesModel(b Backend, want string) bool {
	want = strings.TrimSpace(want)
	if want == "" {
		return false
	}
	for i, id := range ServedModels(b) {
		if id == want {
			return true
		}
		owner := ""
		if i < len(b.Owners) {
			owner = b.Owners[i]
		}
		if strings.EqualFold(ProviderFor(id, owner), want) {
			return true
		}
	}
	return b.Provider != "" && strings.EqualFold(b.Provider, want)
}

// ModelFor returns the id that satisfies a requested model or provider. On a
// pooled gateway the answer is not data[0]: the pool lists one model per
// provider, and adopting the first would route the turn to the wrong one.
func ModelFor(b Backend, want string) (string, bool) {
	want = strings.TrimSpace(want)
	if want == "" {
		return "", false
	}
	for i, id := range ServedModels(b) {
		if id == want {
			return id, true
		}
		owner := ""
		if i < len(b.Owners) {
			owner = b.Owners[i]
		}
		if strings.EqualFold(ProviderFor(id, owner), want) {
			return id, true
		}
	}
	if len(ServedModels(b)) == 0 && b.Provider != "" && strings.EqualFold(b.Provider, want) {
		return b.Model, true
	}
	return "", false
}

// ProviderForID names the provider of one id a backend serves, using the owner
// the gateway declared for that id when it did.
func ProviderForID(b Backend, id string) string {
	for i, m := range ServedModels(b) {
		if m == id {
			owner := ""
			if i < len(b.Owners) {
				owner = b.Owners[i]
			}
			return ProviderFor(id, owner)
		}
	}
	return ProviderFor(id, "")
}

// MatchBase finds the live backend an address refers to, comparing canonical
// identities so localhost and 127.0.0.1 are interchangeable.
func MatchBase(up []Backend, base string) (Backend, bool) {
	want := CanonicalKey(base)
	if want == "" || base == "" {
		return Backend{}, false
	}
	for _, b := range up {
		if CanonicalKey(b.BaseURL) == want {
			return b, true
		}
	}
	return Backend{}, false
}

// ResolveStartup decides which gateway the chat opens against, before any UI
// exists.
//
// wantModel is the -model flag and wantBase the -base-url flag; either may be
// empty. An address the user named is intent and wins over ambiguity — otherwise
// `-base-url ...:8010` could silently open :8000. A model nobody serves is an
// error, never a silent substitution. needChoice means several gateways could
// serve and someone should ask.
func ResolveStartup(list []Backend, wantModel, wantBase string) (b Backend, needChoice bool, err error) {
	var up []Backend
	for _, x := range list {
		if x.Up {
			up = append(up, x)
		}
	}
	if len(up) == 0 {
		return Backend{}, false, NoGatewayError(list)
	}

	if wantBase != "" {
		match, ok := MatchBase(up, wantBase)
		if !ok {
			// The user named an address; opening a different one because it
			// happens to be the only thing listening is the silent substitution
			// this whole change exists to remove.
			return Backend{}, false, fmt.Errorf("nothing answered at %s\n"+
				"  start it:   chimera up deepseek      (or: chimera up)\n"+
				"  or drop -base-url and use one of: %s", wantBase, LiveNames(up))
		}
		if wantModel == "" {
			return match, false, nil
		}
		// A gateway that answered /health but not /models (429, rejected token)
		// has nothing to contradict the request; its model is adopted at start.
		if len(ServedModels(match)) == 0 {
			return match, false, nil
		}
		if id, ok := ModelFor(match, wantModel); ok {
			match.Model, match.Provider = id, ProviderForID(match, id)
			return match, false, nil
		}
		return Backend{}, false, fmt.Errorf("%s serves %s, not %q\n"+
			"  drop -model to use what it serves, or point at a gateway that has it",
			match.BaseURL, strings.Join(ServedModels(match), ", "), wantModel)
	}

	if wantModel != "" {
		for _, x := range up {
			if id, ok := ModelFor(x, wantModel); ok {
				// Label the backend by the model actually chosen: a pool serving
				// five providers must not answer for -model deepseek under the
				// name of whichever provider it listed first.
				x.Model, x.Provider = id, ProviderForID(x, id)
				return x, false, nil
			}
		}
		return Backend{}, false, fmt.Errorf("no live gateway serves %q\n  live: %s", wantModel, LiveNames(up))
	}
	if len(up) == 1 {
		return up[0], false, nil
	}
	return Backend{}, true, nil
}

// Preferred is the pick for a caller that cannot ask a human: the address the
// session already pointed at if it answered, else the first live gateway in
// Scan order.
func Preferred(list []Backend, baseURL string) (Backend, bool) {
	var up []Backend
	for _, b := range list {
		if b.Up {
			up = append(up, b)
		}
	}
	if len(up) == 0 {
		return Backend{}, false
	}
	if match, ok := MatchBase(up, baseURL); ok {
		return match, true
	}
	return up[0], true
}

// LiveNames formats live gateways as "provider (url)" for error messages.
func LiveNames(up []Backend) string {
	names := make([]string, 0, len(up))
	for _, b := range up {
		name := b.Provider
		if name == "" {
			name = "gateway"
		}
		names = append(names, name+" ("+b.BaseURL+")")
	}
	return strings.Join(names, ", ")
}

// NoGatewayError explains an empty scan with the commands that fix it. It reads
// the failed probes first: a 401 is a token problem and a 429 is a gateway that
// is busy, and answering "no gateway" to either sends the user to the wrong fix.
func NoGatewayError(list []Backend) error {
	for _, b := range list {
		if strings.Contains(b.Err, "401") || strings.Contains(b.Err, "403") {
			return fmt.Errorf("a gateway answered on %s but rejected the token\n"+
				"  pass the token it was started with:  -token <token>", b.BaseURL)
		}
	}
	for _, b := range list {
		if strings.Contains(b.Err, "429") {
			return fmt.Errorf("the gateway on %s is rate limiting model discovery (HTTP 429)\n"+
				"  retry in a moment, or pass -model explicitly", b.BaseURL)
		}
	}
	return fmt.Errorf("no gateway answered on localhost:8000-8011\n" +
		"  start one:     chimera up deepseek      (or: chimera up — every provider with a session)\n" +
		"  no session?    chimera auth login deepseek")
}

// DefaultProbeClient bounds discovery: a port that is not answering should not
// stall the listing.
func DefaultProbeClient() *http.Client {
	return &http.Client{Timeout: 700 * time.Millisecond}
}
