package canary

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chimera/chimera/internal/config"
)

// fakeGateway is a stateful /v1/chat/completions: per X-Session-Id it
// remembers the last codeword it was told, so a continuity probe passes only
// if the same session id is sent on both turns.
type fakeGateway struct {
	mu       sync.Mutex
	memory   map[string]string
	inflight atomic.Int32
	maxIn    atomic.Int32
	rate429  atomic.Int32 // answer this many gateway-limiter 429s first
	errFor   map[string]string
	sessions []string
	auth     []string
}

var codewordRe = regexp.MustCompile(`codeword for later: ([A-Z0-9-]+)`)

func (f *fakeGateway) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := f.inflight.Add(1)
		defer f.inflight.Add(-1)
		for {
			m := f.maxIn.Load()
			if n <= m || f.maxIn.CompareAndSwap(m, n) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond) // widen the window for overlap detection
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if f.rate429.Load() > 0 {
			f.rate429.Add(-1)
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"error":{"message":"rate limit exceeded, try again later","type":"rate_limit_exceeded"}}`)
			return
		}
		var req struct {
			Model    string `json:"model"`
			Stream   bool   `json:"stream"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Stream {
			t.Errorf("gateway canary must not stream")
		}
		sid := r.Header.Get("X-Session-Id")
		f.mu.Lock()
		f.sessions = append(f.sessions, sid)
		f.auth = append(f.auth, r.Header.Get("Authorization"))
		if body, ok := f.errFor[req.Model]; ok {
			f.mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, body)
			return
		}
		prompt := req.Messages[len(req.Messages)-1].Content
		answer := "OK"
		if m := codewordRe.FindStringSubmatch(prompt); m != nil {
			f.memory[sid] = m[1]
		} else if strings.Contains(prompt, "What was the codeword") {
			answer = f.memory[sid] // empty for an unknown session
		}
		f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": answer}}},
		})
	})
}

func newFake(t *testing.T) (*fakeGateway, *httptest.Server) {
	f := &fakeGateway{memory: map[string]string{}, errFor: map[string]string{}}
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)
	return f, srv
}

func TestGatewayProbeContinuity(t *testing.T) {
	f, srv := newFake(t)
	r := Probe(&config.Config{}, "deepseek", Options{Gateway: srv.URL + "/v1", Token: "tok", Continuity: true, Timeout: 5 * time.Second})
	if r.Class != OK || r.Continuity == nil || !*r.Continuity {
		t.Fatalf("probe = %+v, want ok with continuity", r)
	}
	if len(f.sessions) != 2 || f.sessions[0] == "" || f.sessions[0] != f.sessions[1] {
		t.Fatalf("both turns must share one X-Session-Id, got %q", f.sessions)
	}
	if f.auth[0] != "Bearer tok" {
		t.Fatalf("Authorization = %q", f.auth[0])
	}
}

func TestGatewayProbeTrustsErrorCode(t *testing.T) {
	f, srv := newFake(t)
	f.errFor["chimera-glm"] = `{"error":{"message":"provider error: ... re-export the session: chimera auth login glm","type":"provider_error","code":"session_expired"}}`
	f.errFor["chimera-grok"] = `{"error":{"message":"some new vendor wording","type":"provider_error","code":"entitlement"}}`
	f.errFor["chimera-kimi"] = `{"error":{"message":"provider error: kimi upstream error: unexpected","type":"provider_error"}}`
	opts := Options{Gateway: srv.URL + "/v1", Timeout: 5 * time.Second}
	for name, want := range map[string]Class{"glm": SessionExpired, "grok": Entitlement, "kimi": ProtocolDrift} {
		if r := Probe(&config.Config{}, name, opts); r.Class != want || r.Stage != "turn" {
			t.Errorf("%s: class=%s stage=%s, want %s/turn (%s)", name, r.Class, r.Stage, want, r.Detail)
		}
	}
}

func TestGatewayLimiterIsRetriedNotReported(t *testing.T) {
	f, srv := newFake(t)
	f.rate429.Store(2)
	g := newGatewayTurner(srv.URL+"/v1", "", "deepseek")
	g.rateWait = time.Millisecond
	if out, err := g.Send("hi", "s1"); err != nil || out != "OK" {
		t.Fatalf("Send after gateway 429s = %q, %v", out, err)
	}
	f.rate429.Store(10)
	if _, err := g.Send("hi", "s1"); Classify(err) != RateLimited {
		t.Fatalf("persistent 429 should classify rate_limited, got %v", err)
	}
}

func TestGatewayAuthAndModelErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"error":{"message":"invalid api key","type":"unauthorized"}}`)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":{"message":"no provider available for model chimera-x","type":"model_not_found"}}`)
	}))
	defer srv.Close()
	if r := Probe(&config.Config{}, "x", Options{Gateway: srv.URL + "/v1", Timeout: 5 * time.Second}); r.Class != Unreachable || !strings.Contains(r.Detail, "token") {
		t.Errorf("no token: %+v", r)
	}
	if r := Probe(&config.Config{}, "x", Options{Gateway: srv.URL + "/v1", Token: "t", Timeout: 5 * time.Second}); r.Class != NoSession {
		t.Errorf("model_not_found: %+v", r)
	}
	if r := Probe(&config.Config{}, "x", Options{Gateway: "http://127.0.0.1:1/v1", Timeout: 5 * time.Second}); r.Class != Unreachable {
		t.Errorf("dead gateway: %+v", r)
	}
}

func TestGatewayRunIsSequential(t *testing.T) {
	f, srv := newFake(t)
	Run(&config.Config{}, []string{"chatgpt", "deepseek", "kimi", "gemini"}, Options{Gateway: srv.URL + "/v1", Continuity: true, Timeout: 5 * time.Second})
	if m := f.maxIn.Load(); m != 1 {
		t.Fatalf("max concurrent gateway requests = %d, want 1 (one global limiter)", m)
	}
}
