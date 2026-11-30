package ask

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeGateway is an httptest stand-in for a Chimera gateway: GET / names the
// provider (as the real one does, outside the rate limiter), and every
// /v1/chat/completions request is recorded and answered by reply.
type fakeGateway struct {
	*httptest.Server
	provider string

	mu       sync.Mutex
	reqs     []recorded
	models   int // /v1/models hits: discovery must not need any
	reply    func(w http.ResponseWriter, req chatRequest, n int)
	statuses []int // optional per-request status overrides (e.g. 429 first)
}

type recorded struct {
	session string
	auth    string
	body    chatRequest
}

func newFake(t *testing.T, provider string, reply func(w http.ResponseWriter, req chatRequest, n int)) *fakeGateway {
	t.Helper()
	g := &fakeGateway{provider: provider, reply: reply}
	g.Server = httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.Close)
	return g
}

func (g *fakeGateway) serve(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/":
		fmt.Fprintf(w, `{"name":"Chimera Gateway","version":"test","status":"running","provider":%q}`, g.provider)
	case "/health":
		fmt.Fprint(w, `{"status":"ok"}`)
	case "/v1/models":
		g.mu.Lock()
		g.models++
		g.mu.Unlock()
		fmt.Fprintf(w, `{"object":"list","data":[{"id":"chimera-%s","owned_by":%q}]}`, g.provider, g.provider)
	case "/v1/chat/completions":
		var req chatRequest
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &req); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		g.mu.Lock()
		n := len(g.reqs)
		g.reqs = append(g.reqs, recorded{session: r.Header.Get("X-Session-Id"), auth: r.Header.Get("Authorization"), body: req})
		var status int
		if n < len(g.statuses) {
			status = g.statuses[n]
		}
		g.mu.Unlock()
		if status != 0 && status != http.StatusOK {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			fmt.Fprint(w, `{"error":{"type":"rate_limit_exceeded","message":"rate limit exceeded, try again later"}}`)
			return
		}
		g.reply(w, req, n)
	default:
		http.NotFound(w, r)
	}
}

func (g *fakeGateway) requests() []recorded {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]recorded(nil), g.reqs...)
}

func (g *fakeGateway) base() string { return g.URL + "/v1" }

// jsonAnswer replies non-streaming with text.
func jsonAnswer(text string) func(http.ResponseWriter, chatRequest, int) {
	return func(w http.ResponseWriter, req chatRequest, _ int) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "chatcmpl-1", "object": "chat.completion", "model": "chimera-deepseek",
			"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": text}, "finish_reason": "stop"}},
		})
	}
}

// sse writes the gateway's streaming shape: role chunk, content chunks, then
// either a clean finish + [DONE] or (errMsg != "") the in-stream error chunk
// the gateway sends after headers are committed — HTTP 200, no [DONE].
func sse(parts []string, errMsg string, done bool) func(http.ResponseWriter, chatRequest, int) {
	return func(w http.ResponseWriter, req chatRequest, _ int) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		chunk := func(delta map[string]any, finish string) {
			ch := map[string]any{"index": 0, "delta": delta}
			if finish != "" {
				ch["finish_reason"] = finish
			}
			b, _ := json.Marshal(map[string]any{"id": "x", "object": "chat.completion.chunk", "model": "chimera-deepseek", "choices": []any{ch}})
			fmt.Fprintf(w, "data: %s\n\n", b)
			fl.Flush()
		}
		chunk(map[string]any{"role": "assistant"}, "")
		if errMsg != "" {
			chunk(map[string]any{"content": "Error: " + errMsg}, "stop")
			return
		}
		for _, p := range parts {
			chunk(map[string]any{"content": p}, "")
		}
		if done {
			chunk(map[string]any{}, "stop")
			fmt.Fprint(w, "data: [DONE]\n\n")
		}
	}
}

type harness struct {
	t      *testing.T
	env    map[string]string
	state  string
	stdout bytes.Buffer
	stderr bytes.Buffer
}

func newHarness(t *testing.T) *harness {
	dir := t.TempDir()
	state := filepath.Join(dir, "ask-sessions.json")
	return &harness{t: t, state: state, env: map[string]string{"CHIMERA_ASK_STATE": state}}
}

// run executes one invocation. stdin == "" means a terminal (nothing piped).
func (h *harness) run(stdin string, targets []string, args ...string) int {
	h.stdout.Reset()
	h.stderr.Reset()
	return Run("chimera ask", "test", args, IO{
		Stdin:      strings.NewReader(stdin),
		StdinIsTTY: stdin == "",
		Stdout:     &h.stdout,
		Stderr:     &h.stderr,
		Getenv:     func(k string) string { return h.env[k] },
		Targets:    targets,
	})
}

// deadTarget is an address nothing listens on.
func deadTarget(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return "http://" + addr + "/v1"
}

func TestNonStreamingAttachesStdinAndSendsOneMessage(t *testing.T) {
	g := newFake(t, "deepseek", jsonAnswer("looks fine"))
	h := newHarness(t)
	code := h.run("diff --git a/x b/x\n+hello\n", nil, "--base-url", g.base(), "--token", "tok", "review this")
	if code != ExitOK {
		t.Fatalf("exit %d, stderr: %s", code, h.stderr.String())
	}
	if got := h.stdout.String(); got != "looks fine\n" {
		t.Fatalf("stdout = %q", got)
	}
	reqs := g.requests()
	if len(reqs) != 1 {
		t.Fatalf("requests = %d", len(reqs))
	}
	r := reqs[0]
	if r.auth != "Bearer tok" {
		t.Errorf("auth = %q", r.auth)
	}
	if !strings.HasPrefix(r.session, "ask-") {
		t.Errorf("X-Session-Id = %q, want a fresh ask-* id", r.session)
	}
	if len(r.body.Messages) != 1 || r.body.Messages[0].Role != "user" {
		t.Fatalf("messages = %+v, want exactly one user message", r.body.Messages)
	}
	want := "```\ndiff --git a/x b/x\n+hello\n```\n\nreview this"
	if r.body.Messages[0].Content != want {
		t.Errorf("content = %q, want %q", r.body.Messages[0].Content, want)
	}
	if r.body.Model != "chimera-deepseek" {
		t.Errorf("model = %q, want the gateway's own (from GET /)", r.body.Model)
	}
	if r.body.Stream {
		t.Error("stream requested although stdout is not a terminal")
	}
}

func TestNamedSessionKeepsOneUpstreamConversation(t *testing.T) {
	g := newFake(t, "deepseek", jsonAnswer("ok"))
	h := newHarness(t)
	if code := h.run("", nil, "--base-url", g.base(), "-s", "review-42", "first question"); code != ExitOK {
		t.Fatalf("turn 1 exit %d: %s", code, h.stderr.String())
	}
	// Flags after the prompt must work too.
	if code := h.run("", nil, "and the tests?", "-s", "review-42", "--base-url", g.base()); code != ExitOK {
		t.Fatalf("turn 2 exit %d: %s", code, h.stderr.String())
	}
	reqs := g.requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d", len(reqs))
	}
	if reqs[0].session == "" || reqs[0].session != reqs[1].session {
		t.Fatalf("session ids differ: %q vs %q", reqs[0].session, reqs[1].session)
	}
	if !strings.Contains(reqs[0].session, "review-42") {
		t.Errorf("session id %q does not carry the name", reqs[0].session)
	}
	// Stateful upstream: turn 2 carries only the new message, never history.
	second := reqs[1].body.Messages
	if len(second) != 1 || second[0].Content != "and the tests?" {
		t.Fatalf("turn 2 messages = %+v, want only the new message", second)
	}

	// The record remembers the gateway, so turn 3 needs no --base-url at all.
	if code := h.run("", []string{deadTarget(t)}, "-s", "review-42", "third"); code != ExitOK {
		t.Fatalf("turn 3 exit %d: %s", code, h.stderr.String())
	}
	if got := g.requests()[2].session; got != reqs[0].session {
		t.Fatalf("turn 3 session = %q, want %q", got, reqs[0].session)
	}

	// --new starts the name over with a fresh upstream conversation.
	if code := h.run("", nil, "-s", "review-42", "--new", "fresh start"); code != ExitOK {
		t.Fatalf("--new exit %d: %s", code, h.stderr.String())
	}
	if got := g.requests()[3].session; got == reqs[0].session || !strings.Contains(got, "review-42") {
		t.Fatalf("--new session = %q, want a new review-42 id", got)
	}

	// --sessions lists it with its turn count.
	if code := h.run("", nil, "--sessions"); code != ExitOK {
		t.Fatalf("--sessions exit %d", code)
	}
	out := h.stdout.String()
	if !strings.Contains(out, "review-42") || !strings.Contains(out, g.requests()[3].session) {
		t.Fatalf("--sessions output:\n%s", out)
	}
}

func TestUnnamedAsksAreFreshAndContinueFollowsTheLast(t *testing.T) {
	g := newFake(t, "deepseek", jsonAnswer("ok"))
	h := newHarness(t)
	h.run("", nil, "--base-url", g.base(), "one")
	h.run("", nil, "--base-url", g.base(), "two")
	if code := h.run("", nil, "-c", "follow up"); code != ExitOK {
		t.Fatalf("-c exit %d: %s", code, h.stderr.String())
	}
	reqs := g.requests()
	if reqs[0].session == reqs[1].session {
		t.Fatal("two unnamed asks shared a conversation")
	}
	if reqs[2].session != reqs[1].session {
		t.Fatalf("-c used %q, want the last ask's %q", reqs[2].session, reqs[1].session)
	}
}

func TestStreamingPrintsDeltasAndStripsSplitEscapeTags(t *testing.T) {
	g := newFake(t, "deepseek", sse([]string{"Hello ", "<esc", "ape>wor", "ld</escape", ">!"}, "", true))
	h := newHarness(t)
	code := h.run("", nil, "--base-url", g.base(), "--stream", "hi")
	if code != ExitOK {
		t.Fatalf("exit %d: %s", code, h.stderr.String())
	}
	if got := h.stdout.String(); got != "Hello world!\n" {
		t.Fatalf("stdout = %q", got)
	}
	if !g.requests()[0].body.Stream {
		t.Error("--stream did not request a stream")
	}
}

// The gateway commits 200 + SSE headers before the provider answers, so a
// provider failure arrives inside the stream. It must not be printed as the
// answer, and the exit code must say it failed.
func TestStreamingHTTP200ErrorExitsNonZero(t *testing.T) {
	g := newFake(t, "deepseek", sse(nil, "session expired: run chimera auth login deepseek", false))
	h := newHarness(t)
	code := h.run("", nil, "--base-url", g.base(), "--stream", "-s", "x", "hi")
	if code != ExitProvider {
		t.Fatalf("exit %d, want %d; stdout %q", code, ExitProvider, h.stdout.String())
	}
	if h.stdout.Len() != 0 {
		t.Fatalf("error leaked to stdout: %q", h.stdout.String())
	}
	if !strings.Contains(h.stderr.String(), "session expired") {
		t.Fatalf("stderr = %q", h.stderr.String())
	}
	// A failed first turn is not remembered as a conversation.
	h.run("", nil, "--sessions")
	if strings.Contains(h.stdout.String(), "x ") {
		t.Fatalf("failed session was recorded:\n%s", h.stdout.String())
	}
}

func TestStreamingWithoutDoneIsAFailure(t *testing.T) {
	g := newFake(t, "deepseek", sse([]string{"partial"}, "", false))
	h := newHarness(t)
	if code := h.run("", nil, "--base-url", g.base(), "--stream", "hi"); code != ExitProvider {
		t.Fatalf("exit %d, want %d", code, ExitProvider)
	}
	if !strings.Contains(h.stderr.String(), "[DONE]") {
		t.Fatalf("stderr = %q", h.stderr.String())
	}
}

func TestNon200IsAProviderError(t *testing.T) {
	g := newFake(t, "deepseek", func(w http.ResponseWriter, _ chatRequest, _ int) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(500)
		fmt.Fprint(w, `{"error":{"type":"provider_error","message":"provider error: boom"}}`)
	})
	h := newHarness(t)
	if code := h.run("", nil, "--base-url", g.base(), "hi"); code != ExitProvider {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(h.stderr.String(), "boom") || h.stdout.Len() != 0 {
		t.Fatalf("stdout %q stderr %q", h.stdout.String(), h.stderr.String())
	}
}

func TestRateLimitIsRetried(t *testing.T) {
	saved := rateLimitWaits
	rateLimitWaits = []time.Duration{10 * time.Millisecond, 10 * time.Millisecond}
	t.Cleanup(func() { rateLimitWaits = saved })

	g := newFake(t, "deepseek", jsonAnswer("ok"))
	g.statuses = []int{429}
	h := newHarness(t)
	if code := h.run("", nil, "--base-url", g.base(), "hi"); code != ExitOK {
		t.Fatalf("exit %d: %s", code, h.stderr.String())
	}
	if n := len(g.requests()); n != 2 {
		t.Fatalf("requests = %d, want 2 (one 429, one retry)", n)
	}
}

func TestJSONPrintsRawResponse(t *testing.T) {
	g := newFake(t, "deepseek", jsonAnswer("ok"))
	h := newHarness(t)
	if code := h.run("", nil, "--base-url", g.base(), "--json", "hi"); code != ExitOK {
		t.Fatalf("exit %d", code)
	}
	var v map[string]any
	if err := json.Unmarshal(h.stdout.Bytes(), &v); err != nil || v["object"] != "chat.completion" {
		t.Fatalf("stdout is not the raw response: %q (%v)", h.stdout.String(), err)
	}
}

func TestDiscoveryPicksByModelWithoutSpendingTheRateLimit(t *testing.T) {
	ds := newFake(t, "deepseek", jsonAnswer("from deepseek"))
	kimi := newFake(t, "kimi", jsonAnswer("from kimi"))
	h := newHarness(t)
	targets := []string{deadTarget(t), ds.base(), kimi.base()}

	if code := h.run("", targets, "-m", "kimi", "hi"); code != ExitOK {
		t.Fatalf("exit %d: %s", code, h.stderr.String())
	}
	if h.stdout.String() != "from kimi\n" {
		t.Fatalf("stdout = %q", h.stdout.String())
	}
	if code := h.run("", targets, "hi"); code != ExitOK || h.stdout.String() != "from deepseek\n" {
		t.Fatalf("no -m: exit %d stdout %q, want the first gateway in port order", code, h.stdout.String())
	}
	if ds.models+kimi.models != 0 {
		t.Fatalf("discovery hit /v1/models %d times; it must use GET / (outside the limiter)", ds.models+kimi.models)
	}
	if code := h.run("", targets, "-m", "chimera-grok", "hi"); code != ExitNoGateway {
		t.Fatalf("unserved model: exit %d, want %d", code, ExitNoGateway)
	}
}

func TestExplicitBaseRejectsAModelItDoesNotServe(t *testing.T) {
	g := newFake(t, "deepseek", jsonAnswer("ok"))
	h := newHarness(t)
	if code := h.run("", nil, "--base-url", g.base(), "-m", "chimera-kimi", "hi"); code != ExitUsage {
		t.Fatalf("exit %d, want %d", code, ExitUsage)
	}
	if len(g.requests()) != 0 {
		t.Fatal("a turn was sent to a gateway that would have silently rerouted it")
	}
}

func TestNoGatewayExitsThree(t *testing.T) {
	h := newHarness(t)
	if code := h.run("", []string{deadTarget(t)}, "hi"); code != ExitNoGateway {
		t.Fatalf("scan: exit %d, want %d (%s)", code, ExitNoGateway, h.stderr.String())
	}
	if code := h.run("", nil, "--base-url", deadTarget(t), "hi"); code != ExitNoGateway {
		t.Fatalf("explicit base: exit %d, want %d (%s)", code, ExitNoGateway, h.stderr.String())
	}
	h.env["CHIMERA_BASE_URL"] = deadTarget(t)
	if code := h.run("", nil, "hi"); code != ExitNoGateway {
		t.Fatalf("env base: exit %d, want %d", code, ExitNoGateway)
	}
}

func TestUsageErrors(t *testing.T) {
	h := newHarness(t)
	if code := h.run("", nil); code != ExitUsage {
		t.Fatalf("nothing to ask: exit %d", code)
	}
	if code := h.run("", nil, "--bogus"); code != ExitUsage {
		t.Fatalf("unknown flag: exit %d", code)
	}
	if code := h.run("", nil, "-c", "hi"); code != ExitUsage {
		t.Fatalf("-c with no history: exit %d", code)
	}
	if code := h.run("", nil, "--forget", "nope"); code != ExitUsage {
		t.Fatalf("--forget unknown: exit %d", code)
	}
	if code := h.run("", nil, "-h"); code != ExitOK {
		t.Fatalf("-h: exit %d", code)
	}
}

func TestEnvTokenAndStdinOnlyPrompt(t *testing.T) {
	g := newFake(t, "deepseek", jsonAnswer("4"))
	h := newHarness(t)
	h.env["CHIMERA_BASE_URL"] = g.base()
	h.env["API_TOKEN"] = "from-env"
	if code := h.run("what is 2+2?\n", nil); code != ExitOK {
		t.Fatalf("exit %d: %s", code, h.stderr.String())
	}
	r := g.requests()[0]
	if r.auth != "Bearer from-env" || r.body.Messages[0].Content != "what is 2+2?" {
		t.Fatalf("auth %q content %q", r.auth, r.body.Messages[0].Content)
	}
}

func TestComposeFenceOutgrowsBackticksInContext(t *testing.T) {
	got := compose("a ```` b", "q")
	if !strings.HasPrefix(got, "`````\n") {
		t.Fatalf("fence too short: %q", got)
	}
	if compose("   \n", "q") != "q" {
		t.Fatal("blank stdin should not be attached")
	}
}
