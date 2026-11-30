package deepseekweb

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chimera/chimera/internal/config"
	"github.com/chimera/chimera/internal/providers"
	"github.com/chimera/chimera/internal/providers/webapi"
)

// forkFake wraps the captured-stream fixture server: it records each
// completion's (chat_session_id, parent_message_id), renumbers the response
// message id per turn (2, 3, 4, ...) so parents are distinguishable, and
// answers parent 99 with the vendor's biz_code 26 stale-parent error.
type forkFake struct {
	mu      sync.Mutex
	turns   [][2]string
	creates int
	next    int
}

func (f *forkFake) server(t *testing.T) *httptest.Server {
	t.Helper()
	inner := testServer(t)
	t.Cleanup(inner.Close)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v0/chat_session/create":
			f.mu.Lock()
			f.creates++
			f.mu.Unlock()
		case CompletionPath:
			raw, _ := io.ReadAll(r.Body)
			var body struct {
				Session string          `json:"chat_session_id"`
				Parent  json.RawMessage `json:"parent_message_id"`
			}
			_ = json.Unmarshal(raw, &body)
			parent := strings.Trim(string(body.Parent), `"`)
			f.mu.Lock()
			f.turns = append(f.turns, [2]string{body.Session, parent})
			if f.next == 0 {
				f.next = 2
			}
			id := f.next
			f.next++
			f.mu.Unlock()
			if parent == "99" {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"code":0,"msg":"","data":{"biz_code":26,"biz_msg":"invalid message id","biz_data":null}}`)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
			rec := httptest.NewRecorder()
			inner.Config.Handler.ServeHTTP(rec, r)
			out := strings.ReplaceAll(rec.Body.String(), `message_id":2,`, fmt.Sprintf(`message_id":%d,`, id))
			for k, v := range rec.Header() {
				w.Header()[k] = v
			}
			w.WriteHeader(rec.Code)
			fmt.Fprint(w, out)
			return
		}
		inner.Config.Handler.ServeHTTP(w, r)
	}))
}

func (f *forkFake) last() [2]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.turns[len(f.turns)-1]
}

func (f *forkFake) createCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.creates
}

func newForkProvider(t *testing.T, srv *httptest.Server) *Provider {
	t.Helper()
	c := NewClient(&webapi.Session{AccessToken: "test-token", Cookies: map[string]string{"aws-waf-token": "abc"}}, 30*time.Second)
	c.BaseURL = srv.URL
	p := New(&config.Config{DeepSeekWebModel: "deepseek-chat", ResponseTimeout: 30 * time.Second})
	p.client = c
	return p
}

func TestForkBranchesChatSession(t *testing.T) {
	fake := &forkFake{}
	srv := fake.server(t)
	defer srv.Close()
	p := newForkProvider(t, srv)

	if _, err := p.SendMessage("seed", "src"); err != nil { // sess-1, parent null → 2
		t.Fatalf("seed: %v", err)
	}
	if err := p.Fork("src", "dst"); err != nil {
		t.Fatalf("fork: %v", err)
	}
	if _, err := p.SendMessage("source moves on", "src"); err != nil { // parent 2 → 3
		t.Fatal(err)
	}
	if got := fake.last(); got != [2]string{"sess-1", "2"} {
		t.Fatalf("source turn sent %v", got)
	}
	if _, err := p.SendMessage("what if", "dst"); err != nil { // parent 2 (fork point) → 4
		t.Fatal(err)
	}
	if got := fake.last(); got != [2]string{"sess-1", "2"} {
		t.Fatalf("forked turn sent %v, want sess-1/2 (the fork point)", got)
	}
	if _, err := p.SendMessage("source again", "src"); err != nil {
		t.Fatal(err)
	}
	if got := fake.last(); got != [2]string{"sess-1", "3"} {
		t.Fatalf("source after fork sent %v, want sess-1/3 (unaffected)", got)
	}
	// The fork's second turn continues its OWN branch (parent 4).
	if _, err := p.SendMessage("deeper", "dst"); err != nil {
		t.Fatal(err)
	}
	if got := fake.last(); got != [2]string{"sess-1", "4"} {
		t.Fatalf("fork's second turn sent %v, want sess-1/4", got)
	}
	if n := fake.createCount(); n != 1 {
		t.Fatalf("chat sessions created = %d, want 1 (forks share the upstream session)", n)
	}
}

// TestForkFirstTurnDoesNotSelfHeal: a stale parent on a plain thread recovers
// onto a fresh chat, but on a fork's first turn that would silently discard
// the inherited context — it must fail loudly instead.
func TestForkFirstTurnDoesNotSelfHeal(t *testing.T) {
	fake := &forkFake{}
	srv := fake.server(t)
	defer srv.Close()
	p := newForkProvider(t, srv)

	p.convs.Set("src", convState{sessionID: "sess-1", parentID: "99"})
	if err := p.Fork("src", "dst"); err != nil {
		t.Fatal(err)
	}
	_, err := p.SendMessage("what if", "dst")
	if err == nil || !strings.Contains(err.Error(), "forked session") {
		t.Fatalf("err = %v, want a loud forked-session failure", err)
	}
	if n := fake.createCount(); n != 0 {
		t.Fatalf("fork self-healed onto %d fresh chat(s)", n)
	}
	// The fork keeps its pointer so a retry can still land on the branch.
	if st, ok := p.convs.Get("dst"); !ok || st.parentID != "99" || !st.branched {
		t.Fatalf("fork state after failure = %+v, %v", st, ok)
	}

	// The source thread keeps the normal self-heal.
	if _, err := p.SendMessage("plain", "src"); err != nil {
		t.Fatalf("plain thread self-heal: %v", err)
	}
	if n := fake.createCount(); n != 1 {
		t.Fatalf("plain thread creates = %d, want 1", n)
	}

	if err := p.Fork("missing", "x"); !errors.Is(err, providers.ErrForkUnknownSession) {
		t.Fatalf("unknown source: %v", err)
	}
}
