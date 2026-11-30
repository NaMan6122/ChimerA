package chatgptweb

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/chimera/chimera/internal/config"
	"github.com/chimera/chimera/internal/providers"
	"github.com/chimera/chimera/internal/providers/webapi"
)

// forkFake wraps the shared handshake fixture: it records every
// /f/conversation body and answers each turn with a fresh assistant message
// id (msg-1, msg-2, ...) so parents are distinguishable across turns.
type forkFake struct {
	mu    sync.Mutex
	turns []struct{ Conversation, Parent string }
	n     int
}

func (f *forkFake) server(t *testing.T) *httptest.Server {
	t.Helper()
	inner := testServerWith(t, func(write func(string)) {
		f.mu.Lock()
		f.n++
		id := fmt.Sprintf("msg-%d", f.n)
		f.mu.Unlock()
		write(`data: {"message":{"id":"` + id + `","author":{"role":"assistant"},"content":{"content_type":"text","parts":["PONG"]}},"conversation_id":"conv-1"}` + "\n\n")
		write("data: [DONE]\n\n")
	})
	t.Cleanup(inner.Close)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/backend-api/f/conversation" {
			raw, _ := io.ReadAll(r.Body)
			var body struct {
				ConversationID  string `json:"conversation_id"`
				ParentMessageID string `json:"parent_message_id"`
			}
			_ = json.Unmarshal(raw, &body)
			f.mu.Lock()
			f.turns = append(f.turns, struct{ Conversation, Parent string }{body.ConversationID, body.ParentMessageID})
			f.mu.Unlock()
			r.Body = io.NopCloser(bytes.NewReader(raw))
		}
		inner.Config.Handler.ServeHTTP(w, r)
	}))
}

func (f *forkFake) last() (string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	l := f.turns[len(f.turns)-1]
	return l.Conversation, l.Parent
}

func TestForkBranchesConversation(t *testing.T) {
	fake := &forkFake{}
	srv := fake.server(t)
	defer srv.Close()

	c := NewClient(&webapi.Session{
		AccessToken: "cookie-session",
		Cookies:     map[string]string{"__Secure-next-auth.session-token": "jwt"},
	}, 30*time.Second)
	c.BaseURL = srv.URL
	p := New(&config.Config{ChatGPTWebModel: "auto", ResponseTimeout: 30 * time.Second})
	p.client = c

	if _, err := p.SendMessage("seed", "src"); err != nil { // → conv-1 / msg-1
		t.Fatalf("seed: %v", err)
	}
	if err := p.Fork("src", "dst"); err != nil {
		t.Fatalf("fork: %v", err)
	}

	if _, err := p.SendMessage("source moves on", "src"); err != nil { // parent msg-1 → msg-2
		t.Fatal(err)
	}
	if conv, parent := fake.last(); conv != "conv-1" || parent != "msg-1" {
		t.Fatalf("source turn sent %s/%s", conv, parent)
	}
	if _, err := p.SendMessage("what if", "dst"); err != nil {
		t.Fatal(err)
	}
	if conv, parent := fake.last(); conv != "conv-1" || parent != "msg-1" {
		t.Fatalf("forked turn sent %s/%s, want conv-1/msg-1 (the fork point)", conv, parent)
	}
	if _, err := p.SendMessage("source again", "src"); err != nil {
		t.Fatal(err)
	}
	if conv, parent := fake.last(); conv != "conv-1" || parent != "msg-2" {
		t.Fatalf("source after fork sent %s/%s, want conv-1/msg-2 (unaffected)", conv, parent)
	}

	if err := p.Fork("missing", "x"); !errors.Is(err, providers.ErrForkUnknownSession) {
		t.Fatalf("unknown source: %v", err)
	}
	if err := p.Fork("src", "dst"); !errors.Is(err, providers.ErrForkSessionExists) {
		t.Fatalf("existing destination: %v", err)
	}
}
