package geminiweb

import (
	"encoding/json"
	"errors"
	"fmt"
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

// forkFake answers StreamGenerate with a fresh (rid, rcid) per turn inside
// conversation c_1 and records the continuation metadata each turn sent.
// Metadata naming rid "r_dead" gets a 400, the shape of a dropped triple.
type forkFake struct {
	mu    sync.Mutex
	metas [][3]string
	n     int
}

func (f *forkFake) server(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != streamGeneratePath {
			http.NotFound(w, r)
			return
		}
		_ = r.ParseForm()
		var outer []any
		_ = json.Unmarshal([]byte(r.PostForm.Get("f.req")), &outer)
		var inner []any
		if len(outer) == 2 {
			s, _ := outer[1].(string)
			_ = json.Unmarshal([]byte(s), &inner)
		}
		var meta [3]string
		if len(inner) > 2 {
			if md, ok := inner[2].([]any); ok {
				for i := 0; i < 3 && i < len(md); i++ {
					meta[i], _ = md[i].(string)
				}
			}
		}
		f.mu.Lock()
		f.metas = append(f.metas, meta)
		f.n++
		n := f.n
		f.mu.Unlock()
		if meta[1] == "r_dead" {
			http.Error(w, "conversation not found", http.StatusBadRequest)
			return
		}
		cand := []any{fmt.Sprintf("rc_%d", n), []any{"PONG"}, nil, nil, nil, nil, nil, nil, []any{float64(2)}}
		fmt.Fprint(w, string(body(frameLine(t, innerOf([]any{cand}, "c_1", fmt.Sprintf("r_%d", n))))))
	}))
}

func (f *forkFake) last() [3]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.metas[len(f.metas)-1]
}

func (f *forkFake) all() [][3]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][3]string(nil), f.metas...)
}

func newForkProvider(t *testing.T, base string) *Provider {
	t.Helper()
	dir := t.TempDir()
	p := New(&config.Config{ResponseTimeout: 10 * time.Second, LogDir: dir, LogLevel: "error"})
	c := NewClient(&webapi.Session{Cookies: map[string]string{"__Secure-1PSID": "x"}}, 10*time.Second, "", false)
	c.BaseURL = base
	// Pre-seed the scraped nonce so the turn does not try to rotate/scrape.
	c.nonce, c.buildLabel, c.scrapedAt, c.rotatedAt = "nonce", "bl", time.Now(), time.Now()
	p.client = c
	return p
}

func TestForkBranchesFromTriple(t *testing.T) {
	fake := &forkFake{}
	srv := fake.server(t)
	defer srv.Close()
	p := newForkProvider(t, srv.URL)

	if _, err := p.SendMessage("seed", "src"); err != nil { // → c_1 r_1 rc_1
		t.Fatalf("seed: %v", err)
	}
	if err := p.Fork("src", "dst"); err != nil {
		t.Fatalf("fork: %v", err)
	}
	if _, err := p.SendMessage("source moves on", "src"); err != nil { // from r_1 → r_2
		t.Fatal(err)
	}
	if got := fake.last(); got != [3]string{"c_1", "r_1", "rc_1"} {
		t.Fatalf("source turn sent %v", got)
	}
	if _, err := p.SendMessage("what if", "dst"); err != nil {
		t.Fatal(err)
	}
	if got := fake.last(); got != [3]string{"c_1", "r_1", "rc_1"} {
		t.Fatalf("forked turn sent %v, want the fork-point triple c_1/r_1/rc_1", got)
	}
	if _, err := p.SendMessage("source again", "src"); err != nil {
		t.Fatal(err)
	}
	if got := fake.last(); got != [3]string{"c_1", "r_2", "rc_2"} {
		t.Fatalf("source after fork sent %v, want c_1/r_2/rc_2 (unaffected)", got)
	}
	src, _ := p.convs.Get("src")
	dst, _ := p.convs.Get("dst")
	if src.TurnIndex != 3 || dst.TurnIndex != 2 || dst.branched {
		t.Fatalf("turn indices src=%d dst=%d branched=%v", src.TurnIndex, dst.TurnIndex, dst.branched)
	}

	if err := p.Fork("missing", "x"); !errors.Is(err, providers.ErrForkUnknownSession) {
		t.Fatalf("unknown source: %v", err)
	}
}

func TestForkFirstTurnDoesNotSelfHeal(t *testing.T) {
	fake := &forkFake{}
	srv := fake.server(t)
	defer srv.Close()
	p := newForkProvider(t, srv.URL)

	p.convs.Set("src", convState{TurnMeta: TurnMeta{ConversationID: "c_1", ResponseID: "r_dead", CandidateID: "rc_x", TurnIndex: 1}})
	if err := p.Fork("src", "dst"); err != nil {
		t.Fatal(err)
	}
	_, err := p.SendMessage("what if", "dst")
	if err == nil || !strings.Contains(err.Error(), "forked session") {
		t.Fatalf("err = %v, want a loud forked-session failure", err)
	}
	for _, m := range fake.all() {
		if m[0] == "" {
			t.Fatal("fork retried on a fresh thread")
		}
	}
	if _, err := p.SendMessage("plain", "src"); err != nil {
		t.Fatalf("plain thread self-heal: %v", err)
	}
}
