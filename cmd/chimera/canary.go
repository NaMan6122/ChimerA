package main

// canary.go — `chimera canary`: one real minimal turn per provider, classified.
//
// doctor answers "is the install sane?" from local disk; canary answers "does
// a turn actually work right now?" by driving each provider's browserless
// transport in-process (the same constructor + Init the PROVIDER=all pool
// uses — no running gateway needed) and sending a real prompt. Every outcome
// lands in the closed vocabulary of internal/canary, so a dead session reads
// session_expired here, in doctor --probe, and in the gateway's errors alike.

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/chimera/chimera/internal/canary"
	"github.com/chimera/chimera/internal/config"
	"github.com/chimera/chimera/internal/logging"
	"github.com/chimera/chimera/internal/providers/webapi"
	"github.com/chimera/chimera/internal/telemetry"
)

const canaryUsage = `Usage: chimera canary [provider|all] [--json] [--continuity] [--timeout dur]
                      [--gateway URL [--token T]]
                      [--interval dur [--metrics-addr host:port]] [-v]

Sends one real minimal turn to each provider that has a session and classifies
the outcome:

  ok               a real answer came back
  session_expired  the stored credential was rejected (or is a guest session)
  protocol_drift   session alive, request rejected or garbled — the vendor moved
  entitlement      session alive, the plan does not include the model/mode
  waf_challenge    an anti-bot wall answered instead of the API
  rate_limited     the account is being throttled
  unreachable      the vendor did not answer (network, timeout, 5xx)
  no_session       no usable session file

Providers are driven in-process through their browserless transports (the
same code path as PROVIDER=all); no gateway needs to be running. This makes
real vendor calls: each probe is one chat turn (two with --continuity) on the
account behind the session, and appears in that account's history.

With --gateway the turns go THROUGH a running gateway instead
(/v1/chat/completions + X-Session-Id), one provider at a time. Use this beside
any long-lived gateway: only the gateway touches the credentials, and it can
also probe providers the in-process mode cannot (claude, via DOM). With
"all", providers the gateway skipped at startup (dead session at boot) are
reported as failures from its /v1/health/providers instead of vanishing.

Flags:
  --json             machine-readable output (one JSON document per round)
  --continuity       add a second turn on the same thread that must recall a
                     codeword planted by the first (proves upstream threading)
  --timeout <dur>    per-provider budget for init + turns (default 90s)
  --gateway <url>    probe through a running gateway (e.g. http://127.0.0.1:8000/v1)
  --token <t>        gateway bearer (default $CHIMERA_TOKEN, then API_TOKEN)
  --interval <dur>   loop forever, one round per interval, and serve metrics
  --metrics-addr     where --interval serves /metrics and /canary
                     (default 127.0.0.1:9469; "" disables)
  -v                 provider logs to stderr

Exit status: 0 when every probed provider is ok, 1 otherwise, 2 on usage
errors. With "all" (the default), providers without a session file are listed
as no_session but do not fail the run; naming a provider without one does.

Caution (in-process mode): transports that rotate refresh tokens on use (kimi,
glm, qwen) write the rotated token back to the session file. A gateway already
running against the same AUTH_DIR keeps the old token in memory, so a canary
round can strand it. Beside a running gateway, use --gateway.
`

// canaryOptions is the parsed command line.
type canaryOptions struct {
	Target      string // provider name or "all"
	JSON        bool
	Continuity  bool
	Timeout     time.Duration
	Interval    time.Duration
	MetricsAddr string
	Verbose     bool
	Gateway     string
	Token       string
}

// parseCanaryArgs accepts the provider anywhere among the flags:
// `canary deepseek --json` and `canary --json deepseek` are the same.
func parseCanaryArgs(args []string) (canaryOptions, error) {
	o := canaryOptions{Target: "all"}
	fs := flag.NewFlagSet("canary", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.BoolVar(&o.JSON, "json", false, "")
	fs.BoolVar(&o.Continuity, "continuity", false, "")
	fs.DurationVar(&o.Timeout, "timeout", canary.DefaultTimeout, "")
	fs.DurationVar(&o.Interval, "interval", 0, "")
	fs.StringVar(&o.MetricsAddr, "metrics-addr", "127.0.0.1:9469", "")
	fs.BoolVar(&o.Verbose, "v", false, "")
	fs.StringVar(&o.Gateway, "gateway", "", "")
	fs.StringVar(&o.Token, "token", "", "")

	var positional []string
	rest := args
	for {
		if err := fs.Parse(rest); err != nil {
			return o, err
		}
		if fs.NArg() == 0 {
			break
		}
		positional = append(positional, fs.Arg(0))
		rest = fs.Args()[1:]
	}
	switch len(positional) {
	case 0:
	case 1:
		o.Target = strings.ToLower(positional[0])
	default:
		return o, fmt.Errorf("expected at most one provider, got %s", strings.Join(positional, ", "))
	}
	if o.Interval < 0 || (o.Interval > 0 && o.Interval < 10*time.Second) {
		return o, fmt.Errorf("--interval must be at least 10s (every round is a real turn per provider)")
	}
	if o.Timeout <= 0 {
		return o, fmt.Errorf("--timeout must be positive")
	}
	return o, nil
}

// canaryTargets resolves the provider list. explicit reports a named
// provider (whose missing session is a failure, not a skip).
func canaryTargets(target string) (names []string, explicit bool, err error) {
	registered := webapi.Registered()
	if target == "all" {
		return registered, false, nil
	}
	for _, n := range registered {
		if n == target {
			return []string{n}, true, nil
		}
	}
	return nil, true, fmt.Errorf("%q has no browserless transport; canary drives: %s (claude is DOM-only — use `chimera smoke` against a running gateway)",
		target, strings.Join(registered, ", "))
}

// gatewayLimiterWait spaces retries when the gateway's own limiter (one
// request per RATE_LIMIT_SECONDS across every /v1 path) answers 429.
var gatewayLimiterWait = 2500 * time.Millisecond

// gatewayGet GETs base+path, retrying the gateway's own 429s a few times.
func gatewayGet(base, path, token string) (int, []byte, error) {
	client := &http.Client{Timeout: 15 * time.Second}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequest(http.MethodGet, strings.TrimRight(base, "/")+path, nil)
		if err != nil {
			return 0, nil, fmt.Errorf("--gateway: %v", err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			return 0, nil, fmt.Errorf("gateway %s unreachable: %v", base, err)
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests && attempt < 4 {
			time.Sleep(gatewayLimiterWait)
			continue
		}
		return resp.StatusCode, b, nil
	}
}

// gatewayTargets asks the gateway which providers it serves (one GET
// /v1/models — that endpoint is throttled, so it is not repeated per probe)
// and which it skipped at startup (GET /v1/health/providers "skipped"). A
// skipped provider becomes a failing result instead of silently vanishing
// from "all".
func gatewayTargets(base, token, target string) (names []string, skipped []canary.Result, explicit bool, err error) {
	status, body, err := gatewayGet(base, "/models", token)
	if err != nil {
		return nil, nil, false, err
	}
	if status != http.StatusOK {
		return nil, nil, false, fmt.Errorf("gateway %s/models answered HTTP %d: %s", base, status, clipBody(body))
	}
	var doc struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, nil, false, fmt.Errorf("gateway %s/models: %v", base, err)
	}
	for _, m := range doc.Data {
		if n, ok := strings.CutPrefix(m.ID, "chimera-"); ok {
			names = append(names, n)
		}
	}
	// Best effort: an older gateway has no "skipped" list.
	for _, r := range gatewaySkipped(base, token) {
		if target == "all" || r.Provider == target {
			skipped = append(skipped, r)
		}
	}

	if target == "all" {
		if len(names) == 0 && len(skipped) == 0 {
			return nil, nil, false, fmt.Errorf("gateway %s serves no chimera-* models", base)
		}
		return names, skipped, false, nil
	}
	for _, n := range names {
		if n == target {
			return []string{n}, nil, true, nil
		}
	}
	if len(skipped) > 0 {
		return nil, skipped, true, nil
	}
	return nil, nil, true, fmt.Errorf("gateway %s does not serve chimera-%s (it serves: %s)", base, target, strings.Join(names, ", "))
}

// gatewaySkipped reads the providers the gateway's pool skipped at startup.
func gatewaySkipped(base, token string) []canary.Result {
	status, body, err := gatewayGet(base, "/health/providers", token)
	if err != nil || status != http.StatusOK {
		return nil
	}
	var doc struct {
		Skipped []struct {
			Provider string `json:"provider"`
			Class    string `json:"class"`
			Detail   string `json:"detail"`
		} `json:"skipped"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return nil
	}
	var out []canary.Result
	for _, s := range doc.Skipped {
		class := canary.Class(s.Class)
		if !canary.IsClass(class) || class == canary.OK {
			class = canary.ProtocolDrift
		}
		out = append(out, canary.Result{
			Provider: s.Provider,
			Class:    class,
			Stage:    "init",
			Detail:   "gateway skipped it at startup (restart the gateway after fixing): " + s.Detail,
			Hint:     canary.Hint(class, s.Provider),
		})
	}
	return out
}

// withSkipped stamps the gateway-skipped results with this round's time and
// merges them into the probed results, sorted by provider.
func withSkipped(results, skipped []canary.Result) []canary.Result {
	if len(skipped) == 0 {
		return results
	}
	now := time.Now().UTC()
	out := append([]canary.Result(nil), results...)
	for _, r := range skipped {
		r.At = now
		out = append(out, r)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Provider < out[j].Provider })
	return out
}

func clipBody(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 512 {
		s = s[:512] + "…"
	}
	return s
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// runCanary handles `chimera canary ...` and exits.
func runCanary(args []string) {
	opts, err := parseCanaryArgs(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Print(canaryUsage)
			os.Exit(0)
		}
		fmt.Fprintf(os.Stderr, "%v\n\n%s", err, canaryUsage)
		os.Exit(2)
	}
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		os.Exit(1)
	}

	var (
		names    []string
		skipped  []canary.Result
		explicit bool
	)
	if opts.Gateway != "" {
		if opts.Token == "" {
			opts.Token = firstNonEmpty(os.Getenv("CHIMERA_TOKEN"), cfg.APIToken)
		}
		names, skipped, explicit, err = gatewayTargets(opts.Gateway, opts.Token, opts.Target)
	} else {
		names, explicit, err = canaryTargets(opts.Target)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	// Provider loggers go to LOG_DIR only unless -v: stdout is the report.
	logging.Configure(cfg.LogDir, cfg.LogLevel, opts.Verbose)

	probe := canary.Options{Continuity: opts.Continuity, Timeout: opts.Timeout, Gateway: opts.Gateway, Token: opts.Token}

	if opts.Interval == 0 {
		results := withSkipped(canary.Run(cfg, names, probe), skipped)
		writeCanary(os.Stdout, results, opts)
		os.Exit(canaryExitCode(results, explicit))
	}
	runCanaryLoop(cfg, names, skipped, probe, opts)
}

// runCanaryLoop probes every interval until SIGINT/SIGTERM, publishing each
// round as Prometheus metrics (and the raw results at /canary).
func runCanaryLoop(cfg *config.Config, names []string, skipped []canary.Result, probe canary.Options, opts canaryOptions) {
	var (
		mu   sync.RWMutex
		last []canary.Result
	)
	if opts.MetricsAddr != "" {
		ln, err := net.Listen("tcp", opts.MetricsAddr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "cannot serve metrics on %s: %v (pass --metrics-addr \"\" to disable)\n", opts.MetricsAddr, err)
			os.Exit(1)
		}
		mux := http.NewServeMux()
		mux.Handle("/metrics", telemetry.Handler())
		mux.HandleFunc("/canary", func(w http.ResponseWriter, _ *http.Request) {
			mu.RLock()
			defer mu.RUnlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(canaryDocument(last))
		})
		srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		go func() { _ = srv.Serve(ln) }()
		fmt.Fprintf(os.Stderr, "canary: serving /metrics and /canary on http://%s\n", ln.Addr())
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	for {
		// A round can take up to --timeout; Ctrl-C must not wait for it.
		round := make(chan []canary.Result, 1)
		go func() { round <- withSkipped(canary.Run(cfg, names, probe), skipped) }()
		var results []canary.Result
		select {
		case <-ctx.Done():
			return
		case results = <-round:
		}
		recordCanaryMetrics(results)
		mu.Lock()
		last = results
		mu.Unlock()
		writeCanary(os.Stdout, results, opts)

		select {
		case <-ctx.Done():
			return
		case <-time.After(opts.Interval):
		}
	}
}

// recordCanaryMetrics publishes one round on telemetry.Default.
func recordCanaryMetrics(results []canary.Result) {
	classes := make([]string, len(canary.Classes))
	for i, c := range canary.Classes {
		classes[i] = string(c)
	}
	for _, r := range results {
		telemetry.RecordCanary(r.Provider, string(r.Class), classes, r.Latency())
	}
}

// canaryExitCode: 1 when any probed provider failed. In "all" mode a missing
// session is a provider the user never set up, not a failure — unless no
// provider had a session at all, which is.
func canaryExitCode(results []canary.Result, explicit bool) int {
	probed := 0
	for _, r := range results {
		if r.Class == canary.NoSession && !explicit && r.Stage == "session" {
			continue
		}
		probed++
		if !r.OK() {
			return 1
		}
	}
	if probed == 0 {
		return 1
	}
	return 0
}

// canaryDoc is the --json / /canary shape.
type canaryDoc struct {
	OK      bool            `json:"ok"`
	At      time.Time       `json:"at"`
	Results []canary.Result `json:"results"`
}

func canaryDocument(results []canary.Result) canaryDoc {
	doc := canaryDoc{OK: canaryExitCode(results, false) == 0, At: time.Now().UTC(), Results: results}
	if doc.Results == nil {
		doc.Results = []canary.Result{}
	}
	return doc
}

func writeCanary(w io.Writer, results []canary.Result, opts canaryOptions) {
	if opts.JSON {
		_ = json.NewEncoder(w).Encode(canaryDocument(results))
		return
	}
	fmt.Fprint(w, renderCanary(results, opts.Continuity))
}

// renderCanary formats the human table. Pure, so the shape is testable.
func renderCanary(results []canary.Result, continuity bool) string {
	var b strings.Builder
	mode := "single turn"
	if continuity {
		mode = "two turns + continuity check"
	}
	fmt.Fprintf(&b, "chimera canary — %d provider(s), %s\n\n", len(results), mode)
	ok, failing, nosess := 0, 0, 0
	for _, r := range results {
		mark := "✗"
		lat := (time.Duration(r.LatencyMS) * time.Millisecond).Round(100 * time.Millisecond).String()
		switch {
		case r.OK():
			mark = "✓"
			ok++
		case r.Class == canary.NoSession && r.Stage == "session":
			mark = "·"
			lat = "-"
			nosess++
		default:
			failing++
		}
		detail := r.Detail
		if !r.OK() && r.Stage != "" && r.Stage != "session" {
			detail = r.Stage + ": " + detail
		}
		fmt.Fprintf(&b, "  %s %-9s %-16s %7s  %s\n", mark, r.Provider, r.Class, lat, detail)
		if r.Hint != "" && !(r.Class == canary.NoSession && r.Stage == "session") {
			fmt.Fprintf(&b, "    %-9s → %s\n", "", r.Hint)
		}
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "%d ok, %d failing", ok, failing)
	if nosess > 0 {
		fmt.Fprintf(&b, ", %d without a session (chimera auth login <provider>)", nosess)
	}
	b.WriteString("\n")
	return b.String()
}
