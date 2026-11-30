// Package ask is the one-shot client behind `chimera ask` and the standalone
// chimera-ask binary: a prompt (and optionally stdin) in, the answer out, with
// named sessions that keep one upstream conversation across invocations.
//
// It is stdlib-only, like internal/spin, so it can be linked into a ~5 MB
// static binary for containers, CI runners and git hooks.
package ask

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/chimera/chimera/internal/discover"
)

// Exit codes are part of the interface: hooks and scripts branch on them.
const (
	ExitOK        = 0 // answer printed
	ExitProvider  = 1 // the gateway answered, the turn failed
	ExitUsage     = 2 // bad flags, nothing to ask, unknown session
	ExitNoGateway = 3 // nothing reachable to ask
)

// maxStdin bounds piped context. The gateway caps request bodies at 2 MiB and
// JSON escaping inflates text, so anything past this would be rejected anyway
// — better to say so before the round trip, with the fix.
const maxStdin = 1 << 20

// IO is the process surface Run talks to, injectable for tests.
type IO struct {
	Stdin       io.Reader
	StdinIsTTY  bool // a terminal (or /dev/null) is not context
	Stdout      io.Writer
	StdoutIsTTY bool // streaming defaults on only for a human watching
	Stderr      io.Writer
	Getenv      func(string) string
	// HTTP is used for the turn itself; nil means a default client. The
	// per-request deadline comes from --timeout either way.
	HTTP *http.Client
	// Targets overrides the local port scan (tests); nil means 8000-8011.
	Targets []string
	// Now stamps session records; nil means time.Now.
	Now func() time.Time
}

// Main runs against the real process and returns the exit code.
func Main(prog, version string, args []string) int {
	return Run(prog, version, args, IO{
		Stdin:       os.Stdin,
		StdinIsTTY:  isCharDevice(os.Stdin),
		Stdout:      os.Stdout,
		StdoutIsTTY: isCharDevice(os.Stdout),
		Stderr:      os.Stderr,
		Getenv:      os.Getenv,
	})
}

// isCharDevice is the stdlib stand-in for isatty: true for a terminal (and
// for /dev/null, which is equally not context worth reading).
func isCharDevice(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

type options struct {
	session, model, baseURL, token, forget string
	cont, fresh, stream, noStream, asJSON  bool
	list, noStdin, verbose, version        bool
	timeout                                time.Duration
	streamSet                              bool
}

func usageText(prog string) string {
	return fmt.Sprintf(`usage: %[1]s [flags] [prompt...]

One turn against a Chimera gateway. Piped stdin is attached as context before
the prompt; the answer goes to stdout, errors to stderr.

  git diff | %[1]s "review this"
  %[1]s -s review-42 "and the tests?"     continue a named upstream conversation
  %[1]s -c "shorter, please"              continue whatever you asked last
  %[1]s -m chimera-deepseek "hello"       pick a provider (or: -m deepseek)
  %[1]s --sessions                        list named sessions

flags:
  -s, --session NAME   named session: same NAME, same upstream conversation
  -c, --continue       continue the most recent session (named or not)
      --new            start NAME over (fresh upstream conversation)
  -m, --model ID       model id or provider name      [env CHIMERA_MODEL]
      --base-url URL   gateway, e.g. http://host:8000/v1 [env CHIMERA_BASE_URL]
                       default: discover localhost:8000-8011
      --token TOKEN    bearer token  [env CHIMERA_TOKEN, API_TOKEN; default "chimera"]
      --stream         print as it arrives (default: on when stdout is a terminal)
      --no-stream      wait for the whole answer
      --json           raw JSON response (NDJSON chunks with --stream)
      --no-stdin       never read stdin (cron/CI runners with an open stdin)
      --timeout DUR    give up after DUR (default 5m)
      --sessions       list remembered sessions and exit
      --forget NAME    drop a remembered session and exit
  -v, --verbose        say which gateway/session was used (stderr)
      --version        print the version and exit

exit: 0 ok · 1 provider/gateway error · 2 usage · 3 no gateway reachable
`, prog)
}

// helpShown is parseArgs reporting that -h printed the usage: success, but
// nothing else to do. -1 means "carry on".
const helpShown = -2

func parseArgs(prog string, args []string, stderr io.Writer) (options, []string, int) {
	var o options
	fs := flag.NewFlagSet(prog, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&o.session, "s", "", "")
	fs.StringVar(&o.session, "session", "", "")
	fs.BoolVar(&o.cont, "c", false, "")
	fs.BoolVar(&o.cont, "continue", false, "")
	fs.BoolVar(&o.fresh, "new", false, "")
	fs.StringVar(&o.model, "m", "", "")
	fs.StringVar(&o.model, "model", "", "")
	fs.StringVar(&o.baseURL, "base-url", "", "")
	fs.StringVar(&o.token, "token", "", "")
	fs.BoolVar(&o.stream, "stream", false, "")
	fs.BoolVar(&o.noStream, "no-stream", false, "")
	fs.BoolVar(&o.asJSON, "json", false, "")
	fs.BoolVar(&o.noStdin, "no-stdin", false, "")
	fs.DurationVar(&o.timeout, "timeout", 5*time.Minute, "")
	fs.BoolVar(&o.list, "sessions", false, "")
	fs.StringVar(&o.forget, "forget", "", "")
	fs.BoolVar(&o.verbose, "v", false, "")
	fs.BoolVar(&o.verbose, "verbose", false, "")
	fs.BoolVar(&o.version, "version", false, "")

	// Flags may follow the prompt (`chimera ask "why?" -s foo`): the stdlib
	// parser stops at the first positional, so parse repeatedly. Everything
	// after a literal "--" is prompt, even if it starts with a dash.
	var tail []string
	for i, a := range args {
		if a == "--" {
			tail = args[i+1:]
			args = args[:i]
			break
		}
	}
	var pos []string
	rest := args
	for {
		if err := fs.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				fmt.Fprint(stderr, usageText(prog))
				return o, nil, helpShown
			}
			fmt.Fprintf(stderr, "%s: %v\n\n%s", prog, err, usageText(prog))
			return o, nil, ExitUsage
		}
		rest = fs.Args()
		if len(rest) == 0 {
			break
		}
		pos = append(pos, rest[0])
		rest = rest[1:]
	}
	pos = append(pos, tail...)
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "stream" {
			o.streamSet = true
		}
	})
	return o, pos, -1
}

// Run is Main with the process surface injected.
func Run(prog, version string, args []string, io_ IO) int {
	if io_.Getenv == nil {
		io_.Getenv = func(string) string { return "" }
	}
	if io_.Now == nil {
		io_.Now = time.Now
	}
	stderr := io_.Stderr
	fail := func(code int, format string, a ...any) int {
		fmt.Fprintf(stderr, prog+": "+format+"\n", a...)
		return code
	}

	o, pos, code := parseArgs(prog, args, stderr)
	switch {
	case code == helpShown:
		return ExitOK
	case code >= 0:
		return code
	}
	if o.version {
		fmt.Fprintf(io_.Stdout, "%s %s\n", prog, version)
		return ExitOK
	}

	store, serr := LoadStore(StatePath(io_.Getenv))
	if serr != nil {
		fmt.Fprintf(stderr, "%s: warning: session state %s unreadable (%v); named sessions start fresh\n", prog, store.path, serr)
	}

	if o.list {
		return listSessions(io_.Stdout, stderr, store)
	}
	if o.forget != "" {
		if _, ok := store.Sessions[o.forget]; !ok {
			return fail(ExitUsage, "no session named %q (see --sessions)", o.forget)
		}
		delete(store.Sessions, o.forget)
		if store.Last == o.forget {
			store.Last = ""
		}
		if err := store.Save(); err != nil {
			return fail(ExitProvider, "save %s: %v", store.path, err)
		}
		return ExitOK
	}

	if o.cont && o.session != "" {
		return fail(ExitUsage, "-c continues the last session; -s names one — pick one")
	}

	// ── what to send ────────────────────────────────────────────────
	prompt := strings.TrimSpace(strings.Join(pos, " "))
	var piped string
	if !o.noStdin && !io_.StdinIsTTY && io_.Stdin != nil {
		raw, err := readStdin(io_.Stdin, stderr, prog)
		if err != nil {
			return fail(ExitUsage, "read stdin: %v", err)
		}
		if len(raw) > maxStdin {
			return fail(ExitUsage, "stdin is over %d KiB; the gateway would refuse it — trim it first (e.g. | head -c 200000)", maxStdin>>10)
		}
		piped = string(raw)
	}
	content := compose(piped, prompt)
	if content == "" {
		fmt.Fprint(stderr, usageText(prog))
		return ExitUsage
	}

	// ── which conversation ─────────────────────────────────────────
	name := o.session
	var rec *Record
	switch {
	case o.cont:
		if store.Last != "" {
			name = store.Last
			rec = store.Sessions[name]
		} else {
			rec = store.Anon
		}
		if rec == nil {
			return fail(ExitUsage, "nothing to continue: no previous ask is remembered")
		}
	case name != "":
		rec = store.Sessions[name]
	}
	if rec == nil || o.fresh {
		r := &Record{ID: NewSessionID(name), Created: io_.Now()}
		if rec != nil {
			// --new on an existing name keeps where it lived unless overridden.
			r.BaseURL, r.Model = rec.BaseURL, rec.Model
		}
		rec = r
	}

	// ── which gateway ──────────────────────────────────────────────
	token := firstNonEmpty(o.token, io_.Getenv("CHIMERA_TOKEN"), io_.Getenv("API_TOKEN"), io_.Getenv("CHIMERA_API_KEY"), "chimera")
	base := firstNonEmpty(o.baseURL, io_.Getenv("CHIMERA_BASE_URL"), rec.BaseURL)
	model := firstNonEmpty(o.model, rec.Model, io_.Getenv("CHIMERA_MODEL"))
	base, model, code, err := resolveGateway(base, model, token, io_.Targets)
	if err != nil {
		return fail(code, "%v", err)
	}

	stream := io_.StdoutIsTTY && !o.asJSON
	if o.streamSet {
		stream = o.stream
	}
	if o.noStream {
		stream = false
	}

	if o.verbose {
		label := name
		if label == "" {
			label = "(unnamed)"
		}
		fmt.Fprintf(stderr, "→ %s · model %s · session %s %s · turn %d\n",
			base, orDash(model), label, rec.ID, rec.Turns+1)
	}

	// ── the turn ───────────────────────────────────────────────────
	ctx, cancel := contextWithTimeout(o.timeout)
	defer cancel()
	t := turn{
		base: base, token: token, model: model, session: rec.ID,
		content: content, stream: stream, asJSON: o.asJSON,
		http: io_.HTTP, out: io_.Stdout,
	}
	gotModel, err := t.do(ctx)
	if err != nil {
		var pe *errProvider
		var ue *errUnreachable
		switch {
		case errors.As(err, &ue):
			return fail(ExitNoGateway, "%v", err)
		case errors.As(err, &pe):
			return fail(ExitProvider, "%v", err)
		case errors.Is(err, context.DeadlineExceeded):
			return fail(ExitProvider, "no answer within %s (raise --timeout)", o.timeout)
		default:
			return fail(ExitProvider, "%v", err)
		}
	}

	// ── remember it ────────────────────────────────────────────────
	rec.BaseURL = base
	if gotModel != "" {
		rec.Model = gotModel
	} else if model != "" {
		rec.Model = model
	}
	rec.Turns++
	rec.Used = io_.Now()
	if name != "" {
		store.Sessions[name] = rec
	} else {
		store.Anon = rec
	}
	store.Last = name
	if err := store.Save(); err != nil {
		// The answer is already out; failing the command now would make a hook
		// discard it. Warn instead: only the follow-up is lost.
		fmt.Fprintf(stderr, "%s: warning: could not remember the session (%v); -s/-c will start fresh\n", prog, err)
	}
	return ExitOK
}

// stdinHintAfter is how long an open-but-silent stdin is waited on before
// saying so. Some runners (IDE tasks, agent shells, `ssh` without -n) hand a
// process a pipe that never closes; reading it blocks like `cat` would. The
// wait itself is right — `slow-build | chimera ask "summarize"` must get the
// build output — so the fix is to explain it, not to time it out.
var stdinHintAfter = 3 * time.Second

func readStdin(r io.Reader, stderr io.Writer, prog string) ([]byte, error) {
	type result struct {
		raw []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		raw, err := io.ReadAll(io.LimitReader(r, maxStdin+1))
		done <- result{raw, err}
	}()
	select {
	case res := <-done:
		return res.raw, res.err
	case <-time.After(stdinHintAfter):
		fmt.Fprintf(stderr, "%s: waiting for stdin to close (nothing piped? pass --no-stdin or </dev/null)\n", prog)
	}
	res := <-done
	return res.raw, res.err
}

// compose attaches piped context ahead of the prompt, fenced so the model can
// tell the two apart. The fence is one backtick longer than any run inside
// the context, so a diff full of Markdown cannot close it early.
func compose(context, prompt string) string {
	context = strings.TrimRight(context, "\r\n\t ")
	switch {
	case strings.TrimSpace(context) == "":
		return prompt
	case prompt == "":
		return context
	}
	longest, run := 0, 0
	for _, r := range context {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", max(3, longest+1))
	return fence + "\n" + context + "\n" + fence + "\n\n" + prompt
}

// resolveGateway settles base URL and model without spending the gateway's
// rate-limit token (see discover.Identify): an explicit address is checked
// against what it says it serves; otherwise the local ports are scanned and
// the first gateway that serves the model — or the first one at all — wins.
func resolveGateway(base, model, token string, targets []string) (string, string, int, error) {
	probe := discover.DefaultProbeClient()
	if base != "" {
		base = discover.NormalizeBase(base)
		if info, ok := discover.Identify(probe, base); ok {
			if model != "" && !info.Serves(model) {
				return "", "", ExitUsage, fmt.Errorf("%s serves %s, not %q\n  drop -m, or point --base-url at a gateway that has it",
					base, strings.Join(info.Providers, ", "), model)
			}
			if model == "" {
				model = info.DefaultModel()
			}
		}
		// Not a Chimera gateway, or not answering: the turn itself will say
		// which, with the right exit code.
		return base, model, -1, nil
	}

	if targets == nil {
		targets = discover.LocalTargets()
	}
	if infos := discover.IdentifyAll(probe, targets); len(infos) > 0 {
		info, err := discover.PickInfo(infos, model)
		if err != nil {
			return "", "", ExitNoGateway, err
		}
		if model == "" {
			model = info.DefaultModel()
		}
		return info.BaseURL, model, -1, nil
	}

	// Nothing identified itself as Chimera. Fall back to the TUI's full scan:
	// it recognises any OpenAI-compatible server and words a 401 or 429
	// differently from an empty port.
	list := discover.Scan(probe, targets, token)
	b, needChoice, err := discover.ResolveStartup(list, model, "")
	if err != nil {
		return "", "", ExitNoGateway, err
	}
	if needChoice {
		b, _ = discover.Preferred(list, "")
	}
	if model == "" {
		model = b.Model
	}
	return b.BaseURL, model, -1, nil
}

// errUnreachable is a turn that never connected. Exit code 3.
type errUnreachable struct {
	base string
	err  error
}

func (e *errUnreachable) Error() string {
	return fmt.Sprintf("no gateway reachable at %s\n  %v\n  start one:  chimera up deepseek      (or: chimera up)", e.base, e.err)
}

type turn struct {
	base, token, model, session, content string
	stream, asJSON                       bool
	http                                 *http.Client
	out                                  io.Writer
}

type chatRequest struct {
	Model    string    `json:"model,omitempty"`
	Messages []message `json:"messages"`
	Stream   bool      `json:"stream"`
}

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// rateLimitWaits paces retries of a 429 from the gateway's global limiter
// (burst 1 per RATE_LIMIT_SECONDS, default 2 s). The limiter answers before
// the turn starts, so re-sending is safe.
var rateLimitWaits = []time.Duration{2 * time.Second, 2 * time.Second}

// do sends one turn: exactly one user message, never history. The upstream
// conversation named by X-Session-Id already holds everything before it.
func (t turn) do(ctx context.Context) (string, error) {
	body, err := json.Marshal(chatRequest{
		Model:    t.model,
		Messages: []message{{Role: "user", Content: t.content}},
		Stream:   t.stream,
	})
	if err != nil {
		return "", err
	}
	client := t.http
	if client == nil {
		client = &http.Client{}
	}
	url := strings.TrimRight(t.base, "/") + "/chat/completions"

	var resp *http.Response
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+t.token)
		req.Header.Set("X-Session-Id", t.session)
		if t.stream {
			req.Header.Set("Accept", "text/event-stream")
		}
		resp, err = client.Do(req)
		if err != nil {
			if isDialError(err) {
				return "", &errUnreachable{base: t.base, err: err}
			}
			return "", err
		}
		if resp.StatusCode != http.StatusTooManyRequests || attempt >= len(rateLimitWaits) {
			break
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
		if strings.Contains(string(raw), "quota") { // monthly quota: waiting will not help
			return "", providerErr("gateway 429: %s", errorText(raw))
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(rateLimitWaits[attempt]):
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		msg := fmt.Sprintf("gateway %d: %s", resp.StatusCode, errorText(raw))
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			msg += "\n  pass the token the gateway was started with:  --token <token>  (or CHIMERA_TOKEN)"
		}
		return "", providerErr("%s", msg)
	}

	out := &escapeFilter{w: t.out}
	if t.stream && strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		var raw io.Writer
		if t.asJSON {
			raw = t.out
		}
		model, err := readStream(resp.Body, out, raw)
		if ferr := out.Flush(); err == nil {
			err = ferr
		}
		if err != nil {
			_ = out.EndLine() // keep the shell prompt off a half-printed line
			return model, err
		}
		return model, out.EndLine()
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return "", providerErr("read response: %v", err)
	}
	var cr struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Error *apiError `json:"error"`
	}
	if err := json.Unmarshal(raw, &cr); err != nil {
		return "", providerErr("decode response: %v", err)
	}
	if cr.Error != nil {
		return cr.Model, providerErr("%s", describeAPIError(cr.Error))
	}
	if len(cr.Choices) == 0 {
		return cr.Model, providerErr("%v", errNoChoices)
	}
	if t.asJSON {
		_, err := t.out.Write(append(bytes.TrimRight(raw, "\n"), '\n'))
		return cr.Model, err
	}
	if err := out.Write(cr.Choices[0].Message.Content); err != nil {
		return cr.Model, err
	}
	if err := out.Flush(); err != nil {
		return cr.Model, err
	}
	return cr.Model, out.EndLine()
}

// errorText pulls the message out of an error body, or returns it trimmed.
func errorText(raw []byte) string {
	var e struct {
		Error *apiError `json:"error"`
	}
	if json.Unmarshal(raw, &e) == nil && e.Error != nil {
		return describeAPIError(e.Error)
	}
	s := strings.TrimSpace(string(raw))
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	if s == "" {
		s = "(empty body)"
	}
	return s
}

// isDialError reports a connection that never opened: nothing is listening,
// the host does not resolve, or the route is down.
func isDialError(err error) bool {
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return true
	}
	var dns *net.DNSError
	return errors.As(err, &dns)
}

func contextWithTimeout(d time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		return context.WithCancel(context.Background())
	}
	return context.WithTimeout(context.Background(), d)
}

func listSessions(stdout, stderr io.Writer, s *Store) int {
	if len(s.Sessions) == 0 {
		fmt.Fprintf(stderr, "no named sessions yet (state: %s)\n  start one:  chimera ask -s <name> \"…\"\n", s.path)
		return ExitOK
	}
	names := make([]string, 0, len(s.Sessions))
	for n := range s.Sessions {
		names = append(names, n)
	}
	sort.Slice(names, func(i, j int) bool {
		a, b := s.Sessions[names[i]], s.Sessions[names[j]]
		if !a.Used.Equal(b.Used) {
			return a.Used.After(b.Used)
		}
		return names[i] < names[j]
	})
	fmt.Fprintf(stdout, "%-20s %5s  %-16s  %-18s  %-28s  %s\n", "NAME", "TURNS", "LAST USED", "MODEL", "GATEWAY", "SESSION ID")
	for _, n := range names {
		r := s.Sessions[n]
		used := "-"
		if !r.Used.IsZero() {
			used = r.Used.Local().Format("2006-01-02 15:04")
		}
		mark := ""
		if n == s.Last {
			mark = " *"
		}
		fmt.Fprintf(stdout, "%-20s %5d  %-16s  %-18s  %-28s  %s%s\n", n, r.Turns, used, orDash(r.Model), orDash(r.BaseURL), r.ID, mark)
	}
	return ExitOK
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
