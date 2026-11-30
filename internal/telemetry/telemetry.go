// Package telemetry exposes Prometheus metrics and per-provider health state.
//
// The package owns a dedicated registry (no global prometheus side effects)
// so tests and embedded use never clash with other registrants.
// Use the package-level Default instance via the Observe*/Record* helpers.
package telemetry

import (
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Buckets tuned for real-browser round trips (5–30s typical).
var (
	responseDurationBuckets = []float64{1, 2.5, 5, 10, 15, 20, 30, 45, 60, 120, 300}
	lockWaitBuckets         = []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}
	httpDurationBuckets     = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}
)

// ProviderCheck is the last login-probe result for one provider.
type ProviderCheck struct {
	LoggedIn bool
	At       time.Time
	Err      string
}

// ProviderHealth is the JSON snapshot served by /v1/health/providers.
type ProviderHealth struct {
	Provider    string `json:"provider"`
	Model       string `json:"model"`
	Up          bool   `json:"up"`
	LoggedIn    bool   `json:"logged_in"`
	LastSuccess *int64 `json:"last_success_unix,omitempty"`
	LastCheck   *int64 `json:"last_check_unix,omitempty"`
	LastError   string `json:"last_error,omitempty"`
}

// Metrics holds the registry, vectors, and provider state.
type Metrics struct {
	reg *prometheus.Registry

	ChatRequests      *prometheus.CounterVec
	ResponseDuration  *prometheus.HistogramVec
	ProviderErrors    *prometheus.CounterVec
	LockWait          *prometheus.HistogramVec
	SelectorFallback  *prometheus.CounterVec
	EchoRetry         *prometheus.CounterVec
	ToolNameReject    *prometheus.CounterVec
	TransportFallback *prometheus.CounterVec
	PowSolve          *prometheus.HistogramVec
	HTTPRequests      *prometheus.CounterVec
	HTTPDuration      *prometheus.HistogramVec
	ProviderUp        *prometheus.GaugeVec
	ProviderLastOK    *prometheus.GaugeVec

	// Canary (chimera canary --interval): one real turn per provider.
	CanaryStatus      *prometheus.GaugeVec
	CanaryLastSuccess *prometheus.GaugeVec
	CanaryLatency     *prometheus.GaugeVec
	CanaryRuns        *prometheus.CounterVec

	mu          sync.Mutex
	lastSuccess map[string]time.Time
	lastCheck   map[string]ProviderCheck
	skipped     map[string]SkippedProvider
}

// New builds a fully-registered Metrics instance on its own registry.
func New() *Metrics {
	m := &Metrics{
		reg:         prometheus.NewRegistry(),
		lastSuccess: make(map[string]time.Time),
		lastCheck:   make(map[string]ProviderCheck),
		skipped:     make(map[string]SkippedProvider),
	}
	m.ChatRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "chimera_chat_requests_total",
		Help: "Chat completion outcomes by provider, model and HTTP code.",
	}, []string{"provider", "model", "code"})
	m.ResponseDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "chimera_response_duration_seconds",
		Help:    "Provider SendMessage round-trip time.",
		Buckets: responseDurationBuckets,
	}, []string{"provider", "streaming"})
	m.ProviderErrors = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "chimera_provider_errors_total",
		Help: "Provider failures by reason (send_error, lock_timeout, ...).",
	}, []string{"provider", "reason"})
	m.LockWait = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "chimera_lock_wait_seconds",
		Help:    "Time spent waiting to acquire a provider lock.",
		Buckets: lockWaitBuckets,
	}, []string{"provider"})
	m.SelectorFallback = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "chimera_selector_fallback_total",
		Help: "Times the first-choice selector missed and a fallback hit. Spikes mean a vendor UI changed.",
	}, []string{"provider"})
	m.EchoRetry = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "chimera_echo_retry_total",
		Help: "Echo-detection re-extractions (response contained the prompt).",
	}, []string{"provider"})
	m.ToolNameReject = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "chimera_tool_name_reject_total",
		Help: "Tool calls dropped because the name was not requested.",
	}, []string{"provider"})
	m.TransportFallback = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "chimera_transport_fallback_total",
		Help: "Times a provider transport fell back to a secondary transport (spec 011).",
	}, []string{"provider", "from", "to", "reason"})
	m.PowSolve = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "chimera_pow_solve_seconds",
		Help:    "Time to solve a provider anti-bot proof of work (spec 012).",
		Buckets: []float64{0.001, 0.005, 0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5},
	}, []string{"provider"})
	m.HTTPRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "chimera_http_requests_total",
		Help: "HTTP responses by method, path and code.",
	}, []string{"method", "path", "code"})
	m.HTTPDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "chimera_http_duration_seconds",
		Help:    "HTTP handler latency.",
		Buckets: httpDurationBuckets,
	}, []string{"method", "path"})
	m.ProviderUp = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "chimera_provider_up",
		Help: "1 when the last login probe for the provider succeeded, else 0.",
	}, []string{"provider"})
	m.ProviderLastOK = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "chimera_provider_last_success_timestamp",
		Help: "Unix time of the last successful provider response.",
	}, []string{"provider"})
	m.CanaryStatus = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "chimera_canary_status",
		Help: "1 for the class of the provider's latest canary turn, 0 for every other class (ok, session_expired, protocol_drift, waf_challenge, rate_limited, unreachable, no_session).",
	}, []string{"provider", "class"})
	m.CanaryLastSuccess = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "chimera_canary_last_success_timestamp",
		Help: "Unix time of the provider's last canary turn classified ok.",
	}, []string{"provider"})
	m.CanaryLatency = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "chimera_canary_latency_seconds",
		Help: "Wall time of the provider's latest canary probe (init + turns).",
	}, []string{"provider"})
	m.CanaryRuns = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "chimera_canary_runs_total",
		Help: "Canary probes by provider and resulting class.",
	}, []string{"provider", "class"})
	m.reg.MustRegister(
		m.ChatRequests, m.ResponseDuration, m.ProviderErrors, m.LockWait,
		m.SelectorFallback, m.EchoRetry, m.ToolNameReject, m.TransportFallback,
		m.PowSolve, m.HTTPRequests, m.HTTPDuration,
		m.ProviderUp, m.ProviderLastOK,
		m.CanaryStatus, m.CanaryLastSuccess, m.CanaryLatency, m.CanaryRuns,
	)
	return m
}

// Handler serves the Prometheus exposition format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{})
}

// RecordLoginCheck stores a login-probe result and flips the up gauge.
func (m *Metrics) RecordLoginCheck(provider string, loggedIn bool, errStr string) {
	m.mu.Lock()
	m.lastCheck[provider] = ProviderCheck{LoggedIn: loggedIn, At: time.Now(), Err: errStr}
	m.mu.Unlock()
	if loggedIn {
		m.ProviderUp.WithLabelValues(provider).Set(1)
	} else {
		m.ProviderUp.WithLabelValues(provider).Set(0)
	}
}

// SkippedProvider is a provider the gateway is NOT serving because its startup
// login probe failed. Without this list a dropped provider simply vanishes
// from /v1/models — and from any monitor that enumerates it.
type SkippedProvider struct {
	Provider string `json:"provider"`
	Class    string `json:"class"`
	Detail   string `json:"detail"`
}

// RecordSkipped notes a provider the pool skipped at startup.
func (m *Metrics) RecordSkipped(provider, class, detail string) {
	m.mu.Lock()
	m.skipped[provider] = SkippedProvider{Provider: provider, Class: class, Detail: detail}
	m.mu.Unlock()
}

// Skipped lists skipped providers, sorted by name.
func (m *Metrics) Skipped() []SkippedProvider {
	m.mu.Lock()
	out := make([]SkippedProvider, 0, len(m.skipped))
	for _, s := range m.skipped {
		out = append(out, s)
	}
	m.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Provider < out[j].Provider })
	return out
}

// RecordSuccess stores last-success state for health snapshots.
func (m *Metrics) RecordSuccess(provider string) {
	now := time.Now()
	m.mu.Lock()
	m.lastSuccess[provider] = now
	m.mu.Unlock()
	m.ProviderLastOK.WithLabelValues(provider).Set(float64(now.Unix()))
}

// RecordCanary publishes one canary result. class is the latest class and
// classes the full closed vocabulary: every class gauge is written (1 for the
// current one, 0 for the rest) so `chimera_canary_status{class="ok"} == 0`
// alerts work without absent() gymnastics and a recovered provider never
// keeps a stale 1 on its old failure class.
func (m *Metrics) RecordCanary(provider, class string, classes []string, latency time.Duration) {
	for _, c := range classes {
		v := 0.0
		if c == class {
			v = 1
		}
		m.CanaryStatus.WithLabelValues(provider, c).Set(v)
	}
	m.CanaryRuns.WithLabelValues(provider, class).Inc()
	if latency >= 0 {
		m.CanaryLatency.WithLabelValues(provider).Set(latency.Seconds())
	}
	if class == "ok" {
		m.CanaryLastSuccess.WithLabelValues(provider).Set(float64(time.Now().Unix()))
	}
}

// Snapshot builds health entries for the given providers (name -> model).
func (m *Metrics) Snapshot(providers map[string]string) []ProviderHealth {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]ProviderHealth, 0, len(providers))
	for name, model := range providers {
		h := ProviderHealth{Provider: name, Model: model}
		if ts, ok := m.lastSuccess[name]; ok {
			u := ts.Unix()
			h.LastSuccess = &u
		}
		if c, ok := m.lastCheck[name]; ok {
			u := c.At.Unix()
			h.LastCheck = &u
			h.LoggedIn = c.LoggedIn
			h.LastError = c.Err
			h.Up = c.LoggedIn
		}
		out = append(out, h)
	}
	return out
}

// Default is the process-wide instance used by the gateway.
var Default = New()

// Handler exposes Default in Prometheus format.
func Handler() http.Handler { return Default.Handler() }

// knownMetricModels bounds the model label to configured model IDs (and the
// raw provider names). Any other client-supplied string maps to "unknown" so
// request input can never drive Prometheus cardinality.
var knownMetricModels = map[string]struct{}{
	"chimera-chatgpt": {}, "chimera-claude": {}, "chimera-qwen": {},
	"chimera-deepseek": {}, "chimera-kimi": {}, "chimera-gemini": {},
	"chimera-grok": {}, "chimera-glm": {},
	"chatgpt": {}, "claude": {}, "qwen": {}, "deepseek": {},
	"kimi": {}, "gemini": {}, "grok": {}, "glm": {},
}

func metricModel(model string) string {
	if _, ok := knownMetricModels[model]; ok {
		return model
	}
	return "unknown"
}

// ObserveChatRequest records one chat completion outcome (code like "200", "400", "500").
func ObserveChatRequest(provider, model, code string) {
	Default.ChatRequests.WithLabelValues(provider, metricModel(model), code).Inc()
}

// ObserveResponseDuration records a SendMessage round trip.
func ObserveResponseDuration(provider string, streaming bool, d time.Duration) {
	s := "false"
	if streaming {
		s = "true"
	}
	Default.ResponseDuration.WithLabelValues(provider, s).Observe(d.Seconds())
}

// ObserveProviderError counts a provider failure (reason: send_error, lock_timeout, ...).
func ObserveProviderError(provider, reason string) {
	Default.ProviderErrors.WithLabelValues(provider, reason).Inc()
}

// ObserveLockWait records time spent acquiring a provider lock.
func ObserveLockWait(provider string, d time.Duration) {
	Default.LockWait.WithLabelValues(provider).Observe(d.Seconds())
}

// ObserveSelectorFallback counts a first-choice selector miss.
func ObserveSelectorFallback(provider string) {
	Default.SelectorFallback.WithLabelValues(provider).Inc()
}

// ObserveEchoRetry counts an echo-detection re-extraction.
func ObserveEchoRetry(provider string) {
	Default.EchoRetry.WithLabelValues(provider).Inc()
}

// ObserveToolNameReject counts a dropped hallucinated tool name (skipped when provider is "").
func ObserveToolNameReject(provider string) {
	if provider == "" {
		return
	}
	Default.ToolNameReject.WithLabelValues(provider).Inc()
}

// ObserveHTTP records one HTTP response.
func ObserveHTTP(method, path, code string, d time.Duration) {
	Default.HTTPRequests.WithLabelValues(method, path, code).Inc()
	Default.HTTPDuration.WithLabelValues(method, path).Observe(d.Seconds())
}

// ObserveTransportFallback counts a switch from one provider transport to
// another (e.g. webapi -> dom on a WAF challenge). Reasons are low-cardinality
// strings like "waf", "unauthorized", "rate_limited", "init_failed".
func ObserveTransportFallback(provider, from, to, reason string) {
	Default.TransportFallback.WithLabelValues(provider, from, to, reason).Inc()
}

// ObservePowSolve records how long a proof-of-work solve took. The solver is the
// one genuinely new compute path in the browserless transports, so it is worth a
// histogram of its own: a regression here would otherwise only show up as
// unexplained latency (spec 012 §6).
func ObservePowSolve(provider string, d time.Duration) {
	if d < 0 {
		return
	}
	Default.PowSolve.WithLabelValues(provider).Observe(d.Seconds())
}

// RecordLoginCheck stores a login-probe result on Default.
func RecordLoginCheck(provider string, loggedIn bool, errStr string) {
	Default.RecordLoginCheck(provider, loggedIn, errStr)
}

// RecordSkipped notes a skipped provider on Default.
func RecordSkipped(provider, class, detail string) { Default.RecordSkipped(provider, class, detail) }

// Skipped lists Default's skipped providers.
func Skipped() []SkippedProvider { return Default.Skipped() }

// RecordSuccess stores last-success state on Default.
func RecordSuccess(provider string) {
	Default.RecordSuccess(provider)
}

// RecordCanary publishes one canary result on Default.
func RecordCanary(provider, class string, classes []string, latency time.Duration) {
	Default.RecordCanary(provider, class, classes, latency)
}

// Snapshot builds health entries from Default for name -> model.
func Snapshot(providers map[string]string) []ProviderHealth {
	return Default.Snapshot(providers)
}
