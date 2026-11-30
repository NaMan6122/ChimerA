package ask_test

// Contract tests: the client against the real gateway router (internal/api)
// with a stub provider. The fakes in ask_test.go pin the client's own
// behaviour; these pin that it reads what the gateway actually writes —
// above all the HTTP 200 provider failure inside an SSE stream.

import (
	"bytes"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/chimera/chimera/internal/api"
	"github.com/chimera/chimera/internal/ask"
	"github.com/chimera/chimera/internal/config"
	"github.com/chimera/chimera/internal/models"
	"github.com/go-rod/rod"
)

type stubProvider struct {
	fail error

	mu      sync.Mutex
	prompts []string
	threads []string
}

func (s *stubProvider) Name() string                             { return "deepseek" }
func (s *stubProvider) ModelID() string                          { return "chimera-deepseek" }
func (s *stubProvider) Init(_ *rod.Page, _ *config.Config) error { return nil }
func (s *stubProvider) NewChat() error                           { return nil }
func (s *stubProvider) ExtractResponse() (string, error)         { return "", nil }
func (s *stubProvider) IsLoggedIn() (bool, error)                { return true, nil }
func (s *stubProvider) SendMessage(text, threadID string) (*models.ProviderResponse, error) {
	s.mu.Lock()
	s.prompts = append(s.prompts, text)
	s.threads = append(s.threads, threadID)
	s.mu.Unlock()
	if s.fail != nil {
		return nil, s.fail
	}
	return &models.ProviderResponse{Message: "answer #" + string(rune('0'+len(s.prompts))), ThreadID: threadID}, nil
}

func realGateway(t *testing.T, p *stubProvider) string {
	t.Helper()
	cfg := &config.Config{
		Provider:  "deepseek",
		APIToken:  "secret",
		APIHost:   "127.0.0.1",
		LogDir:    t.TempDir(),
		LogLevel:  "error",
		Transport: config.TransportWebAPI,
	}
	srv := httptest.NewServer(api.NewServer(cfg, p).Router())
	t.Cleanup(srv.Close)
	return srv.URL + "/v1"
}

func runAsk(t *testing.T, state string, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := ask.Run("chimera ask", "test", args, ask.IO{
		Stdin: strings.NewReader(""), StdinIsTTY: true,
		Stdout: &out, Stderr: &errb,
		Getenv: func(k string) string {
			if k == "CHIMERA_ASK_STATE" {
				return state
			}
			return ""
		},
	})
	return code, out.String(), errb.String()
}

func TestContractStreamingProviderFailureExitsOne(t *testing.T) {
	base := realGateway(t, &stubProvider{fail: errors.New("deepseek session expired")})
	state := filepath.Join(t.TempDir(), "s.json")
	code, out, errOut := runAsk(t, state, "--base-url", base, "--token", "secret", "--stream", "hi")
	if code != ask.ExitProvider {
		t.Fatalf("exit %d, want %d (stdout %q, stderr %q)", code, ask.ExitProvider, out, errOut)
	}
	if out != "" {
		t.Fatalf("provider error printed as the answer: %q", out)
	}
	if !strings.Contains(errOut, "session expired") {
		t.Fatalf("stderr = %q", errOut)
	}
}

func TestContractNonStreamingProviderFailureExitsOne(t *testing.T) {
	base := realGateway(t, &stubProvider{fail: errors.New("boom")})
	code, out, errOut := runAsk(t, filepath.Join(t.TempDir(), "s.json"), "--base-url", base, "--token", "secret", "hi")
	if code != ask.ExitProvider || out != "" || !strings.Contains(errOut, "boom") {
		t.Fatalf("exit %d stdout %q stderr %q", code, out, errOut)
	}
}

func TestContractSessionReachesTheProviderAsOneThread(t *testing.T) {
	p := &stubProvider{}
	base := realGateway(t, p)
	state := filepath.Join(t.TempDir(), "s.json")
	for i, args := range [][]string{
		{"--base-url", base, "--token", "secret", "-s", "pr", "first"},
		{"--token", "secret", "-s", "pr", "--stream", "second"},
	} {
		code, out, errOut := runAsk(t, state, args...)
		if code != ask.ExitOK {
			t.Fatalf("turn %d: exit %d stderr %q", i+1, code, errOut)
		}
		if want := "answer #" + string(rune('1'+i)) + "\n"; out != want {
			t.Fatalf("turn %d: stdout %q, want %q", i+1, out, want)
		}
	}
	if len(p.threads) != 2 || p.threads[0] == "" || p.threads[0] != p.threads[1] {
		t.Fatalf("provider threads = %q, want one pinned thread", p.threads)
	}
	if strings.Contains(p.prompts[1], "first") {
		t.Fatalf("turn 2 prompt carried history: %q", p.prompts[1])
	}

	code, _, errOut := runAsk(t, state, "--base-url", base, "--token", "wrong", "x")
	if code != ask.ExitProvider || !strings.Contains(errOut, "--token") {
		t.Fatalf("bad token: exit %d stderr %q", code, errOut)
	}
}
