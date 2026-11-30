package qwenweb

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/chimera/chimera/internal/config"
	"github.com/chimera/chimera/internal/providers"
)

// forkFake answers each completion with a fresh response id (resp-1, resp-2,
// ...) and records the (chat_id, parent_id) each turn sent.
type forkFake struct {
	mu    sync.Mutex
	turns [][2]string
	chats int
}

func (f *forkFake) server(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v2/chats/new", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.chats++
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"success":true,"data":{"id":"chat-1"}}`)
	})
	mux.HandleFunc("/api/v2/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ChatID   string `json:"chat_id"`
			ParentID string `json:"parent_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.turns = append(f.turns, [2]string{body.ChatID, body.ParentID})
		id := fmt.Sprintf("resp-%d", len(f.turns))
		f.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"response.created\":{\"response_id\":%q}}\n\n", id)
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"phase\":\"answer\",\"content\":\"PONG\"}}],\"response_id\":%q}\n\n", id)
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"phase\":\"answer\",\"status\":\"finished\",\"content\":\"\"}}],\"response_id\":%q}\n\n", id)
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	return httptest.NewServer(mux)
}

func (f *forkFake) last() [2]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.turns[len(f.turns)-1]
}

func TestForkBranchesChat(t *testing.T) {
	fake := &forkFake{}
	srv := fake.server(t)
	defer srv.Close()

	c := NewClient(&Session{AccessToken: "test-token", Cookies: map[string]string{"acw_tc": "abc", "token": "test-token"}}, 30*time.Second)
	c.BaseURL = srv.URL
	c.WuURL = ""
	p := New(&config.Config{QwenWebModel: "qwen3.8-max", ResponseTimeout: 30 * time.Second})
	p.client = c

	if _, err := p.SendMessage("seed", "src"); err != nil { // chat-1, "" → resp-1
		t.Fatalf("seed: %v", err)
	}
	if err := p.Fork("src", "dst"); err != nil {
		t.Fatalf("fork: %v", err)
	}
	if _, err := p.SendMessage("source moves on", "src"); err != nil { // resp-1 → resp-2
		t.Fatal(err)
	}
	if got := fake.last(); got != [2]string{"chat-1", "resp-1"} {
		t.Fatalf("source turn sent %v", got)
	}
	if _, err := p.SendMessage("what if", "dst"); err != nil {
		t.Fatal(err)
	}
	if got := fake.last(); got != [2]string{"chat-1", "resp-1"} {
		t.Fatalf("forked turn sent %v, want chat-1/resp-1 (the fork point)", got)
	}
	if _, err := p.SendMessage("source again", "src"); err != nil {
		t.Fatal(err)
	}
	if got := fake.last(); got != [2]string{"chat-1", "resp-2"} {
		t.Fatalf("source after fork sent %v, want chat-1/resp-2 (unaffected)", got)
	}
	fake.mu.Lock()
	chats := fake.chats
	fake.mu.Unlock()
	if chats != 1 {
		t.Fatalf("chats created = %d, want 1 (the fork shares the upstream chat)", chats)
	}
	if err := p.Fork("missing", "x"); !errors.Is(err, providers.ErrForkUnknownSession) {
		t.Fatalf("unknown source: %v", err)
	}
}
