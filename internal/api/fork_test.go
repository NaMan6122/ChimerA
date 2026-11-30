package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chimera/chimera/internal/config"
	"github.com/chimera/chimera/internal/models"
	"github.com/chimera/chimera/internal/providers"
	"github.com/chimera/chimera/internal/providers/webapi"
	"github.com/go-rod/rod"
)

// treeProvider models a vendor whose conversation is a message tree addressed
// by (conversation id, parent id) — the shape ChatGPT/DeepSeek/Kimi expose —
// on top of the real webapi.ConvStore, so the API test exercises the same
// fork primitive the transports use.
type treeProvider struct {
	convs webapi.ConvStore[treeRef]

	mu    sync.Mutex
	sent  []treeSend
	nconv int
	nmsg  int

	inflight    atomic.Int32
	maxInflight atomic.Int32
}

type treeRef struct{ conv, parent string }

type treeSend struct{ thread, conv, parent string }

func (p *treeProvider) Name() string                             { return "chatgpt" }
func (p *treeProvider) ModelID() string                          { return "chimera-chatgpt" }
func (p *treeProvider) Init(_ *rod.Page, _ *config.Config) error { return nil }
func (p *treeProvider) NewChat() error                           { p.convs.Clear(); return nil }
func (p *treeProvider) ExtractResponse() (string, error)         { return "", nil }
func (p *treeProvider) IsLoggedIn() (bool, error)                { return true, nil }
func (p *treeProvider) Browserless() bool                        { return true }

func (p *treeProvider) SendMessage(text, threadID string) (*models.ProviderResponse, error) {
	// Overlap detector: the gateway must never run two turns on one provider
	// at once (README known issue #1 is exactly that race).
	n := p.inflight.Add(1)
	for {
		m := p.maxInflight.Load()
		if n <= m || p.maxInflight.CompareAndSwap(m, n) {
			break
		}
	}
	defer p.inflight.Add(-1)
	time.Sleep(2 * time.Millisecond)

	ref, _ := p.convs.Get(threadID)
	p.mu.Lock()
	p.sent = append(p.sent, treeSend{thread: threadID, conv: ref.conv, parent: ref.parent})
	if ref.conv == "" {
		p.nconv++
		ref.conv = fmt.Sprintf("c%d", p.nconv)
	}
	p.nmsg++
	ref.parent = fmt.Sprintf("m%d", p.nmsg)
	p.mu.Unlock()
	p.convs.Set(threadID, ref)
	return &models.ProviderResponse{Message: "ok " + ref.parent, ThreadID: threadID}, nil
}

func (p *treeProvider) Fork(src, dst string) error { return p.convs.Fork(src, dst, nil) }

func (p *treeProvider) lastSend() treeSend {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sent[len(p.sent)-1]
}

var _ providers.Forker = (*treeProvider)(nil)

func sessionChat(t *testing.T, srv *Server, token, session, msg string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", "/v1/chat/completions", bytes.NewBufferString(chatBody(msg)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Session-Id", session)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	return w
}

func doFork(t *testing.T, srv *Server, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", "/v1/sessions/fork", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	return w
}

func errType(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return body.Error.Type
}

func TestSessionForkBranchesUpstreamConversation(t *testing.T) {
	p := &treeProvider{}
	srv := NewServer(testConfig(), p)

	for i := 0; i < 2; i++ {
		if w := sessionChat(t, srv, "testtoken", "base", "hi"); w.Code != http.StatusOK {
			t.Fatalf("base turn %d: %d %s", i, w.Code, w.Body.String())
		}
	}
	// base now sits at (c1, m2).

	w := doFork(t, srv, "testtoken", `{"from":"base","to":"branch","model":"chimera-chatgpt"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("fork: %d %s", w.Code, w.Body.String())
	}
	var out map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out["session_id"] != "branch" || out["from"] != "base" || out["model"] != "chimera-chatgpt" {
		t.Fatalf("fork response = %v", out)
	}

	// The source moves on: its turn hangs off m2 and produces m3.
	sessionChat(t, srv, "testtoken", "base", "source continues")
	if got := p.lastSend(); got.conv != "c1" || got.parent != "m2" {
		t.Fatalf("source turn sent %+v, want c1/m2", got)
	}
	// The branch continues the SAME conversation from the fork point (m2),
	// not from the source's newer m3.
	sessionChat(t, srv, "testtoken", "branch", "what if")
	if got := p.lastSend(); got.conv != "c1" || got.parent != "m2" {
		t.Fatalf("branch turn sent %+v, want c1/m2 (the fork point)", got)
	}
	// And the source is unaffected by the branch's turn.
	sessionChat(t, srv, "testtoken", "base", "source again")
	if got := p.lastSend(); got.conv != "c1" || got.parent != "m3" {
		t.Fatalf("source turn after branch sent %+v, want c1/m3", got)
	}
}

func TestSessionForkErrors(t *testing.T) {
	p := &treeProvider{}
	srv := NewServer(testConfig(), p)
	sessionChat(t, srv, "testtoken", "base", "hi")
	sessionChat(t, srv, "testtoken", "taken", "hi")

	cases := []struct {
		name, body string
		code       int
		typ        string
	}{
		{"unknown source", `{"from":"nope"}`, http.StatusNotFound, "session_not_found"},
		{"destination exists", `{"from":"base","to":"taken"}`, http.StatusConflict, "session_exists"},
		{"missing from", `{"to":"x"}`, http.StatusBadRequest, "invalid_request"},
		{"same id", `{"from":"base","to":"base"}`, http.StatusBadRequest, "invalid_request"},
		{"control chars", `{"from":"base","to":"a\nb"}`, http.StatusBadRequest, "invalid_request"},
		{"bad json", `{`, http.StatusBadRequest, "invalid_request"},
	}
	for _, tc := range cases {
		w := doFork(t, srv, "testtoken", tc.body)
		if w.Code != tc.code || errType(t, w) != tc.typ {
			t.Errorf("%s: got %d %s, want %d %s", tc.name, w.Code, w.Body.String(), tc.code, tc.typ)
		}
	}

	// No "to": the gateway mints an id, and it is a usable session.
	w := doFork(t, srv, "testtoken", `{"from":"base"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("fork without to: %d %s", w.Code, w.Body.String())
	}
	var out map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if !strings.HasPrefix(out["session_id"], "fork-") {
		t.Fatalf("minted id = %q", out["session_id"])
	}
	sessionChat(t, srv, "testtoken", out["session_id"], "go")
	if got := p.lastSend(); got.conv != "c1" || got.parent != "m1" {
		t.Fatalf("minted fork turn sent %+v, want c1/m1", got)
	}

	// Unauthenticated callers never reach the handler.
	if w := doFork(t, srv, "wrong", `{"from":"base"}`); w.Code != http.StatusUnauthorized {
		t.Fatalf("bad token: %d", w.Code)
	}
}

func TestSessionForkUnsupportedProvider(t *testing.T) {
	srv := NewServer(testConfig(), &mockProvider{name: "chatgpt", modelID: "chimera-chatgpt"})
	w := doFork(t, srv, "testtoken", `{"from":"base"}`)
	if w.Code != http.StatusNotImplemented || errType(t, w) != "fork_unsupported" {
		t.Fatalf("got %d %s, want 501 fork_unsupported", w.Code, w.Body.String())
	}
}

// TestSessionForkTenantIsolation: X-Session-Id is scoped per tenant, so one
// tenant can neither fork nor continue another tenant's conversation.
func TestSessionForkTenantIsolation(t *testing.T) {
	cfg := testConfig()
	cfg.APIToken = "sek"
	cfg.APITokens = "acme=a1,beta=b1"
	p := &treeProvider{}
	srv := NewServer(cfg, p)

	if w := sessionChat(t, srv, "a1", "s1", "acme secret context"); w.Code != http.StatusOK {
		t.Fatalf("acme turn: %d %s", w.Code, w.Body.String())
	}

	// beta guesses acme's session id: 404, exactly like an unknown session.
	if w := doFork(t, srv, "b1", `{"from":"s1","to":"stolen"}`); w.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant fork: %d %s, want 404", w.Code, w.Body.String())
	}
	// Continuing with the same header does not reach acme's conversation either.
	sessionChat(t, srv, "b1", "s1", "beta turn")
	if got := p.lastSend(); got.conv != "" || got.parent != "" {
		t.Fatalf("beta's s1 continued acme's conversation: %+v", got)
	}
	// The owner can fork its own session.
	if w := doFork(t, srv, "a1", `{"from":"s1","to":"s1-branch"}`); w.Code != http.StatusOK {
		t.Fatalf("owner fork: %d %s", w.Code, w.Body.String())
	}
	sessionChat(t, srv, "a1", "s1-branch", "branch")
	if got := p.lastSend(); got.conv != "c1" || got.parent != "m1" {
		t.Fatalf("acme branch sent %+v, want c1/m1", got)
	}
	// A beta session of the same name stays beta's.
	if w := doFork(t, srv, "b1", `{"from":"s1","to":"s1-branch"}`); w.Code != http.StatusOK {
		t.Fatalf("beta fork of its own s1: %d %s", w.Code, w.Body.String())
	}
}

// TestForkedTurnsAreSerialized: a source and its forks share one upstream
// conversation, so the gateway must never put two of their turns in flight
// at once — they become sequential siblings, never a race for one parent.
func TestForkedTurnsAreSerialized(t *testing.T) {
	p := &treeProvider{}
	srv := NewServer(testConfig(), p)
	sessionChat(t, srv, "testtoken", "base", "seed")
	for i := 0; i < 3; i++ {
		if w := doFork(t, srv, "testtoken", fmt.Sprintf(`{"from":"base","to":"b%d"}`, i)); w.Code != http.StatusOK {
			t.Fatalf("fork %d: %d %s", i, w.Code, w.Body.String())
		}
	}

	var wg sync.WaitGroup
	for _, s := range []string{"base", "b0", "b1", "b2"} {
		for j := 0; j < 3; j++ {
			wg.Add(1)
			go func(s string) {
				defer wg.Done()
				if w := sessionChat(t, srv, "testtoken", s, "parallel"); w.Code != http.StatusOK {
					t.Errorf("%s: %d %s", s, w.Code, w.Body.String())
				}
			}(s)
		}
		// Forks taken while turns are in flight must be race-free too.
		wg.Add(1)
		go func(s string) {
			defer wg.Done()
			doFork(t, srv, "testtoken", fmt.Sprintf(`{"from":%q}`, s))
		}(s)
	}
	wg.Wait()
	if m := p.maxInflight.Load(); m != 1 {
		t.Fatalf("max concurrent upstream turns = %d, want 1", m)
	}
	// Every fork's first turn hung off the fork point m1 in conversation c1.
	p.mu.Lock()
	defer p.mu.Unlock()
	firsts := map[string]treeSend{}
	for _, s := range p.sent {
		if _, seen := firsts[s.thread]; !seen {
			firsts[s.thread] = s
		}
	}
	for _, b := range []string{"b0", "b1", "b2"} {
		got := firsts[sessionThread("default", b)]
		if got.conv != "c1" || got.parent != "m1" {
			t.Errorf("%s first turn sent %+v, want c1/m1", b, got)
		}
	}
}

func TestSessionThreadScoping(t *testing.T) {
	if sessionThread("acme", "s1") == sessionThread("beta", "s1") {
		t.Fatal("tenants share a thread key")
	}
	// A session id that embeds another tenant's prefix cannot alias it.
	if sessionThread("default", "acme=s1") == sessionThread("acme", "s1") {
		t.Fatal("crafted session id aliases another tenant's thread")
	}
	if sessionThread("", "s1") != sessionThread("default", "s1") {
		t.Fatal("empty tenant must normalize to default")
	}
}
