package api

// Tests for the GitHub composite action's engine, scripts/ci/chimera-ask.sh.
// They run the real script (bash + curl + jq) against loopback httptest
// servers only: a stub that records exactly what the action sends, and the
// real gateway router in front of a fake stateful provider. No vendor traffic.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type scriptRun struct {
	stdout, stderr string
	outputs        map[string]string
	exitCode       int
}

func actionScript(t *testing.T) string {
	t.Helper()
	for _, bin := range []string{"bash", "curl", "jq"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not on PATH; the action needs bash, curl and jq", bin)
		}
	}
	p, err := filepath.Abs("../../scripts/ci/chimera-ask.sh")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// runAction runs the script with a minimal, explicit environment (nothing is
// inherited from a CI runner executing these tests) and parses $GITHUB_OUTPUT.
func runAction(t *testing.T, runnerTemp string, env map[string]string, stdin string) scriptRun {
	t.Helper()
	script := actionScript(t)
	outFile := filepath.Join(t.TempDir(), "github_output")
	if err := os.WriteFile(outFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", script)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"RUNNER_TEMP=" + runnerTemp,
		"GITHUB_OUTPUT=" + outFile,
		"CHIMERA_RETRY_DELAY=0",
	}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Stdin = strings.NewReader(stdin)
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("running script: %v", err)
	}
	raw, _ := os.ReadFile(outFile)
	return scriptRun{stdout: so.String(), stderr: se.String(), outputs: parseGitHubOutput(t, string(raw)), exitCode: code}
}

func parseGitHubOutput(t *testing.T, raw string) map[string]string {
	t.Helper()
	out := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(raw))
	sc.Buffer(make([]byte, 1<<20), 4<<20)
	for sc.Scan() {
		name, delim, ok := strings.Cut(sc.Text(), "<<")
		if !ok {
			t.Fatalf("GITHUB_OUTPUT line is not name<<DELIM: %q", sc.Text())
		}
		var val []string
		for sc.Scan() && sc.Text() != delim {
			val = append(val, sc.Text())
		}
		out[name] = strings.Join(val, "\n")
	}
	return out
}

// recordedRequest is what the stub saw for one call.
type recordedRequest struct {
	path    string
	headers http.Header
	body    struct {
		Model    string `json:"model"`
		Stream   bool   `json:"stream"`
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
}

// stubGateway answers each request with the next scripted (status, body),
// repeating the last one, and records every request.
type stubGateway struct {
	mu      sync.Mutex
	replies []stubReply
	reqs    []recordedRequest
}

type stubReply struct {
	status int
	body   string
}

func okReply(text string) stubReply {
	b, _ := json.Marshal(map[string]interface{}{
		"object":  "chat.completion",
		"choices": []map[string]interface{}{{"index": 0, "message": map[string]string{"role": "assistant", "content": text}, "finish_reason": "stop"}},
	})
	return stubReply{200, string(b)}
}

func (g *stubGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var rec recordedRequest
	rec.path = r.URL.Path
	rec.headers = r.Header.Clone()
	raw, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(raw, &rec.body)
	g.reqs = append(g.reqs, rec)
	rep := g.replies[len(g.replies)-1]
	if i := len(g.reqs) - 1; i < len(g.replies) {
		rep = g.replies[i]
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(rep.status)
	_, _ = io.WriteString(w, rep.body)
}

func (g *stubGateway) requests() []recordedRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]recordedRequest(nil), g.reqs...)
}

func TestActionSendsSessionAndOnlyTheNewMessage(t *testing.T) {
	g := &stubGateway{replies: []stubReply{okReply("READY"), okReply("1. nit: rename x")}}
	srv := httptest.NewServer(g)
	defer srv.Close()
	runner := t.TempDir()
	diff := filepath.Join(t.TempDir(), "pr.diff")
	if err := os.WriteFile(diff, []byte("+func x() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := map[string]string{
		"CHIMERA_BASE_URL": srv.URL, // no /v1: the script appends it
		"CHIMERA_TOKEN":    "tok-123",
		"CHIMERA_MODEL":    "chimera-deepseek",
		"GITHUB_RUN_ID":    "987",
		"GITHUB_JOB":       "review",
	}
	with := func(extra map[string]string) map[string]string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}

	r1 := runAction(t, runner, with(map[string]string{
		"CHIMERA_SYSTEM": "You review Go code.",
		"CHIMERA_PROMPT": "Here is the diff. Reply READY.",
		"CHIMERA_FILES":  diff,
	}), "")
	if r1.exitCode != 0 {
		t.Fatalf("turn 1 failed: %d\n%s", r1.exitCode, r1.stderr)
	}
	r2 := runAction(t, runner, with(map[string]string{
		"CHIMERA_SYSTEM": "You review Go code.",
		"CHIMERA_PROMPT": "Now list review comments.",
	}), "")
	if r2.exitCode != 0 {
		t.Fatalf("turn 2 failed: %d\n%s", r2.exitCode, r2.stderr)
	}

	reqs := g.requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2", len(reqs))
	}
	const wantSession = "gha-987-1-review"
	for i, rq := range reqs {
		if rq.path != "/v1/chat/completions" {
			t.Errorf("req %d path = %q", i, rq.path)
		}
		if got := rq.headers.Get("X-Session-Id"); got != wantSession {
			t.Errorf("req %d X-Session-Id = %q, want %q", i, got, wantSession)
		}
		if got := rq.headers.Get("Authorization"); got != "Bearer tok-123" {
			t.Errorf("req %d Authorization = %q", i, got)
		}
		if rq.body.Stream {
			t.Errorf("req %d asked for streaming; the action must use stream:false", i)
		}
		if rq.body.Model != "chimera-deepseek" {
			t.Errorf("req %d model = %q", i, rq.body.Model)
		}
	}

	// Turn 1: system + one user message carrying the prompt and the file.
	m1 := reqs[0].body.Messages
	if len(m1) != 2 || m1[0].Role != "system" || m1[1].Role != "user" {
		t.Fatalf("turn 1 messages = %+v, want [system user]", m1)
	}
	if !strings.Contains(m1[1].Content, "Here is the diff.") || !strings.Contains(m1[1].Content, "+func x() {}") {
		t.Fatalf("turn 1 user message lacks prompt or attached file: %q", m1[1].Content)
	}

	// Turn 2: exactly the new message — no history, no system, no diff.
	m2 := reqs[1].body.Messages
	if len(m2) != 1 || m2[0].Role != "user" || m2[0].Content != "Now list review comments." {
		t.Fatalf("turn 2 must carry only the new message, got %+v", m2)
	}

	if r2.outputs["response"] != "1. nit: rename x" {
		t.Errorf("response output = %q", r2.outputs["response"])
	}
	if r2.outputs["session-id"] != wantSession || r2.outputs["turn"] != "2" || r2.outputs["error"] != "" {
		t.Errorf("outputs = %v", r2.outputs)
	}
	if b, err := os.ReadFile(r2.outputs["response-file"]); err != nil || string(b) != "1. nit: rename x" {
		t.Errorf("response-file = %q, %v", b, err)
	}
}

func TestActionContinuesOneConversationThroughTheGateway(t *testing.T) {
	p := newConvProvider()
	gw := httptest.NewServer(multiTenantServer(t, p).Router())
	defer gw.Close()
	runner := t.TempDir()
	env := func(prompt string) map[string]string {
		return map[string]string{
			"CHIMERA_BASE_URL": gw.URL + "/v1",
			"CHIMERA_TOKEN":    "acme-token",
			"CHIMERA_MODEL":    "chimera-deepseek",
			"CHIMERA_SESSION":  "pr-42",
			"CHIMERA_PROMPT":   prompt,
		}
	}
	if r := runAction(t, runner, env("the diff is: +x"), ""); r.exitCode != 0 {
		t.Fatalf("turn 1: %s", r.stderr)
	}
	r := runAction(t, runner, env("review it"), "")
	if r.exitCode != 0 {
		t.Fatalf("turn 2: %s", r.stderr)
	}

	p.mu.Lock()
	calls := append([]sentTurn(nil), p.calls...)
	p.mu.Unlock()
	if len(calls) != 2 {
		t.Fatalf("provider calls = %d, want 2", len(calls))
	}
	if calls[1].text != "review it" {
		t.Fatalf("provider turn 2 received %q; only the new message should go upstream", calls[1].text)
	}
	if calls[0].thread != calls[1].thread {
		t.Fatalf("turns landed in different upstream threads: %q vs %q", calls[0].thread, calls[1].thread)
	}
	// The upstream conversation holds turn 1, so the reply can use it.
	if !strings.Contains(r.outputs["response"], "the diff is: +x") {
		t.Fatalf("turn 2 reply lost the conversation: %q", r.outputs["response"])
	}
}

func TestActionNeverEchoesTheToken(t *testing.T) {
	const secret = "sk-relay-SECRET-4242"
	g := &stubGateway{replies: []stubReply{{401, `{"error":{"type":"unauthorized","message":"unauthorized"}}`}}}
	srv := httptest.NewServer(g)
	defer srv.Close()
	r := runAction(t, t.TempDir(), map[string]string{
		"CHIMERA_BASE_URL": srv.URL,
		"CHIMERA_TOKEN":    secret,
		"CHIMERA_PROMPT":   "hi",
		"CHIMERA_SESSION":  "s1",
	}, "")
	if r.exitCode == 0 {
		t.Fatal("401 must fail the step")
	}
	all := r.stdout + r.stderr + strings.Join(mapValues(r.outputs), "\n")
	if strings.Contains(all, secret) {
		t.Fatalf("token leaked into output:\n%s", all)
	}
	if !strings.Contains(r.outputs["error"], "401") {
		t.Errorf("error output = %q, want a 401 explanation", r.outputs["error"])
	}

	// Under Actions the token is registered as a mask — the only line that
	// may carry it, and one the runner consumes instead of printing.
	r = runAction(t, t.TempDir(), map[string]string{
		"GITHUB_ACTIONS":   "true",
		"CHIMERA_BASE_URL": srv.URL,
		"CHIMERA_TOKEN":    secret,
		"CHIMERA_PROMPT":   "hi",
		"CHIMERA_SESSION":  "s1",
	}, "")
	if !strings.Contains(r.stdout, "::add-mask::"+secret) {
		t.Fatalf("token was not masked under Actions:\n%s", r.stdout)
	}
	for _, line := range strings.Split(r.stdout+r.stderr, "\n") {
		if strings.Contains(line, secret) && !strings.HasPrefix(line, "::add-mask::") {
			t.Fatalf("token printed outside the mask command: %q", line)
		}
	}
}

func mapValues(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

func TestActionErrorHandling(t *testing.T) {
	cases := []struct {
		name      string
		replies   []stubReply
		env       map[string]string
		wantExit  int
		wantCalls int
		wantErr   string
	}{
		{
			name:      "provider error is not retried (the turn may have been delivered)",
			replies:   []stubReply{{500, `{"error":{"type":"provider_error","message":"provider error: boom"}}`}},
			wantExit:  1,
			wantCalls: 1,
			wantErr:   "provider_error",
		},
		{
			name:      "relay outage is retried",
			replies:   []stubReply{{503, `<html>origin down</html>`}, okReply("fine")},
			wantExit:  0,
			wantCalls: 2,
		},
		{
			name:      "provider busy is retried",
			replies:   []stubReply{{504, `{"error":{"type":"provider_busy","message":"provider busy"}}`}, okReply("fine")},
			wantExit:  0,
			wantCalls: 2,
		},
		{
			name:      "quota exhaustion is not retried",
			replies:   []stubReply{{429, `{"error":{"type":"quota_exceeded","message":"monthly request quota exceeded"}}`}},
			wantExit:  1,
			wantCalls: 1,
			wantErr:   "quota_exceeded",
		},
		{
			name:      "retries are bounded",
			replies:   []stubReply{{502, `bad gateway`}},
			env:       map[string]string{"CHIMERA_RETRIES": "1"},
			wantExit:  1,
			wantCalls: 2,
			wantErr:   "HTTP 502",
		},
		{
			name:      "HTTP 200 carrying an error body fails",
			replies:   []stubReply{{200, `{"error":{"type":"provider_error","message":"stream broke"}}`}},
			wantExit:  1,
			wantCalls: 1,
			wantErr:   "error body",
		},
		{
			name:      "HTTP 200 that is not JSON fails",
			replies:   []stubReply{{200, `<html>Sign in to your tunnel</html>`}},
			wantExit:  1,
			wantCalls: 1,
			wantErr:   "not JSON",
		},
		{
			name:      "HTTP 200 without content fails",
			replies:   []stubReply{{200, `{"choices":[{"message":{"role":"assistant","content":""}}]}`}},
			wantExit:  1,
			wantCalls: 1,
			wantErr:   "no assistant content",
		},
		{
			name:      "fail-on-error=false reports and succeeds",
			replies:   []stubReply{{500, `{"error":{"type":"provider_error","message":"boom"}}`}},
			env:       map[string]string{"CHIMERA_FAIL_ON_ERROR": "false"},
			wantExit:  0,
			wantCalls: 1,
			wantErr:   "boom",
		},
		{
			name:      "workflow commands in server text are defanged",
			replies:   []stubReply{{500, `{"error":{"type":"provider_error","message":"::set-env name=X::y"}}`}},
			wantExit:  1,
			wantCalls: 1,
			wantErr:   ": :set-env",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := &stubGateway{replies: c.replies}
			srv := httptest.NewServer(g)
			defer srv.Close()
			env := map[string]string{
				"CHIMERA_BASE_URL": srv.URL,
				"CHIMERA_TOKEN":    "tok",
				"CHIMERA_PROMPT":   "hi",
				"CHIMERA_SESSION":  "s",
			}
			for k, v := range c.env {
				env[k] = v
			}
			r := runAction(t, t.TempDir(), env, "")
			if r.exitCode != c.wantExit {
				t.Errorf("exit = %d, want %d\n%s", r.exitCode, c.wantExit, r.stderr)
			}
			if n := len(g.requests()); n != c.wantCalls {
				t.Errorf("requests = %d, want %d", n, c.wantCalls)
			}
			if c.wantErr != "" && !strings.Contains(r.outputs["error"], c.wantErr) {
				t.Errorf("error output = %q, want it to mention %q", r.outputs["error"], c.wantErr)
			}
			if c.wantErr == "" && r.outputs["error"] != "" {
				t.Errorf("unexpected error output %q", r.outputs["error"])
			}
			if strings.Contains(r.stdout+r.stderr, "\n::set-env") {
				t.Error("server text reached the log as a workflow command")
			}
		})
	}
}

func TestActionRefusesPlainHTTPToRemoteHosts(t *testing.T) {
	// Nothing listens there and nothing must be attempted: the check runs
	// before any connection, so this stays hermetic.
	for _, u := range []string{"http://relay.example.invalid/v1", "http://203.0.113.9:8000"} {
		r := runAction(t, t.TempDir(), map[string]string{
			"CHIMERA_BASE_URL": u,
			"CHIMERA_TOKEN":    "tok",
			"CHIMERA_PROMPT":   "hi",
		}, "")
		if r.exitCode == 0 || !strings.Contains(r.outputs["error"], "plain http") {
			t.Errorf("%s: exit %d, error %q; want a plain-http refusal", u, r.exitCode, r.outputs["error"])
		}
	}
}

func TestActionTruncatesOversizedContext(t *testing.T) {
	g := &stubGateway{replies: []stubReply{okReply("ok")}}
	srv := httptest.NewServer(g)
	defer srv.Close()
	r := runAction(t, t.TempDir(), map[string]string{
		"CHIMERA_BASE_URL":  srv.URL,
		"CHIMERA_TOKEN":     "tok",
		"CHIMERA_PROMPT":    "triage this log",
		"CHIMERA_STDIN":     "true",
		"CHIMERA_MAX_CHARS": "300",
		"CHIMERA_SESSION":   "s",
	}, strings.Repeat("FAIL: TestX\n", 200))
	if r.exitCode != 0 {
		t.Fatalf("exit %d: %s", r.exitCode, r.stderr)
	}
	msgs := g.requests()[0].body.Messages
	got := msgs[len(msgs)-1].Content
	if !strings.HasPrefix(got, "triage this log") {
		t.Fatalf("the prompt itself must survive truncation: %q", got[:40])
	}
	if !strings.Contains(got, "context truncated by the chimera action") {
		t.Fatalf("truncation is not marked in the message")
	}
	if len(got) > 300+200 {
		t.Fatalf("message is %d bytes, cap was 300 (+marker)", len(got))
	}
}
