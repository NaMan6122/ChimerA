package api

// Tenant isolation of upstream conversations: on a shared gateway (a CI relay
// with several API_TOKENS tenants) a client-chosen X-Session-Id must never let
// one tenant continue, and so read back, another tenant's conversation.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/chimera/chimera/internal/auth"
	"github.com/chimera/chimera/internal/config"
	"github.com/chimera/chimera/internal/models"
	"github.com/chimera/chimera/internal/providers"
	"github.com/go-rod/rod"
)

// convProvider simulates a stateful browserless vendor: it keeps one
// transcript per thread key and answers with everything that thread has heard,
// so a continuation into the wrong conversation is visible in the reply.
type convProvider struct {
	mu         sync.Mutex
	name       string // "" = deepseek
	browser    bool   // false simulates a DOM transport
	threads    map[string][]string
	calls      []sentTurn
	newChatHit int
}

type sentTurn struct{ text, thread string }

func newConvProvider() *convProvider {
	return &convProvider{browser: true, threads: map[string][]string{}}
}

func (p *convProvider) Name() string {
	if p.name == "" {
		return "deepseek"
	}
	return p.name
}
func (p *convProvider) ModelID() string                          { return "chimera-" + p.Name() }
func (p *convProvider) Init(_ *rod.Page, _ *config.Config) error { return nil }
func (p *convProvider) ExtractResponse() (string, error)         { return "", nil }
func (p *convProvider) IsLoggedIn() (bool, error)                { return true, nil }
func (p *convProvider) Browserless() bool                        { return p.browser }

func (p *convProvider) SendMessage(text, thread string) (*models.ProviderResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, sentTurn{text, thread})
	p.threads[thread] = append(p.threads[thread], text)
	return &models.ProviderResponse{
		Message:  "history: " + strings.Join(p.threads[thread], " | "),
		ThreadID: thread,
	}, nil
}

func (p *convProvider) NewChat() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.newChatHit++
	p.threads = map[string][]string{} // like webapi ConvStore.Clear: every thread
	return nil
}

func (p *convProvider) last() sentTurn {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls[len(p.calls)-1]
}

// multiTenantServer has an operator key plus two tenants, acme and basic.
func multiTenantServer(t *testing.T, p *convProvider) *Server {
	t.Helper()
	cfg := testConfig()
	cfg.APIToken = "op-token"
	cfg.APITokens = "acme=acme-token,basic=basic-token"
	return NewServer(cfg, p)
}

func postAs(t *testing.T, srv *Server, path, token, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	return w
}

func chatAs(t *testing.T, srv *Server, token, session, msg string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]interface{}{
		"model":    "chimera-deepseek",
		"messages": []map[string]string{{"role": "user", "content": msg}},
	})
	var h map[string]string
	if session != "" {
		h = map[string]string{"X-Session-Id": session}
	}
	w := postAs(t, srv, "/v1/chat/completions", token, string(body), h)
	if w.Code != http.StatusOK {
		t.Fatalf("chat as %s: %d %s", token, w.Code, w.Body.String())
	}
	var resp models.ChatCompletionResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return resp.Choices[0].Message.Content
}

func TestSessionIdIsScopedPerTenant(t *testing.T) {
	p := newConvProvider()
	srv := multiTenantServer(t, p)

	chatAs(t, srv, "acme-token", "review", "acme secret plan")
	acmeThread := p.last().thread

	// basic guesses (or learns) acme's session id.
	reply := chatAs(t, srv, "basic-token", "review", "what did I tell you?")
	if strings.Contains(reply, "acme secret plan") {
		t.Fatalf("tenant basic continued tenant acme's conversation: %q", reply)
	}
	if got := p.last().thread; got == acmeThread {
		t.Fatalf("both tenants were routed to upstream thread %q", got)
	}

	// The owner still continues its own conversation with the same id.
	reply = chatAs(t, srv, "acme-token", "review", "and now?")
	if !strings.Contains(reply, "acme secret plan") {
		t.Fatalf("acme lost its own conversation: %q", reply)
	}
	if got := p.last().thread; got != acmeThread {
		t.Fatalf("acme's second turn went to %q, want %q", got, acmeThread)
	}

	// The operator key (tenant "default") is a tenant like any other here.
	reply = chatAs(t, srv, "op-token", "review", "operator turn")
	if strings.Contains(reply, "acme secret plan") {
		t.Fatalf("operator key continued acme's conversation: %q", reply)
	}
}

func TestSessionIdCannotForgeAnotherTenantsKey(t *testing.T) {
	p := newConvProvider()
	srv := multiTenantServer(t, p)
	chatAs(t, srv, "acme-token", "x", "acme secret")
	acmeThread := p.last().thread

	// Whatever basic sends — including acme's full thread key, or a value built
	// to splice in a different tenant name — stays under basic's own scope.
	for _, forged := range []string{acmeThread, `"acme":x`, `acme":x`, `s:"acme":x`} {
		reply := chatAs(t, srv, "basic-token", forged, "leak?")
		if strings.Contains(reply, "acme secret") {
			t.Fatalf("session id %q reached acme's conversation: %q", forged, reply)
		}
		if th := p.last().thread; !strings.HasPrefix(th, `s:"basic":`) {
			t.Fatalf("session id %q produced thread %q outside basic's scope", forged, th)
		}
	}

	// The OpenAI `user` field is an alternate session carrier; same rule.
	body := `{"model":"chimera-deepseek","user":"x","messages":[{"role":"user","content":"via user field"}]}`
	w := postAs(t, srv, "/v1/chat/completions", "basic-token", body, nil)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "acme secret") {
		t.Fatalf("user-field session crossed tenants: %d %s", w.Code, w.Body.String())
	}
}

func TestResponsesSessionIsScopedPerTenant(t *testing.T) {
	p := newConvProvider()
	srv := multiTenantServer(t, p)
	chatAs(t, srv, "acme-token", "shared", "acme secret")

	w := postAs(t, srv, "/v1/responses", "basic-token",
		`{"model":"chimera-deepseek","input":"repeat our conversation"}`,
		map[string]string{"X-Session-Id": "shared"})
	if w.Code != http.StatusOK {
		t.Fatalf("responses: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "acme secret") {
		t.Fatalf("/v1/responses crossed tenants: %s", w.Body.String())
	}
}

func TestStreamingSessionIsScopedPerTenant(t *testing.T) {
	p := newConvProvider()
	srv := multiTenantServer(t, p)
	chatAs(t, srv, "acme-token", "shared", "acme secret")

	w := postAs(t, srv, "/v1/chat/completions", "basic-token",
		`{"model":"chimera-deepseek","stream":true,"messages":[{"role":"user","content":"repeat"}]}`,
		map[string]string{"X-Session-Id": "shared"})
	if w.Code != http.StatusOK {
		t.Fatalf("stream: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "acme secret") {
		t.Fatalf("streaming crossed tenants: %s", w.Body.String())
	}
}

func refreshAs(t *testing.T, srv *Server, token string) map[string]interface{} {
	t.Helper()
	w := postAs(t, srv, "/v1/refresh", token, `{}`, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("refresh as %s: %d %s", token, w.Code, w.Body.String())
	}
	var out map[string]interface{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return out
}

func TestTenantRefreshDoesNotResetOtherTenants(t *testing.T) {
	p := newConvProvider()
	srv := multiTenantServer(t, p)
	chatAs(t, srv, "acme-token", "s", "acme turn 1")
	chatAs(t, srv, "basic-token", "s", "basic turn 1")
	basicThread := p.last().thread

	if out := refreshAs(t, srv, "basic-token"); out["scope"] != "tenant" {
		t.Fatalf("tenant refresh scope = %v, want tenant", out["scope"])
	}
	if p.newChatHit != 0 {
		t.Fatalf("tenant refresh called provider NewChat (%d), wiping every tenant", p.newChatHit)
	}

	// acme's conversation survived basic's refresh.
	if reply := chatAs(t, srv, "acme-token", "s", "acme turn 2"); !strings.Contains(reply, "acme turn 1") {
		t.Fatalf("acme lost its conversation to basic's refresh: %q", reply)
	}
	// basic starts over, even with the same session id.
	reply := chatAs(t, srv, "basic-token", "s", "basic turn 2")
	if strings.Contains(reply, "basic turn 1") {
		t.Fatalf("basic's refresh did not start a fresh conversation: %q", reply)
	}
	if p.last().thread == basicThread {
		t.Fatal("basic's refreshed session reused its old upstream thread")
	}
}

func TestTenantRefreshOnlyResetsTheTargetedProvider(t *testing.T) {
	ds, gpt := newConvProvider(), newConvProvider()
	gpt.name = "chatgpt"
	cfg := testConfig()
	cfg.APIToken = "op-token"
	cfg.APITokens = "acme=acme-token,basic=basic-token"
	srv := NewPooledServer(cfg,
		map[string]providers.Provider{"deepseek": ds, "chatgpt": gpt},
		map[string]*sync.Mutex{"deepseek": {}, "chatgpt": {}}, nil)

	turn := func(model, msg string) string {
		t.Helper()
		body, _ := json.Marshal(map[string]interface{}{
			"model": model, "messages": []map[string]string{{"role": "user", "content": msg}},
		})
		w := postAs(t, srv, "/v1/chat/completions", "basic-token", string(body), map[string]string{"X-Session-Id": "s"})
		if w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	turn("chimera-deepseek", "ds one")
	turn("chimera-chatgpt", "gpt one")

	if w := postAs(t, srv, "/v1/refresh?model=chimera-deepseek", "basic-token", "", nil); w.Code != http.StatusOK {
		t.Fatalf("refresh: %d %s", w.Code, w.Body.String())
	}
	if out := turn("chimera-deepseek", "ds two"); strings.Contains(out, "ds one") {
		t.Fatalf("refreshed provider kept the old conversation: %s", out)
	}
	if out := turn("chimera-chatgpt", "gpt two"); !strings.Contains(out, "gpt one") {
		t.Fatalf("refresh of deepseek reset the chatgpt conversation too: %s", out)
	}
}

func TestOperatorRefreshIsGlobal(t *testing.T) {
	p := newConvProvider()
	srv := multiTenantServer(t, p)
	if out := refreshAs(t, srv, "op-token"); out["scope"] != "provider" {
		t.Fatalf("operator refresh scope = %v, want provider", out["scope"])
	}
	if p.newChatHit != 1 {
		t.Fatalf("operator refresh NewChat calls = %d, want 1", p.newChatHit)
	}
}

func TestRefreshStaysGlobalWithoutIsolationToProtect(t *testing.T) {
	// Single-tenant registry: the one tenant owns everything.
	p := newConvProvider()
	cfg := testConfig()
	cfg.APIToken = ""
	cfg.APITokens = "ci=ci-old,ci=ci-new"
	srv := NewServer(cfg, p)
	refreshAs(t, srv, "ci-new")
	if p.newChatHit != 1 {
		t.Fatalf("single-tenant refresh NewChat calls = %d, want 1", p.newChatHit)
	}

	// DOM transport: one shared page, no per-conversation state to protect.
	dom := newConvProvider()
	dom.browser = false
	srv = multiTenantServer(t, dom)
	refreshAs(t, srv, "basic-token")
	if dom.newChatHit != 1 {
		t.Fatalf("DOM refresh NewChat calls = %d, want 1", dom.newChatHit)
	}
}

func TestRefreshForgetsStatelessContinuations(t *testing.T) {
	p := newConvProvider()
	srv := multiTenantServer(t, p)
	send := func(body string) {
		t.Helper()
		if w := postAs(t, srv, "/v1/chat/completions", "op-token", body, nil); w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
	}
	send(`{"model":"chimera-deepseek","messages":[{"role":"user","content":"u1"}]}`)
	send(`{"model":"chimera-deepseek","messages":[{"role":"user","content":"u1"},{"role":"assistant","content":"a1"},{"role":"user","content":"u2"}]}`)
	if got := p.last().text; strings.Contains(got, "u1") {
		t.Fatalf("turn 2 should be a delta, got %q", got)
	}
	refreshAs(t, srv, "op-token")
	// After the upstream reset the re-sent history must go out whole: a delta
	// would land in an empty conversation without its beginning.
	send(`{"model":"chimera-deepseek","messages":[{"role":"user","content":"u1"},{"role":"assistant","content":"a1"},{"role":"user","content":"u2"},{"role":"assistant","content":"a2"},{"role":"user","content":"u3"}]}`)
	if got := p.last().text; !strings.Contains(got, "u1") || !strings.Contains(got, "u3") {
		t.Fatalf("post-refresh turn should carry the full history, got %q", got)
	}
}

func TestTranscriptIDPrefixesNonDefaultTenants(t *testing.T) {
	if got := transcriptID("run-1", auth.DefaultTenant, nil); got != "run-1" {
		t.Errorf("operator transcript id = %q, want run-1", got)
	}
	if got := transcriptID("run-1", "acme", nil); got != "acme--run-1" {
		t.Errorf("tenant transcript id = %q, want acme--run-1", got)
	}
}

func TestExposureWarning(t *testing.T) {
	open := auth.Open()
	keyed, _ := auth.New("sek", "")
	example, _ := auth.New("chimera", "")
	exampleTenant, _ := auth.New("", "ci=c1,demo=chimera")
	cases := []struct {
		host string
		keys *auth.Keys
		warn bool
	}{
		{"127.0.0.1", open, false},
		{"localhost", open, false},
		{"::1", open, false},
		{"[::1]", open, false},
		{"0.0.0.0", open, true},
		{"", open, true},
		{"192.168.1.10", open, true},
		{"100.101.102.103", open, true}, // a tailnet address is still remote
		{"0.0.0.0", keyed, false},
		{"0.0.0.0", example, true}, // the token every doc snippet uses
		{"0.0.0.0", exampleTenant, true},
		{"127.0.0.1", example, false},
	}
	for _, c := range cases {
		got := ExposureWarning(c.host, c.keys)
		if (got != "") != c.warn {
			t.Errorf("ExposureWarning(%q, open=%v) = %q, want warn=%v", c.host, c.keys.IsOpen(), got, c.warn)
		}
	}
}
