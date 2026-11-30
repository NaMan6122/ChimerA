package canary

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chimera/chimera/internal/config"
	"github.com/chimera/chimera/internal/models"
	"github.com/chimera/chimera/internal/providers"
	"github.com/chimera/chimera/internal/providers/webapi"
	"github.com/go-rod/rod"
)

// fakeTransport is a hermetic stand-in for a browserless transport. Each
// behaviour mirrors a failure shape seen live; nothing here touches a network.
type fakeTransport struct {
	name    string
	initErr error
	sendErr error
	answer  string
	forget  bool          // answers every turn but never continues the thread
	hang    time.Duration // SendMessage blocks this long

	mu      sync.Mutex
	threads map[string][]string
}

func (f *fakeTransport) Name() string                     { return f.name }
func (f *fakeTransport) ModelID() string                  { return "chimera-" + f.name }
func (f *fakeTransport) NewChat() error                   { return nil }
func (f *fakeTransport) ExtractResponse() (string, error) { return "", nil }
func (f *fakeTransport) IsLoggedIn() (bool, error)        { return f.initErr == nil, nil }

func (f *fakeTransport) Init(_ *rod.Page, cfg *config.Config) error {
	if cfg.Provider != f.name {
		return fmt.Errorf("child config not isolated: provider=%q", cfg.Provider)
	}
	if _, err := webapi.LoadSession(cfg.SessionPath(f.name)); err != nil {
		return err
	}
	return f.initErr
}

func (f *fakeTransport) SendMessage(text, threadID string) (*models.ProviderResponse, error) {
	if f.hang > 0 {
		time.Sleep(f.hang)
	}
	if f.sendErr != nil {
		return nil, f.sendErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.threads == nil {
		f.threads = map[string][]string{}
	}
	history := f.threads[threadID]
	f.threads[threadID] = append(history, text)
	if strings.Contains(text, "What was the codeword") {
		if f.forget {
			return &models.ProviderResponse{Message: "I don't have a codeword."}, nil
		}
		for _, h := range history {
			if i := strings.Index(h, "codeword for later: "); i >= 0 {
				word := strings.TrimSuffix(strings.Fields(h[i+len("codeword for later: "):])[0], ".")
				return &models.ProviderResponse{Message: "**" + strings.ToLower(word) + "**"}, nil
			}
		}
		return &models.ProviderResponse{Message: "no idea"}, nil
	}
	return &models.ProviderResponse{Message: f.answer}, nil
}

var registerOnce sync.Once

// fakes are registered once per test binary under names no real vendor uses.
var fakes = map[string]*fakeTransport{
	"zc-ok":        {answer: "OK"},
	"zc-amnesiac":  {answer: "OK", forget: true},
	"zc-dead":      {initErr: fmt.Errorf("deepseek web session rejected (re-export x): %w", fmt.Errorf("%w: deepseek error 40003: INVALID_TOKEN", webapi.ErrSessionExpired))},
	"zc-drift":     {sendErr: &webapi.HTTPError{Status: 400, Body: `)]}' [["e",4,null,null,140]]`}},
	"zc-guest":     {sendErr: &webapi.HTTPError{Status: 429, Body: `{"status":10061,"message":"当前访客资源不足，请登录后再试"}`}},
	"zc-waf":       {sendErr: fmt.Errorf("%w: FAIL_SYS_USER_VALIDATE RGV587_ERROR", webapi.ErrWAF)},
	"zc-throttled": {sendErr: errors.New("deepseek: Messages too frequent. Try again later. (rate_limit_reached)")},
	"zc-empty":     {answer: "   "},
	"zc-hang":      {answer: "OK", hang: 2 * time.Second},
}

func registerFakes() {
	registerOnce.Do(func() {
		for n, f := range fakes {
			n, f := n, f
			f.name = n
			webapi.Register(n, func(*config.Config) providers.Provider {
				// A fresh instance per probe, like the real constructors.
				return &fakeTransport{name: n, initErr: f.initErr, sendErr: f.sendErr,
					answer: f.answer, forget: f.forget, hang: f.hang}
			})
		}
	})
}

func testCfg(t *testing.T, withSessions ...string) *config.Config {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{Provider: config.ProviderAll, AuthDir: filepath.Join(dir, "auth"), LogDir: dir}
	for _, n := range withSessions {
		if err := webapi.WriteSession(&webapi.Session{AccessToken: "t", Cookies: map[string]string{"c": "v"}}, cfg.SessionPath(n)); err != nil {
			t.Fatal(err)
		}
	}
	return cfg
}

func TestProbeClassifiesEveryShape(t *testing.T) {
	registerFakes()
	names := []string{"zc-ok", "zc-dead", "zc-drift", "zc-guest", "zc-waf", "zc-throttled", "zc-empty"}
	cfg := testCfg(t, names...)
	want := map[string]struct {
		class Class
		stage string
	}{
		"zc-ok":        {OK, "done"},
		"zc-dead":      {SessionExpired, "init"},
		"zc-drift":     {ProtocolDrift, "turn"},
		"zc-guest":     {SessionExpired, "turn"},
		"zc-waf":       {WAFChallenge, "turn"},
		"zc-throttled": {RateLimited, "turn"},
		"zc-empty":     {ProtocolDrift, "turn"},
	}
	results := Run(cfg, names, Options{Timeout: 5 * time.Second})
	if len(results) != len(names) {
		t.Fatalf("results = %d", len(results))
	}
	for i, r := range results {
		if r.Provider != names[i] {
			t.Fatalf("results out of order: %d is %s", i, r.Provider)
		}
		w := want[r.Provider]
		if r.Class != w.class || r.Stage != w.stage {
			t.Errorf("%s: got %s at %s (%s), want %s at %s", r.Provider, r.Class, r.Stage, r.Detail, w.class, w.stage)
		}
		if r.OK() != (w.class == OK) {
			t.Errorf("%s: OK() = %v", r.Provider, r.OK())
		}
		if !r.OK() && r.Hint == "" {
			t.Errorf("%s: failing result without a hint", r.Provider)
		}
		if r.At.IsZero() {
			t.Errorf("%s: no timestamp", r.Provider)
		}
	}
	if !strings.Contains(results[1].Hint, "chimera auth login zc-dead") {
		t.Errorf("session_expired hint = %q", results[1].Hint)
	}
}

func TestProbeNoSessionFile(t *testing.T) {
	registerFakes()
	cfg := testCfg(t) // no sessions written
	r := Probe(cfg, "zc-ok", Options{})
	if r.Class != NoSession || r.Stage != "session" || !strings.Contains(r.Detail, "no session file") {
		t.Fatalf("got %+v", r)
	}
}

func TestProbeUnregisteredProvider(t *testing.T) {
	cfg := testCfg(t, "zc-nope")
	r := Probe(cfg, "zc-nope", Options{})
	if r.Class != NoSession || !strings.Contains(r.Detail, "no browserless transport") {
		t.Fatalf("got %+v", r)
	}
}

func TestProbeTimeoutIsUnreachable(t *testing.T) {
	registerFakes()
	cfg := testCfg(t, "zc-hang")
	start := time.Now()
	r := Probe(cfg, "zc-hang", Options{Timeout: 150 * time.Millisecond})
	if time.Since(start) > time.Second {
		t.Fatalf("probe did not honour its timeout (%s)", time.Since(start))
	}
	if r.Class != Unreachable || r.Stage != "timeout" || !strings.Contains(r.Detail, "turn") {
		t.Fatalf("got %+v", r)
	}
}

func TestProbeContinuity(t *testing.T) {
	registerFakes()
	cfg := testCfg(t, "zc-ok", "zc-amnesiac")

	r := Probe(cfg, "zc-ok", Options{Continuity: true, Codeword: "TANGERINE-417", Timeout: 5 * time.Second})
	if r.Class != OK || r.Continuity == nil || !*r.Continuity {
		t.Fatalf("a thread that remembers must pass: %+v", r)
	}

	r = Probe(cfg, "zc-amnesiac", Options{Continuity: true, Codeword: "TANGERINE-417", Timeout: 5 * time.Second})
	if r.Class != ProtocolDrift || r.Stage != "continuity" || r.Continuity == nil || *r.Continuity {
		t.Fatalf("a thread that forgets must fail continuity: %+v", r)
	}
	if !strings.Contains(r.Detail, "TANGERINE-417") {
		t.Errorf("detail should name the codeword: %q", r.Detail)
	}

	// A random codeword is generated when none is given.
	r = Probe(cfg, "zc-ok", Options{Continuity: true, Timeout: 5 * time.Second})
	if r.Class != OK {
		t.Fatalf("random codeword round trip failed: %+v", r)
	}
}

func TestNormalizeMatchesReformattedCodewords(t *testing.T) {
	for _, s := range []string{"TANGERINE-417", "**tangerine 417**", "Tangerine417.", "The codeword was TANGERINE-417!"} {
		if !strings.Contains(normalize(s), normalize("TANGERINE-417")) {
			t.Errorf("%q did not match", s)
		}
	}
}
