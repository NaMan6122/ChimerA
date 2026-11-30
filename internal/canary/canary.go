package canary

import (
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/chimera/chimera/internal/config"
	"github.com/chimera/chimera/internal/providers"
	"github.com/chimera/chimera/internal/providers/webapi"
)

// DefaultPrompt is the minimal turn: cheap for the vendor, trivially checkable.
const DefaultPrompt = "Reply with the single word OK."

// DefaultTimeout bounds one provider's whole probe (init + turns).
const DefaultTimeout = 90 * time.Second

// Options tunes a probe.
type Options struct {
	// Prompt is the single-turn prompt (DefaultPrompt when empty). Ignored
	// with Continuity, whose first turn plants the codeword instead.
	Prompt string
	// Continuity adds a second turn on the same thread that must recall a
	// codeword planted by the first: proof the upstream conversation — not
	// just the credential — works.
	Continuity bool
	// Timeout bounds init + turns per provider (DefaultTimeout when zero).
	Timeout time.Duration
	// Codeword overrides the random continuity codeword (tests).
	Codeword string
	// Gateway, when set (an OpenAI base URL such as
	// http://127.0.0.1:8000/v1), probes THROUGH that running gateway instead
	// of driving transports in-process. Use it beside a long-lived gateway:
	// in-process probes refresh rotating credentials (kimi, glm, qwen) and
	// can strand the gateway's in-memory copy; through the gateway only one
	// process ever holds them. It can also reach DOM-only providers (claude).
	Gateway string
	// Token is the gateway bearer (Gateway mode only).
	Token string
}

// Result is one provider's probe outcome. It never carries credential
// material: Detail is an error message (transports quote paths and vendor
// bodies, never tokens) or a clip of the model's answer.
type Result struct {
	Provider string `json:"provider"`
	Class    Class  `json:"class"`
	// Stage is where the probe stopped or failed: session (file check),
	// init (login probe), turn, continuity, or timeout. "done" on success.
	Stage      string    `json:"stage"`
	LatencyMS  int64     `json:"latency_ms"`
	InitMS     int64     `json:"init_ms,omitempty"`
	TurnMS     int64     `json:"turn_ms,omitempty"`
	RecallMS   int64     `json:"recall_ms,omitempty"`
	Continuity *bool     `json:"continuity,omitempty"` // nil when not checked
	Detail     string    `json:"detail,omitempty"`
	Hint       string    `json:"hint,omitempty"`
	At         time.Time `json:"at"`

	latency time.Duration
}

// OK reports whether the probe passed.
func (r Result) OK() bool { return r.Class == OK }

// Latency is the probe's wall time.
func (r Result) Latency() time.Duration { return r.latency }

// Run probes every named provider in parallel (distinct vendors, distinct
// accounts) and returns results in the order of names. Through a gateway the
// probes run one at a time: the gateway has one global rate limiter.
func Run(cfg *config.Config, names []string, opts Options) []Result {
	out := make([]Result, len(names))
	if opts.Gateway != "" {
		for i, n := range names {
			out[i] = Probe(cfg, n, opts)
		}
		return out
	}
	var wg sync.WaitGroup
	for i, n := range names {
		wg.Add(1)
		go func(i int, n string) {
			defer wg.Done()
			out[i] = Probe(cfg, n, opts)
		}(i, n)
	}
	wg.Wait()
	return out
}

// Probe drives one provider's registered browserless transport in-process —
// the same constructor + Init the PROVIDER=all pool uses — and sends a real
// minimal turn. A passing Init is not enough: refresh, nonce and quota probes
// all succeeded on 2026-12-01 for providers whose every turn failed. Only a
// turn proves the chat path.
func Probe(cfg *config.Config, name string, opts Options) Result {
	start := time.Now()
	res := Result{Provider: name, At: start.UTC()}
	finish := func(r Result) Result {
		r.latency = time.Since(start)
		r.LatencyMS = r.latency.Milliseconds()
		if r.Class != OK && r.Hint == "" {
			r.Hint = Hint(r.Class, name)
		}
		return r
	}

	var t turner
	if opts.Gateway != "" {
		t = newGatewayTurner(opts.Gateway, opts.Token, name)
	} else if r, ok := inProcessTurner(cfg, name); ok {
		t = r.t
	} else {
		res.Class, res.Stage, res.Detail = r.res.Class, r.res.Stage, r.res.Detail
		return finish(res)
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}

	done := make(chan Result, 1)
	var stageMu sync.Mutex
	stage := "init"
	setStage := func(s string) {
		stageMu.Lock()
		stage = s
		stageMu.Unlock()
	}
	go func() {
		done <- drive(t, opts, setStage)
	}()

	select {
	case r := <-done:
		r.Provider, r.At = name, res.At
		return finish(r)
	case <-time.After(timeout):
		// The transport has no context to cancel; its own HTTP timeouts end
		// the goroutine later. The probe answers now.
		stageMu.Lock()
		s := stage
		stageMu.Unlock()
		res.Class, res.Stage = Unreachable, "timeout"
		res.Detail = fmt.Sprintf("%s: no answer within %s (timed out)", s, timeout)
		return finish(res)
	}
}

// turner is what a probe needs from a provider: a login step and turns on a
// thread. In-process it is the browserless transport; through a gateway it is
// /v1/chat/completions with X-Session-Id.
type turner interface {
	Init() error
	Send(prompt, threadID string) (string, error)
}

type preflight struct {
	t   turner
	res Result
}

// inProcessTurner checks the session file and the transport registry, then
// wraps the transport the way the PROVIDER=all pool builds it.
func inProcessTurner(cfg *config.Config, name string) (preflight, bool) {
	var res Result
	sessPath := cfg.SessionPath(name)
	if _, err := os.Stat(sessPath); err != nil {
		res.Class, res.Stage = NoSession, "session"
		if errors.Is(err, os.ErrNotExist) {
			res.Detail = "no session file at " + sessPath
		} else {
			res.Detail = clip(err.Error())
		}
		return preflight{res: res}, false
	}
	ctor, ok := webapi.Lookup(name)
	if !ok {
		res.Class, res.Stage = NoSession, "session"
		res.Detail = fmt.Sprintf("%s has no browserless transport (registered: %s)", name, strings.Join(webapi.Registered(), ", "))
		return preflight{res: res}, false
	}
	// Isolate the provider's config the way the pool does, so SessionPath
	// and ProviderURL never see "all".
	child := *cfg
	child.Provider = name
	return preflight{t: &transportTurner{p: ctor(&child), cfg: &child}}, true
}

type transportTurner struct {
	p   providers.Provider
	cfg *config.Config
}

func (t *transportTurner) Init() error { return t.p.Init(nil, t.cfg) }

func (t *transportTurner) Send(prompt, threadID string) (string, error) {
	resp, err := t.p.SendMessage(prompt, threadID)
	if err != nil || resp == nil {
		return "", err
	}
	return resp.Message, nil
}

// drive runs init + turn(s). It returns a Result without timing totals.
func drive(p turner, opts Options, setStage func(string)) Result {
	var r Result

	t0 := time.Now()
	err := p.Init()
	r.InitMS = time.Since(t0).Milliseconds()
	if err != nil {
		r.Class, r.Stage, r.Detail = Classify(err), "init", clip(err.Error())
		return r
	}

	threadID := fmt.Sprintf("canary-%d", time.Now().UnixNano())
	prompt := opts.Prompt
	if prompt == "" {
		prompt = DefaultPrompt
	}
	codeword := opts.Codeword
	if opts.Continuity {
		if codeword == "" {
			codeword = randomCodeword()
		}
		prompt = fmt.Sprintf("Remember this codeword for later: %s. For now, reply with the single word OK.", codeword)
	}

	setStage("turn")
	t1 := time.Now()
	answer, err := p.Send(prompt, threadID)
	r.TurnMS = time.Since(t1).Milliseconds()
	if err != nil {
		r.Class, r.Stage, r.Detail = Classify(err), "turn", clip(err.Error())
		return r
	}
	answer = strings.TrimSpace(answer)
	if answer == "" {
		r.Class, r.Stage, r.Detail = ProtocolDrift, "turn", "the turn succeeded but the answer was empty"
		return r
	}
	if !opts.Continuity {
		r.Class, r.Stage, r.Detail = OK, "done", "answered: "+quoteClip(answer)
		return r
	}

	setStage("continuity")
	t2 := time.Now()
	recall, err := p.Send("What was the codeword I asked you to remember? Reply with only the codeword.", threadID)
	r.RecallMS = time.Since(t2).Milliseconds()
	if err != nil {
		r.Class, r.Stage, r.Detail = Classify(err), "continuity", clip(err.Error())
		return r
	}
	recall = strings.TrimSpace(recall)
	remembered := strings.Contains(normalize(recall), normalize(codeword))
	r.Continuity = &remembered
	if !remembered {
		// The vendor answered both turns, so credential and protocol are
		// fine; the thread was not continued upstream (a dropped
		// conversation pointer, a fresh chat per turn).
		r.Class, r.Stage = ProtocolDrift, "continuity"
		r.Detail = fmt.Sprintf("second turn did not recall the codeword %s (answered %s) — the upstream thread was not continued", codeword, quoteClip(recall))
		return r
	}
	r.Class, r.Stage = OK, "done"
	r.Detail = "answered and recalled the codeword across turns"
	return r
}

// codewordWords are distinctive, tokenizer-friendly, and unlikely to appear
// in a model's answer by chance.
var codewordWords = []string{
	"TANGERINE", "OBSIDIAN", "MARIGOLD", "QUASAR", "LANTERN", "SAPPHIRE",
	"GLACIER", "NUTMEG", "ZEPHYR", "CINNABAR", "HELIX", "JUNIPER",
}

func randomCodeword() string {
	w, _ := rand.Int(rand.Reader, big.NewInt(int64(len(codewordWords))))
	n, _ := rand.Int(rand.Reader, big.NewInt(900))
	return fmt.Sprintf("%s-%d", codewordWords[w.Int64()], n.Int64()+100)
}

// normalize upper-cases and drops everything but letters and digits, so
// "Tangerine 417", "**TANGERINE-417**" and "tangerine417." all match.
func normalize(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToUpper(r))
		}
	}
	return b.String()
}

// clip keeps the first line of s, bounded, for tables and JSON.
func clip(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	r := []rune(s)
	if len(r) > 300 {
		return string(r[:299]) + "…"
	}
	return s
}

func quoteClip(s string) string {
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) > 60 {
		r = append(r[:59], '…')
	}
	return fmt.Sprintf("%q", string(r))
}
