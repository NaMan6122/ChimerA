// Package api provides the OpenAI-compatible HTTP server.
package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chimera/chimera/internal/auth"
	"github.com/chimera/chimera/internal/canary"
	"github.com/chimera/chimera/internal/config"
	"github.com/chimera/chimera/internal/logging"
	"github.com/chimera/chimera/internal/meter"
	"github.com/chimera/chimera/internal/models"
	"github.com/chimera/chimera/internal/providers"
	"github.com/chimera/chimera/internal/session"
	"github.com/chimera/chimera/internal/spin"
	"github.com/chimera/chimera/internal/telemetry"
	"github.com/chimera/chimera/internal/tools"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-rod/rod"
	"golang.org/x/time/rate"
)

// Pre-Configure defaults: logging.Configure (called once config.Load has
// resolved LOG_DIR/LOG_LEVEL/VERBOSE) re-points this logger at the config.
var log_ = logging.New("api", "./logs", "debug", true)

// Server holds the HTTP server and dependencies.
// Supports both single-provider and pooled (single Chromium, page-per-provider) modes.
type Server struct {
	cfg        *config.Config
	version    string
	router     *chi.Mux
	provider   providers.Provider            // single-provider mode (legacy)
	providers  map[string]providers.Provider // pooled mode: provider name -> Provider
	mus        map[string]*sync.Mutex        // pooled mode: per-provider mutex
	sessionMgr *session.Manager              // X-Session-Id continuity
	browser    *rod.Browser                  // for session pages
	limiter    *rate.Limiter
	keys       *auth.Keys   // credential -> tenant registry
	meter      *meter.Store // usage recording, nil when METER_DB=""

	// transcripts preserves every provider turn as a local session transcript
	// (readable later with `chimera sessions`), nil when SESSIONS_DIR="".
	transcripts *spin.Store

	mu sync.Mutex // serializes browser access for single mode

	// convSeen tracks what has already been sent upstream per conversation, so
	// stateless clients that re-send growing history do not make the gateway
	// repeat it into a conversation that already holds it.
	convMu   sync.Mutex
	convSeen map[string]*convTracker
	// tenantGen counts tenant-scoped refreshes per (tenant, provider); it is
	// part of every thread key those turns produce (see tenantScope). Guarded
	// by convMu.
	tenantGen map[string]uint64
}

// convTracker is the high-water mark for one upstream conversation.
type convTracker struct {
	thread string   // upstream thread id the provider keys its state on
	fps    []string // per-message fingerprints, to prove an extension not a rewrite
	count  int
}

// keysForConfig returns the parsed registry, building one from raw tokens
// for hand-constructed configs (tests) that skip config.Load.
func keysForConfig(cfg *config.Config) *auth.Keys {
	if cfg != nil && cfg.APIKeys != nil {
		return cfg.APIKeys
	}
	token, extra := "", ""
	if cfg != nil {
		token, extra = cfg.APIToken, cfg.APITokens
	}
	keys, err := auth.New(token, extra)
	if err != nil {
		// Single raw token never fails parsing; malformed extras fail open
		// here but config.Load refuses to start. Log loudly.
		log_.Errorf("Bad API tokens, starting with primary only: %v", err)
		keys, _ = auth.New(token, "")
	}
	return keys
}

// openMeter opens usage recording unless METER_DB is empty.
// Fail-open with a loud log: a bad path must not take the gateway down,
// but billing gaps are always worth shouting about.
func openMeter(cfg *config.Config) *meter.Store {
	if cfg == nil || strings.TrimSpace(cfg.MeterDB) == "" {
		return nil
	}
	st, err := meter.Open(cfg.MeterDB)
	if err != nil {
		log_.Errorf("Metering disabled, cannot open %q: %v", cfg.MeterDB, err)
		return nil
	}
	return st
}

// openTranscripts opens gateway session recording unless SESSIONS_DIR is
// empty. Fail-open like metering: a bad path must not take the gateway down,
// and the Store warns once per process instead.
func openTranscripts(cfg *config.Config) *spin.Store {
	if cfg == nil || strings.TrimSpace(cfg.SessionsDir) == "" {
		return nil
	}
	return spin.NewStore(cfg.SessionsDir, 0)
}

// NewServer creates a new API server for single provider.
func NewServer(cfg *config.Config, provider providers.Provider) *Server {
	s := &Server{
		cfg:         cfg,
		version:     "dev",
		provider:    provider,
		providers:   map[string]providers.Provider{provider.Name(): provider},
		mus:         map[string]*sync.Mutex{provider.Name(): &sync.Mutex{}},
		limiter:     newRateLimiter(cfg),
		keys:        keysForConfig(cfg),
		meter:       openMeter(cfg),
		transcripts: openTranscripts(cfg),
	}

	s.router = chi.NewRouter()
	s.setupMiddleware()
	s.setupRoutes()

	return s
}

// NewPooledServer creates a pooled server that routes by model to the correct provider.
// poolProviders is map from provider name to Provider, mus is per-provider mutex from browser.Pool.
func NewPooledServer(cfg *config.Config, poolProviders map[string]providers.Provider, poolMus map[string]*sync.Mutex, browser *rod.Browser) *Server {
	s := &Server{
		cfg:         cfg,
		version:     "dev",
		providers:   poolProviders,
		mus:         poolMus,
		browser:     browser,
		limiter:     newRateLimiter(cfg),
		keys:        keysForConfig(cfg),
		meter:       openMeter(cfg),
		transcripts: openTranscripts(cfg),
		sessionMgr:  session.New(browser, 10),
	}
	// Set default single provider for fallback (prefer chatgpt if present)
	if p, ok := poolProviders[config.ProviderChatGPT]; ok {
		s.provider = p
	} else {
		for _, p := range poolProviders {
			s.provider = p
			break
		}
	}

	s.router = chi.NewRouter()
	s.setupMiddleware()
	s.setupRoutes()

	return s
}

// SetVersion sets the build version reported by GET / (defaults to "dev").
func (s *Server) SetVersion(v string) {
	if v = strings.TrimSpace(v); v != "" {
		s.version = v
	}
}

// newRateLimiter builds the global token bucket. RateLimitSeconds<=0 disables limiting.
func newRateLimiter(cfg *config.Config) *rate.Limiter {
	if cfg == nil || cfg.RateLimitSeconds <= 0 {
		return nil
	}
	return rate.NewLimiter(rate.Limit(1.0/float64(cfg.RateLimitSeconds)), 1)
}

// providerForModel resolves a model ID to a provider and its mutex.
// Supports "chimera-chatgpt", "chimera-qwen", "chatgpt", etc. Falls back to default.
// Fallback order is deterministic: default provider, then chatgpt, then sorted names.
func (s *Server) providerForModel(model string) (providers.Provider, *sync.Mutex, string) {
	// Direct match on ModelID
	for _, p := range s.providers {
		if p.ModelID() == model {
			name := p.Name()
			return p, s.mus[name], name
		}
	}
	// Match by provider name contained in model
	lower := strings.ToLower(model)
	for name, p := range s.providers {
		if strings.Contains(lower, name) {
			return p, s.mus[name], name
		}
	}
	// Fallback to single/default
	if s.provider != nil {
		name := s.provider.Name()
		mu := s.mus[name]
		if mu == nil {
			mu = &s.mu
		}
		return s.provider, mu, name
	}
	// Last resort: deterministic first pooled (prefer chatgpt, else sorted)
	if p, ok := s.providers[config.ProviderChatGPT]; ok {
		return p, s.mus[config.ProviderChatGPT], config.ProviderChatGPT
	}
	names := s.providerNames()
	if len(names) > 0 {
		// providerNames is sorted; pick first for determinism
		name := names[0]
		return s.providers[name], s.mus[name], name
	}
	return nil, &s.mu, ""
}

// setupMiddleware configures HTTP middleware.
func (s *Server) setupMiddleware() {
	s.router.Use(middleware.RequestID)
	s.router.Use(middleware.RealIP)
	s.router.Use(middleware.Logger)
	s.router.Use(middleware.Recoverer)
	s.router.Use(middleware.Heartbeat("/health"))
	s.router.Use(s.metricsMiddleware)
	s.router.Use(s.corsMiddleware)
	s.router.Use(s.authMiddleware)
	s.router.Use(s.rateLimitMiddleware)
}

// isOpenPath reports paths that skip auth and rate limiting.
func isOpenPath(path string) bool {
	return path == "/health" || path == "/" || path == "/metrics"
}

// setupRoutes registers API routes.
func (s *Server) setupRoutes() {
	s.router.Route("/v1", func(r chi.Router) {
		r.Get("/models", s.handleListModels)
		r.Get("/health/providers", s.handleProvidersHealth)
		r.Get("/usage", s.handleUsage)
		r.Post("/chat/completions", s.handleChatCompletions)
		r.Post("/responses", s.handleResponses)
		r.Post("/refresh", s.handleRefresh)
		r.Get("/refresh", s.handleRefresh)
		r.Post("/new_chat", s.handleRefresh)
		r.Get("/new_chat", s.handleRefresh)
		r.Post("/sessions/fork", s.handleSessionFork)
	})

	// Prometheus exposition (unauthenticated like /health; front with a
	// reverse proxy or firewall in multi-tenant deploys).
	s.router.Get("/metrics", telemetry.Handler().ServeHTTP)

	// Root status
	s.router.Get("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		providerInfo := s.cfg.Provider
		if s.isPooled() {
			providerInfo = "pool:" + strings.Join(s.providerNames(), ",")
		}
		ver := s.version
		if ver == "" {
			ver = "dev"
		}
		json.NewEncoder(w).Encode(map[string]string{
			"name":     "Chimera Gateway",
			"version":  ver,
			"status":   "running",
			"provider": providerInfo,
		})
	})
}

func (s *Server) isPooled() bool { return len(s.providers) > 1 }

func (s *Server) providerNames() []string {
	names := make([]string, 0, len(s.providers))
	for k := range s.providers {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// corsMiddleware provides permissive CORS (mirrors Chimera's CORSMiddleware).
func (s *Server) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Accept, Authorization, Content-Type, X-Api-Key, X-Session-Id, X-Thread-Id, Anthropic-Api-Key")
		w.Header().Set("Access-Control-Max-Age", "86400")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// writeJSONError writes a consistent OpenAI-style JSON error.
func writeJSONError(w http.ResponseWriter, status int, code, message string) {
	writeJSONErrorCode(w, status, code, "", message)
}

// writeJSONErrorCode is writeJSONError plus the optional OpenAI-style "code"
// field (omitted when empty). Provider failures carry their canary class
// there, so clients can branch on session_expired without parsing prose.
func writeJSONErrorCode(w http.ResponseWriter, status int, typ, code, message string) {
	body := map[string]string{
		"type":    typ,
		"message": message,
	}
	if code != "" {
		body["code"] = code
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": body})
}

// tenantOf resolves the caller tenant ("default" for single-key or open gateways).
func (s *Server) tenantOf(r *http.Request) string {
	if s.keys != nil {
		if t, ok := s.keys.Authenticate(r); ok && t != "" {
			return t
		}
	}
	return auth.DefaultTenant
}

// quotaExceeded reports whether the tenant exhausted its monthly request quota.
// Fail-open on store errors (logged): metering must not 500 live traffic.
func (s *Server) quotaExceeded(tenant string) bool {
	limit := 0
	if s.cfg != nil {
		limit = s.cfg.QuotaMonthlyRequests
	}
	if limit <= 0 || s.meter == nil {
		return false
	}
	used, err := s.meter.MonthCount(tenant, time.Now())
	if err != nil {
		log_.Errorf("Quota check failed for tenant %q: %v", tenant, err)
		return false
	}
	return used >= limit
}

// recordUsage stores one provider attempt; no-op when metering is disabled.
func (s *Server) recordUsage(tenant, provider, model string, streaming bool, promptChars, completionChars int, latency time.Duration, code int) {
	if s.meter == nil {
		return
	}
	if err := s.meter.Record(meter.Record{
		TS: time.Now(), Tenant: tenant, Provider: provider, Model: model,
		Streaming: streaming, PromptChars: promptChars, CompletionChars: completionChars,
		LatencyMs: latency.Milliseconds(), Code: code,
	}); err != nil {
		log_.Errorf("Usage record failed for tenant %q: %v", tenant, err)
	}
}

// authMiddleware validates token if configured.
func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Skip auth for health checks, root, metrics, and CORS preflight
		if isOpenPath(r.URL.Path) || r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}

		if _, ok := s.keys.Authenticate(r); !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "unauthorized")
			return
		}

		next.ServeHTTP(w, r)
	})
}

// rateLimitMiddleware applies global rate limiting (nil limiter = disabled).
func (s *Server) rateLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isOpenPath(r.URL.Path) || r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}

		if s.limiter != nil && !s.limiter.Allow() {
			writeJSONError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "rate limit exceeded, try again later")
			return
		}

		next.ServeHTTP(w, r)
	})
}

// statusRecorder captures the response code for metrics.
//
// It must forward the optional interfaces of the wrapped writer (Flush, Unwrap):
// embedding http.ResponseWriter only promotes its three methods, so without
// Flush() the SSE handler's http.Flusher assertion fails and every
// stream:true request returns 500.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// Flush forwards to the underlying writer so SSE streaming survives middleware.
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap exposes the wrapped writer for http.ResponseController.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// metricsMiddleware records per-request HTTP metrics.
func (s *Server) metricsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		telemetry.ObserveHTTP(r.Method, boundedPath(r), strconv.Itoa(rec.status), time.Since(start))
	})
}

// boundedPath returns a bounded label for HTTP metrics: the matched chi route
// pattern when available, the static path for known open endpoints, else
// "other". Raw client paths must never reach Prometheus labels, or any random
// URL becomes a new time series (cardinality DoS).
func boundedPath(r *http.Request) string {
	if rc := chi.RouteContext(r.Context()); rc != nil {
		if p := rc.RoutePattern(); p != "" && !strings.Contains(p, "*") {
			return p
		}
	}
	switch r.URL.Path {
	case "/", "/health", "/metrics":
		return r.URL.Path
	default:
		return "other"
	}
}

// acquireProviderLock locks mu with timeout + client-disconnect awareness.
// Prevents a hung browser from hanging HTTP forever (returns false on timeout/cancel).
func acquireProviderLock(ctx context.Context, mu *sync.Mutex, timeout time.Duration) bool {
	if mu == nil {
		return true
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return false
		default:
		}
		if mu.TryLock() {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

// Router returns the HTTP handler/mux.
func (s *Server) Router() http.Handler {
	return s.router
}

// ── Handlers ──────────────────────────────────────────────────

// handleListModels returns available models.
func (s *Server) handleListModels(w http.ResponseWriter, r *http.Request) {
	var data []models.ModelObject
	if s.isPooled() {
		for _, name := range s.providerNames() {
			p := s.providers[name]
			data = append(data, models.ModelObject{
				ID:      p.ModelID(),
				Object:  "model",
				OwnedBy: p.Name(),
			})
		}
	} else {
		data = []models.ModelObject{
			{
				ID:      s.provider.ModelID(),
				Object:  "model",
				OwnedBy: s.provider.Name(),
			},
		}
	}
	resp := models.ModelList{
		Object: "list",
		Data:   data,
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// handleProvidersHealth probes each provider's login state in parallel and
// returns a snapshot for status pages and alerting. Slow probes time out
// individually (overall budget 15s) and keep their previous state.
func (s *Server) handleProvidersHealth(w http.ResponseWriter, r *http.Request) {
	names := s.providerNames()
	type probe struct {
		loggedIn bool
		errStr   string
		done     bool
	}
	results := make([]probe, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			p, ok := s.providers[name]
			if !ok || p == nil {
				results[i] = probe{errStr: "provider not registered", done: true}
				return
			}
			ok, err := p.IsLoggedIn()
			pr := probe{loggedIn: ok, done: true}
			if err != nil {
				pr.errStr = err.Error()
			}
			results[i] = pr
		}(i, name)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
	case <-r.Context().Done():
		return
	}
	modelsByName := make(map[string]string, len(names))
	for _, name := range names {
		if p, ok := s.providers[name]; ok && p != nil {
			modelsByName[name] = p.ModelID()
		} else {
			modelsByName[name] = ""
		}
	}
	for i, name := range names {
		if results[i].done {
			telemetry.RecordLoginCheck(name, results[i].loggedIn, results[i].errStr)
		} else {
			results[i].errStr = "probe timeout"
		}
	}

	// Providers implementing the optional QuotaReporter surface their cached
	// quota (refreshed at Init / after turns — never polled) next to login
	// state. Absence of the interface simply omits the field.
	data := telemetry.Snapshot(modelsByName)
	entries := make([]providerHealthEntry, len(data))
	for i, h := range data {
		entries[i] = providerHealthEntry{ProviderHealth: h}
		if p := s.providers[h.Provider]; p != nil {
			if qr, ok := p.(providers.QuotaReporter); ok {
				entries[i].Quota = telemetry.QuotaFromMap(qr.Quota())
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	doc := map[string]interface{}{
		"object": "provider_health",
		"data":   entries,
	}
	// Providers the pool skipped at startup are not in data (they are not
	// served); list them so monitors see a dropped provider fail instead of
	// silently disappearing.
	if skipped := telemetry.Skipped(); len(skipped) > 0 {
		doc["skipped"] = skipped
	}
	json.NewEncoder(w).Encode(doc)
}

// providerHealthEntry extends the telemetry snapshot with the optional
// quota object. Embedding keeps the JSON shape byte-identical for providers
// that do not report quota (nil pointer + omitempty).
type providerHealthEntry struct {
	telemetry.ProviderHealth
	Quota *telemetry.Quota `json:"quota,omitempty"`
}

// handleUsage returns the caller's usage summary over the inclusive window
// [from, to]. Query params from/to are RFC3339 (default: current UTC month).
// Callers only ever see their own tenant.
func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	if s.meter == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "metering_disabled", "usage metering is disabled (METER_DB empty)")
		return
	}
	tenant := s.tenantOf(r)
	now := time.Now().UTC()
	from := now
	{
		y, m, _ := now.Date()
		from = time.Date(y, m, 1, 0, 0, 0, 0, time.UTC)
	}
	to := now
	if v := strings.TrimSpace(r.URL.Query().Get("from")); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_request", "bad from timestamp, want RFC3339")
			return
		}
		from = t
	}
	if v := strings.TrimSpace(r.URL.Query().Get("to")); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_request", "bad to timestamp, want RFC3339")
			return
		}
		to = t
	}
	if !to.After(from) {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "to must be after from")
		return
	}
	u, err := s.meter.Summarize(tenant, from, to)
	if err != nil {
		log_.Errorf("Usage summarize failed for tenant %q: %v", tenant, err)
		writeJSONError(w, http.StatusInternalServerError, "provider_error", "usage lookup failed")
		return
	}
	limit := 0
	if s.cfg != nil {
		limit = s.cfg.QuotaMonthlyRequests
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"object":           "usage",
		"tenant":           tenant,
		"from":             from.Format(time.RFC3339),
		"to":               to.Format(time.RFC3339),
		"requests":         u.Requests,
		"prompt_chars":     u.PromptChars,
		"completion_chars": u.CompletionChars,
		"errors":           u.Errors,
		"by_provider":      u.ByProvider,
		"quota_monthly":    limit,
	})
}

// doProviderTurn runs one serialized provider attempt: lock with timeout,
// SendMessage, telemetry, usage recording, and session-URL persistence.
// Shared by chat and responses handlers so outcomes can never drift.
// Returns the assistant text on success (code 200); otherwise the HTTP
// code + error type/message for writeJSONErrorCode, plus — for provider
// failures — the canary class as the OpenAI-style error "code"
// (session_expired, protocol_drift, ...), so a dead session tells the client
// to re-export instead of reading as a generic provider_error.
func (s *Server) doProviderTurn(r *http.Request, alog *logging.Logger, provider providers.Provider, mu *sync.Mutex, providerName, model, tenant, prompt, threadID, sessionID string) (text string, status int, errType, errMsg, errCode string) {
	if mu == nil {
		mu = &s.mu
	}
	lockStart := time.Now()
	if !acquireProviderLock(r.Context(), mu, s.cfg.ResponseTimeout+30*time.Second) {
		telemetry.ObserveLockWait(providerName, time.Since(lockStart))
		telemetry.ObserveProviderError(providerName, "lock_timeout")
		if r.Context().Err() != nil {
			telemetry.ObserveChatRequest(providerName, model, "499")
			return "", 499, "client_closed", "client disconnected while waiting for provider lock", ""
		}
		telemetry.ObserveChatRequest(providerName, model, "504")
		s.recordUsage(tenant, providerName, model, false, len(prompt), 0, time.Since(lockStart), 504)
		return "", http.StatusGatewayTimeout, "provider_busy", "provider busy, try again later", ""
	}
	telemetry.ObserveLockWait(providerName, time.Since(lockStart))
	sendStart := time.Now()
	resp, err := provider.SendMessage(prompt, threadID)
	mu.Unlock()
	telemetry.ObserveResponseDuration(providerName, false, time.Since(sendStart))
	if err != nil {
		class := canary.Classify(err)
		alog.Errorf("Provider %s error (%s): %v", providerName, class, err)
		telemetry.ObserveProviderError(providerName, string(class))
		telemetry.ObserveChatRequest(providerName, model, "500")
		s.recordUsage(tenant, providerName, model, false, len(prompt), 0, time.Since(sendStart), 500)
		return "", http.StatusInternalServerError, "provider_error", canary.Describe(providerName, err), string(class)
	}
	telemetry.RecordSuccess(providerName)
	telemetry.ObserveChatRequest(providerName, model, "200")
	s.recordUsage(tenant, providerName, model, false, len(prompt), len(resp.Message), time.Since(sendStart), 200)
	if sessionID != "" {
		s.saveSessionURL(threadID, provider) // threadID is the tenant-scoped key
	}
	return resp.Message, http.StatusOK, "", "", ""
}

// handleChatCompletions handles OpenAI-compatible chat completions.
func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	alog := log_.WithRequestID(middleware.GetReqID(r.Context()))
	// Guard against huge bodies (DoS): 2MB is plenty for prompt JSON.
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	var req models.ChatCompletionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		telemetry.ObserveChatRequest("none", "", "400")
		writeJSONError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("invalid request: %v", err))
		return
	}

	// Validate
	if len(req.Messages) == 0 {
		telemetry.ObserveChatRequest("none", req.Model, "400")
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "messages array is required")
		return
	}

	alog.Infof("Chat completion request (model=%s, messages=%d, stream=%v)",
		req.Model, len(req.Messages), req.Stream)

	// Extract the last user message. A follow-up turn may legitimately carry only
	// tool results: when the client identifies its session, the upstream
	// conversation already holds the user turn and the request contains nothing
	// but what is new. Demanding a user message there forces a harness to resend
	// history the provider already has.
	sessionID := extractSessionID(r, req.User)
	lastUserMsg := extractLastUserMessage(req.Messages)
	if lastUserMsg == "" && !(sessionID != "" && hasToolMessage(req.Messages)) {
		telemetry.ObserveChatRequest("none", req.Model, "400")
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "no user message found")
		return
	}

	// Resolve provider by model (pooled routing)
	provider, mu, providerName := s.providerForModel(req.Model)
	if provider == nil {
		telemetry.ObserveChatRequest("none", req.Model, "400")
		writeJSONError(w, http.StatusBadRequest, "model_not_found", "no provider available for model "+req.Model)
		return
	}
	if mu == nil {
		mu = &s.mu
	}

	// Build conversation context with correct provider name for tool prompts
	threadID := extractThreadID(req.Messages)
	promptProvider := providerName
	if promptProvider == "" {
		promptProvider = s.cfg.Provider
	}
	prompt := buildPrompt(req.Messages, req.Tools, promptProvider)
	tenant := s.tenantOf(r)

	// Session continuity: X-Session-Id / X-Thread-Id header or req.User
	if sessionID != "" {
		alog.Infof("Persistent session %s for provider %s (pruning history to avoid duplication)", sessionID, providerName)
		// Prune to latest turn if not first turn (browser already has history)
		if len(req.Messages) > 2 {
			if pruned := buildPrunedPrompt(req.Messages, req.Tools, providerName); pruned != "" {
				prompt = pruned
				alog.Infof("Pruned prompt for session %s: %d -> %d chars", sessionID, len(buildPrompt(req.Messages, req.Tools, promptProvider)), len(prompt))
			}
		}
		// Save session URL after successful response (handled below)
		// The provider keys the upstream conversation on a tenant-scoped id, so
		// one tenant can never continue another's conversation by its name.
		threadID = s.sessionThread(tenant, providerName, sessionID)
	}

	// A stateless client re-sends the whole history every turn. When the upstream
	// conversation already holds that prefix, repeating it is pure duplication —
	// the reason a 48k tool prompt grew by ~4k per turn. Only browserless
	// transports keep server-side history, and a webapi->dom fallback must still
	// receive the full prompt, so both are required.
	if sessionID == "" && !promptLimitApplies(provider) {
		if _, isFallback := provider.(*providers.Fallback); !isFallback {
			key, cont := s.isContinuation(tenant, providerName, req.Messages)
			threadID = key
			if cont {
				if delta := buildDeltaPrompt(req.Messages); delta != "" && len(delta) < len(prompt) {
					alog.Infof("Upstream conversation %s: %d-char delta instead of %d-char history", key, len(delta), len(prompt))
					prompt = delta
				}
			}
		}
	}

	// Pre-flight: message too long → fast 400 instead of 2m hang (upstream #17).
	// The limit exists because a DOM send button disables itself at length, so a
	// browserless transport — which has no button and posts the text to an API —
	// is exempt. Harness prompts with tool schemas routinely exceed it.
	maxChars := s.cfg.MaxPromptChars
	if maxChars <= 0 {
		maxChars = 12000
	}
	if len(prompt) > maxChars && promptLimitApplies(provider) {
		alog.Warnf("Pre-flight reject: prompt %d chars exceeds %d", len(prompt), maxChars)
		telemetry.ObserveChatRequest(providerName, req.Model, "400")
		writeJSONError(w, http.StatusBadRequest, "message_too_long", fmt.Sprintf("Prompt exceeds %d chars, send button will be disabled. Split or shorten.", maxChars))
		return
	}

	// Monthly quota gate (after cheap validation, before browser work).
	if s.quotaExceeded(tenant) {
		alog.Warnf("Quota exceeded for tenant %q", tenant)
		telemetry.ObserveChatRequest(providerName, req.Model, "429")
		writeJSONError(w, http.StatusTooManyRequests, "quota_exceeded", "monthly request quota exceeded, upgrade or wait for reset")
		return
	}

	// Handle streaming (unified pooled-aware path)
	if req.Stream {
		s.handleStreamingCompletionWithProvider(w, r, prompt, threadID, req, provider, mu, sessionID)
		return
	}

	// Non-streaming — per-provider serialized with timeout (no infinite hang).
	turnStart := time.Now()
	text, code, errType, errMsg, errCode := s.doProviderTurn(r, alog, provider, mu, providerName, req.Model, tenant, prompt, threadID, sessionID)
	// Preserve the turn locally: what was asked, what came back (or failed).
	s.recordTurn(transcriptID(sessionID, tenant, req.Messages), providerName, provider.ModelID(),
		lastUserMsg, prompt, text, turnFailure(code, errMsg), time.Since(turnStart))
	if code != http.StatusOK {
		writeJSONErrorCode(w, code, errType, errCode, errMsg)
		return
	}

	// Parse tool calls from response (validated against requested names).
	var toolCalls []models.ToolCall
	if len(req.Tools) > 0 {
		toolCalls = parseToolCallsIfPresent(text, req.Tools, providerName)
	}

	completion := models.ChatCompletionResponse{
		ID:      models.NewResponseID(),
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   provider.ModelID(),
		Choices: []models.Choice{
			{
				Index: 0,
				Message: models.ResponseMsg{
					Role:      "assistant",
					Content:   text,
					ToolCalls: toolCalls,
				},
				FinishReason: determineFinishReason(toolCalls),
			},
		},
		Usage: models.Usage{
			PromptTokens:     estimateTokens(prompt),
			CompletionTokens: estimateTokens(text),
			TotalTokens:      estimateTokens(prompt) + estimateTokens(text),
		},
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(completion)
}

// handleResponses handles OpenAI-compatible /v1/responses requests.
// Translates to the chat pipeline (same provider resolution, guards, quota,
// locks, telemetry, metering) and shapes the turn as a ResponseObject.
// Streaming is rejected: SSE event mapping is a follow-up, not silent emulation.
func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
	alog := log_.WithRequestID(middleware.GetReqID(r.Context()))
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	var req models.ResponsesRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		telemetry.ObserveChatRequest("none", "", "400")
		writeJSONError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("invalid request: %v", err))
		return
	}

	if req.Stream {
		telemetry.ObserveChatRequest("none", req.Model, "400")
		writeJSONError(w, http.StatusBadRequest, "streaming_unsupported", "streaming responses are not supported yet, retry with stream:false")
		return
	}

	msgs, err := req.ToChatMessages()
	if err != nil {
		telemetry.ObserveChatRequest("none", req.Model, "400")
		writeJSONError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if len(msgs) == 0 {
		telemetry.ObserveChatRequest("none", req.Model, "400")
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "input is required")
		return
	}

	alog.Infof("Responses request (model=%s, messages=%d)", req.Model, len(msgs))

	provider, mu, providerName := s.providerForModel(req.Model)
	if provider == nil {
		telemetry.ObserveChatRequest("none", req.Model, "400")
		writeJSONError(w, http.StatusBadRequest, "model_not_found", "no provider available for model "+req.Model)
		return
	}

	chatTools := req.ToChatTools()
	threadID := extractThreadID(msgs)
	promptProvider := providerName
	if promptProvider == "" {
		promptProvider = s.cfg.Provider
	}
	prompt := buildPrompt(msgs, chatTools, promptProvider)

	tenant := s.tenantOf(r)
	sessionID := extractSessionID(r, req.User)
	if sessionID != "" {
		if len(msgs) > 2 {
			if pruned := buildPrunedPrompt(msgs, chatTools, providerName); pruned != "" {
				prompt = pruned
			}
		}
		threadID = s.sessionThread(tenant, providerName, sessionID)
	}

	maxChars := s.cfg.MaxPromptChars
	if maxChars <= 0 {
		maxChars = 12000
	}
	if len(prompt) > maxChars && promptLimitApplies(provider) {
		alog.Warnf("Pre-flight reject: prompt %d chars exceeds %d", len(prompt), maxChars)
		telemetry.ObserveChatRequest(providerName, req.Model, "400")
		writeJSONError(w, http.StatusBadRequest, "message_too_long", fmt.Sprintf("Prompt exceeds %d chars, send button will be disabled. Split or shorten.", maxChars))
		return
	}

	if s.quotaExceeded(tenant) {
		alog.Warnf("Quota exceeded for tenant %q", tenant)
		telemetry.ObserveChatRequest(providerName, req.Model, "429")
		writeJSONError(w, http.StatusTooManyRequests, "quota_exceeded", "monthly request quota exceeded, upgrade or wait for reset")
		return
	}

	turnStart := time.Now()
	text, code, errType, errMsg, errCode := s.doProviderTurn(r, alog, provider, mu, providerName, req.Model, tenant, prompt, threadID, sessionID)
	s.recordTurn(transcriptID(sessionID, tenant, msgs), providerName, provider.ModelID(),
		extractLastUserMessage(msgs), prompt, text, turnFailure(code, errMsg), time.Since(turnStart))
	if code != http.StatusOK {
		writeJSONErrorCode(w, code, errType, errCode, errMsg)
		return
	}

	var toolCalls []models.ToolCall
	if len(chatTools) > 0 {
		toolCalls = parseToolCallsIfPresent(text, chatTools, providerName)
	}

	output := make([]models.ResponseOutputItem, 0, len(toolCalls)+1)
	for _, tc := range toolCalls {
		output = append(output, models.ResponseOutputItem{
			Type:      "function_call",
			CallID:    tc.ID,
			Name:      tc.Function.Name,
			Arguments: tc.Function.Arguments,
		})
	}
	if len(toolCalls) == 0 {
		output = append(output, models.ResponseOutputItem{
			Type:    "message",
			Role:    "assistant",
			Content: []models.ResponseOutputContent{{Type: "output_text", Text: text}},
		})
	}

	promptTokens := estimateTokens(prompt)
	completionTokens := estimateTokens(text)
	respObj := models.ResponseObject{
		ID:      models.NewResponseObjectID(),
		Object:  "response",
		Created: time.Now().Unix(),
		Model:   provider.ModelID(),
		Status:  "completed",
		Output:  output,
		Usage: models.ResponsesUsage{
			InputTokens:  promptTokens,
			OutputTokens: completionTokens,
			TotalTokens:  promptTokens + completionTokens,
		},
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(respObj)
}

// turnFailure renders a failed turn's note text; "" when the turn succeeded.
func turnFailure(code int, errMsg string) string {
	if code == http.StatusOK {
		return ""
	}
	return fmt.Sprintf("turn failed (HTTP %d): %s", code, errMsg)
}

// transcriptID picks the transcript id for a gateway conversation: the
// client's session id when it sent one, else a stable digest of the tenant
// and the conversation opening (system + first user message). A stateless
// client that re-sends growing history therefore appends to one transcript
// instead of producing one file per turn, and the digest is deterministic,
// so a conversation continued after a gateway restart lands in the same file.
// UI side-requests (title/tag generation) have a different opening and so get
// their own small, deletable transcripts. Other tenants' session ids are
// prefixed with the tenant, so two tenants reusing one id never interleave
// their turns in one local transcript; the operator's own ids stay as sent.
func transcriptID(sessionID, tenant string, msgs []models.ChatMessage) string {
	if sessionID != "" {
		if tenant != "" && tenant != auth.DefaultTenant {
			return tenant + "--" + sessionID
		}
		return sessionID
	}
	h := sha256.New()
	fmt.Fprintf(h, "tenant:%s\n", tenant)
	for _, m := range msgs {
		if m.Role == "system" {
			fmt.Fprintf(h, "system:%s\n", m.UnmarshalContent())
		}
	}
	for _, m := range msgs {
		if m.Role == "user" {
			fmt.Fprintf(h, "user:%s\n", m.UnmarshalContent())
			break
		}
	}
	return "gw-" + hex.EncodeToString(h.Sum(nil))[:16]
}

// recordTurn appends one provider turn to the session transcript store.
// No-op when recording is disabled (SESSIONS_DIR=""). Only turns that reached
// the provider are preserved: pre-flight rejections (too long, quota, rate
// limit) never became a conversation and are left out deliberately.
func (s *Server) recordTurn(sessionID, providerName, model, userMsg, prompt, answer, errText string, latency time.Duration) {
	s.transcripts.Record(spin.Turn{
		Session:     sessionID,
		Model:       model,
		Tags:        []string{"gateway", providerName},
		User:        userMsg,
		Answer:      answer,
		Err:         errText,
		PromptChars: len(prompt),
		Latency:     latency,
	})
}

// saveSessionURL persists the conversation URL for X-Session-Id continuity,
// keyed by the tenant-scoped thread key (sessionThread), never the raw id.
// No-op when the key is empty or sessionMgr nil (single mode).
func (s *Server) saveSessionURL(sessionID string, provider providers.Provider) {
	if sessionID == "" || s.sessionMgr == nil || provider == nil {
		return
	}
	type urlGetter interface{ CurrentURL() string }
	// Providers embed *providers.Base which exposes CurrentURL; use assertion to avoid interface churn.
	if g, ok := provider.(urlGetter); ok {
		if u := g.CurrentURL(); u != "" {
			s.sessionMgr.SaveURL(sessionID, u)
		}
	}
}

// handleStreamingCompletion is the legacy single-provider entrypoint (kept for tests/back-compat).
// Delegates to the unified pooled-aware implementation.
func (s *Server) handleStreamingCompletion(w http.ResponseWriter, r *http.Request, prompt, threadID string, req models.ChatCompletionRequest) {
	provider, mu, _ := s.providerForModel(req.Model)
	if provider == nil {
		provider = s.provider
		mu = &s.mu
	}
	sessionID := extractSessionID(r, req.User)
	if sessionID != "" {
		threadID = s.sessionThread(s.tenantOf(r), provider.Name(), sessionID)
	}
	s.handleStreamingCompletionWithProvider(w, r, prompt, threadID, req, provider, mu, sessionID)
}

// handleStreamingCompletionWithProvider is the pooled-aware streaming path (per-provider mutex and model).
func (s *Server) handleStreamingCompletionWithProvider(w http.ResponseWriter, r *http.Request, prompt, threadID string, req models.ChatCompletionRequest, provider providers.Provider, mu *sync.Mutex, sessionID string) {
	alog := log_.WithRequestID(middleware.GetReqID(r.Context()))
	providerName := provider.Name()
	tenant := s.tenantOf(r)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	flusher, ok := w.(http.Flusher)
	if !ok {
		telemetry.ObserveChatRequest(providerName, req.Model, "500")
		writeJSONError(w, http.StatusInternalServerError, "streaming_unsupported", "streaming not supported")
		return
	}

	respID := models.NewResponseID()
	created := time.Now().Unix()

	initialChunk := models.ChatCompletionChunk{
		ID:      respID,
		Object:  "chat.completion.chunk",
		Created: created,
		Model:   provider.ModelID(),
		Choices: []models.ChunkChoice{{Index: 0, Delta: models.DeltaMsg{Role: "assistant"}}},
	}
	sendSSE(w, initialChunk)
	flusher.Flush()

	if mu == nil {
		mu = &s.mu
	}
	lockStart := time.Now()
	if !acquireProviderLock(r.Context(), mu, s.cfg.ResponseTimeout+30*time.Second) {
		alog.Errorf("Provider %s streaming lock timeout", providerName)
		telemetry.ObserveLockWait(providerName, time.Since(lockStart))
		telemetry.ObserveProviderError(providerName, "lock_timeout")
		telemetry.ObserveChatRequest(providerName, req.Model, "504")
		s.recordUsage(tenant, providerName, req.Model, true, len(prompt), 0, time.Since(lockStart), 504)
		errorChunk := models.ChatCompletionChunk{
			ID:      respID,
			Object:  "chat.completion.chunk",
			Created: created,
			Model:   provider.ModelID(),
			Choices: []models.ChunkChoice{{Index: 0, Delta: models.DeltaMsg{Content: "Error: provider busy, try again later"}, FinishReason: "stop"}},
		}
		sendSSE(w, errorChunk)
		flusher.Flush()
		return
	}
	telemetry.ObserveLockWait(providerName, time.Since(lockStart))
	sendStart := time.Now()
	providerResp, err := provider.SendMessage(prompt, threadID)
	mu.Unlock()
	telemetry.ObserveResponseDuration(providerName, true, time.Since(sendStart))
	if err != nil {
		class := canary.Classify(err)
		alog.Errorf("Provider %s streaming error (%s): %v", providerName, class, err)
		telemetry.ObserveProviderError(providerName, string(class))
		telemetry.ObserveChatRequest(providerName, req.Model, "500")
		s.recordUsage(tenant, providerName, req.Model, true, len(prompt), 0, time.Since(sendStart), 500)
		s.recordTurn(transcriptID(sessionID, tenant, req.Messages), providerName, provider.ModelID(),
			extractLastUserMessage(req.Messages), prompt, "", fmt.Sprintf("turn failed: %v", err), time.Since(sendStart))
		errorChunk := models.ChatCompletionChunk{
			ID:      respID,
			Object:  "chat.completion.chunk",
			Created: created,
			Model:   provider.ModelID(),
			Choices: []models.ChunkChoice{{Index: 0, Delta: models.DeltaMsg{Content: "Error: " + canary.Describe(providerName, err)}, FinishReason: "stop"}},
		}
		sendSSE(w, errorChunk)
		flusher.Flush()
		return
	}
	telemetry.RecordSuccess(providerName)
	telemetry.ObserveChatRequest(providerName, req.Model, "200")
	s.recordUsage(tenant, providerName, req.Model, true, len(prompt), len(providerResp.Message), time.Since(sendStart), 200)
	if sessionID != "" {
		s.saveSessionURL(threadID, provider) // threadID is the tenant-scoped key
	}
	text := providerResp.Message
	// Preserve the turn locally, mirroring the non-streaming path.
	s.recordTurn(transcriptID(sessionID, tenant, req.Messages), providerName, provider.ModelID(),
		extractLastUserMessage(req.Messages), prompt, text, "", time.Since(sendStart))
	// Streaming clients (agent harnesses like anv/opencode) read tool calls from
	// delta.tool_calls, not from content. Parse first; when a call is present,
	// emit it as a delta and terminate with finish_reason "tool_calls" instead
	// of replaying the raw JSON as plain text.
	var toolCalls []models.ToolCall
	if len(req.Tools) > 0 {
		toolCalls = parseToolCallsIfPresent(text, req.Tools, providerName)
	}
	if len(toolCalls) > 0 {
		deltas := make([]models.ToolCallDelta, 0, len(toolCalls))
		for i, tc := range toolCalls {
			deltas = append(deltas, models.ToolCallDelta{
				Index:    i,
				ID:       tc.ID,
				Type:     tc.Type,
				Function: tc.Function,
			})
		}
		callChunk := models.ChatCompletionChunk{
			ID:      respID,
			Object:  "chat.completion.chunk",
			Created: created,
			Model:   provider.ModelID(),
			Choices: []models.ChunkChoice{{Index: 0, Delta: models.DeltaMsg{ToolCalls: deltas}}},
		}
		sendSSE(w, callChunk)
		flusher.Flush()
		finalChunk := models.ChatCompletionChunk{
			ID:      respID,
			Object:  "chat.completion.chunk",
			Created: created,
			Model:   provider.ModelID(),
			Choices: []models.ChunkChoice{{Index: 0, FinishReason: determineFinishReason(toolCalls)}},
		}
		sendSSE(w, finalChunk)
		flusher.Flush()
		fmt.Fprintf(w, "data: [DONE]\n\n")
		flusher.Flush()
		return
	}

	const chunkRunes = 20
	for rem := text; len(rem) > 0; {
		select {
		case <-r.Context().Done():
			return
		default:
		}
		n := scanRuneChunk(rem, chunkRunes)
		part := rem[:n]
		rem = rem[n:]
		chunk := models.ChatCompletionChunk{
			ID:      respID,
			Object:  "chat.completion.chunk",
			Created: created,
			Model:   provider.ModelID(),
			Choices: []models.ChunkChoice{{Index: 0, Delta: models.DeltaMsg{Content: part}}},
		}
		sendSSE(w, chunk)
		flusher.Flush()
		time.Sleep(10 * time.Millisecond)
	}

	finalChunk := models.ChatCompletionChunk{
		ID:      respID,
		Object:  "chat.completion.chunk",
		Created: created,
		Model:   provider.ModelID(),
		Choices: []models.ChunkChoice{{Index: 0, FinishReason: "stop"}},
	}
	sendSSE(w, finalChunk)
	flusher.Flush()
	fmt.Fprintf(w, "data: [DONE]\n\n")
	flusher.Flush()
}

// scanRuneChunk returns the byte length of at most maxRunes complete UTF-8
// runes from the start of s so emulated SSE chunks never split multi-byte
// codepoints into invalid UTF-8 sequences.
func scanRuneChunk(s string, maxRunes int) int {
	if maxRunes <= 0 || s == "" {
		return len(s)
	}
	count := 0
	for idx := range s {
		if count == maxRunes {
			return idx
		}
		count++
	}
	return len(s)
}

// sendSSE writes a single SSE event.
func sendSSE(w http.ResponseWriter, data interface{}) {
	jsonBytes, _ := json.Marshal(data)
	fmt.Fprintf(w, "data: %s\n\n", jsonBytes)
}

// ── Helpers ───────────────────────────────────────────────────

// hasToolMessage reports whether the request carries tool results, which is what
// makes a user-message-less follow-up meaningful rather than malformed.
func hasToolMessage(messages []models.ChatMessage) bool {
	for _, m := range messages {
		if m.Role == "tool" {
			return true
		}
	}
	return false
}

// extractLastUserMessage gets the last user message content.
func extractLastUserMessage(messages []models.ChatMessage) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			return messages[i].UnmarshalContent()
		}
	}
	return ""
}

// extractThreadID generates a thread ID from conversation history.
func extractThreadID(messages []models.ChatMessage) string {
	if len(messages) > 0 {
		return fmt.Sprintf("thread-%d", len(messages))
	}
	return "thread-1"
}

// buildPrompt constructs the full prompt from messages.
// Injects tool-calling instructions when tools are present (via prompt engineering,
// mirroring Chimera's approach since browser UIs lack native function-calling APIs).
func buildPrompt(messages []models.ChatMessage, toolDefs []models.Tool, provider string) string {
	var parts []string

	// If tools requested, prepend provider-specific tool prompt
	if len(toolDefs) > 0 {
		toolPrompt := tools.BuildToolPrompt(toolDefs, provider)
		parts = append(parts, toolPrompt)
	}

	for _, msg := range messages {
		content := msg.UnmarshalContent()
		if content == "" {
			continue
		}

		switch msg.Role {
		case "system":
			parts = append(parts, fmt.Sprintf("System: %s", content))
		case "user":
			parts = append(parts, content)
		case "assistant":
			// If assistant already has tool_calls, render them as JSON for context
			if len(msg.ToolCalls) > 0 {
				tcJSON, _ := json.Marshal(map[string]interface{}{"tool_calls": msg.ToolCalls})
				parts = append(parts, fmt.Sprintf("Assistant tool calls: %s", string(tcJSON)))
				if content != "" {
					parts = append(parts, fmt.Sprintf("Assistant: %s", content))
				}
			} else {
				parts = append(parts, fmt.Sprintf("Assistant: %s", content))
			}
		case "tool":
			parts = append(parts, fmt.Sprintf("Tool result (%s): %s", msg.ToolCallID, content))
		}
	}

	return strings.Join(parts, "\n\n")
}

// conversationKey derives a stable key from a message list's opening: the system
// messages plus the first user message. A client continuing the same
// conversation keeps that prefix intact while its history grows.
func conversationKey(tenant, providerName string, msgs []models.ChatMessage) string {
	h := sha256.New()
	for _, m := range msgs {
		if m.Role == "system" {
			fmt.Fprintf(h, "s:%s\n", m.UnmarshalContent())
		}
	}
	for _, m := range msgs {
		if m.Role == "user" {
			fmt.Fprintf(h, "u:%s\n", m.UnmarshalContent())
			break
		}
	}
	return tenant + "|" + providerName + "|" + hex.EncodeToString(h.Sum(nil))[:16]
}

// messageFingerprints gives each message a cheap identity, so a continuation can
// be distinguished from a different conversation that merely shares its opening.
func messageFingerprints(msgs []models.ChatMessage) []string {
	fps := make([]string, 0, len(msgs))
	for _, m := range msgs {
		sum := sha256.Sum256([]byte(m.Role + "\x00" + m.UnmarshalContent() + "\x00" + m.ToolCallID))
		fps = append(fps, hex.EncodeToString(sum[:8]))
	}
	return fps
}

func hasFingerprintPrefix(fps, prefix []string) bool {
	if len(fps) < len(prefix) {
		return false
	}
	for i := range prefix {
		if fps[i] != prefix[i] {
			return false
		}
	}
	return true
}

// isContinuation reports whether msgs extends a conversation already sent for
// this key, and advances the high-water mark. A retried or rewritten history is
// treated as a new conversation, never as a delta.
func (s *Server) isContinuation(tenant, providerName string, msgs []models.ChatMessage) (string, bool) {
	fps := messageFingerprints(msgs)
	key := conversationKey(s.tenantScope(tenant, providerName), providerName, msgs)

	s.convMu.Lock()
	defer s.convMu.Unlock()
	if s.convSeen == nil {
		s.convSeen = map[string]*convTracker{}
	}
	if len(s.convSeen) > 1024 { // bound: conversation tracking is best-effort
		s.convSeen = map[string]*convTracker{}
	}
	prev := s.convSeen[key]
	if prev == nil {
		s.convSeen[key] = &convTracker{thread: key, fps: fps, count: len(fps)}
		return key, false
	}
	if len(fps) <= prev.count || !hasFingerprintPrefix(fps, prev.fps) {
		// Retry or rewritten history: start a clean upstream thread. Reusing the
		// old one would append the full prompt to a transcript that already
		// holds it.
		fresh := fmt.Sprintf("%s-%d", key, time.Now().UnixNano())
		s.convSeen[key] = &convTracker{thread: fresh, fps: fps, count: len(fps)}
		return fresh, false
	}
	prev.fps, prev.count = fps, len(fps)
	return prev.thread, true
}

// buildDeltaPrompt renders only what the upstream conversation has not seen:
// everything after the last assistant message. Tool results land here, which is
// the point — the assistant's own tool-call JSON is already upstream.
func buildDeltaPrompt(messages []models.ChatMessage) string {
	start := -1
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "assistant" {
			start = i
			break
		}
	}
	tail := messages
	if start >= 0 {
		tail = messages[start+1:]
	}
	return strings.TrimSpace(buildPrompt(tail, nil, ""))
}

// promptLimitApplies reports whether the DOM send-button length guard applies to
// this provider. Browserless transports replay an HTTP API, where the only real
// limit is the upstream request size, not a disabled paste target.
func promptLimitApplies(p providers.Provider) bool {
	if b, ok := p.(providers.Browserless); ok && b.Browserless() {
		return false
	}
	return true
}

// parseToolCallsIfPresent checks if the response contains tool calls.
// Delegates to internal/tools, validating names against the requested defs so
// hallucinated function names never reach the client.
func parseToolCallsIfPresent(text string, toolDefs []models.Tool, provider string) []models.ToolCall {
	if len(toolDefs) == 0 {
		return nil
	}
	valid := make([]string, 0, len(toolDefs))
	for _, t := range toolDefs {
		valid = append(valid, t.Function.Name)
	}
	return tools.ParseToolCallsWithDefs(text, valid, provider)
}

func trimNonJSON(text string) string {
	start := strings.IndexByte(text, '{')
	end := strings.LastIndexByte(text, '}')
	if start >= 0 && end > start {
		return text[start : end+1]
	}
	return text
}

// extractSessionID pulls X-Session-Id / Session-Id / X-Thread-Id from headers or req.User.
func extractSessionID(r *http.Request, userField string) string {
	for _, k := range []string{"X-Session-Id", "Session-Id", "X-Thread-Id", "Thread-Id", "x-session-id", "session-id"} {
		if v := r.Header.Get(k); v != "" {
			return strings.TrimSpace(v)
		}
	}
	if strings.TrimSpace(userField) != "" {
		return strings.TrimSpace(userField)
	}
	return ""
}

// buildPrunedPrompt for persistent sessions: only latest user + associated tool results.
func buildPrunedPrompt(messages []models.ChatMessage, toolDefs []models.Tool, provider string) string {
	if len(messages) == 0 {
		return ""
	}
	// If single user message, keep as is (first turn)
	nonSystem := 0
	for _, m := range messages {
		if m.Role != "system" {
			nonSystem++
		}
	}
	if nonSystem <= 1 {
		return buildPrompt(messages, toolDefs, provider)
	}
	// Subsequent turns: take latest user and trailing tool messages
	var pruned []models.ChatMessage
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			// include this user and any following tool messages (already collected)
			pruned = append([]models.ChatMessage{messages[i]}, pruned...)
			break
		}
		if messages[i].Role == "tool" {
			pruned = append([]models.ChatMessage{messages[i]}, pruned...)
		}
	}
	if len(pruned) == 0 {
		pruned = []models.ChatMessage{messages[len(messages)-1]}
	}
	// Tools are deliberately NOT re-injected on a follow-up turn. The upstream
	// conversation already carries the tool block from turn 1, so re-sending it
	// (40k+ chars of schemas in a harness spin) duplicates the largest part of the
	// prompt and is what kept "pruned" turns at ~45k characters.
	return buildPrompt(pruned, nil, provider)
}

// maxSessionIDLen bounds a client-chosen session id on the fork endpoint.
const maxSessionIDLen = 256

// validSessionID rejects ids that are empty, oversized or carry control
// characters (they end up in logs and, for chimera-spin, in file names).
func validSessionID(id string) bool {
	if id == "" || len(id) > maxSessionIDLen {
		return false
	}
	for _, r := range id {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// newForkID mints a session id for a fork whose caller did not name one.
func newForkID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("fork-%d", time.Now().UnixNano())
	}
	return "fork-" + hex.EncodeToString(b[:])
}

// forkRequest is the body of POST /v1/sessions/fork.
type forkRequest struct {
	From  string `json:"from"`
	To    string `json:"to"`
	Model string `json:"model"`
}

// handleSessionFork branches an existing X-Session-Id conversation into a new
// session that points at the SAME upstream conversation and parent message
// (providers.Forker). The fork is a pointer copy: nothing is sent upstream
// until the new session's first turn, which then continues from the shared
// context at zero re-send cost.
//
// Both ids are scoped to the caller's tenant, so a tenant can only fork its
// own sessions: another tenant's id resolves to a key that does not exist and
// answers 404, indistinguishable from a session that never existed.
//
// The provider mutex is deliberately NOT taken: the copy is atomic in the
// provider's conversation table, so a fork issued while the source has a turn
// in flight branches from the source's last completed turn instead of waiting
// out the turn. Turns on the fork and the source are still serialized by that
// same mutex in doProviderTurn, so siblings never race for one parent.
func (s *Server) handleSessionFork(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var req forkRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("invalid request: %v", err))
		return
	}
	req.From, req.To = strings.TrimSpace(req.From), strings.TrimSpace(req.To)
	if req.From == "" {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", `"from" (the session id to fork) is required`)
		return
	}
	if !validSessionID(req.From) {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", `"from" is not a valid session id`)
		return
	}
	if req.To == "" {
		req.To = newForkID()
	} else if !validSessionID(req.To) {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf(`"to" must be 1-%d printable characters`, maxSessionIDLen))
		return
	}
	if req.To == req.From {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", `"to" must differ from "from"`)
		return
	}

	provider, _, providerName := s.providerForModel(req.Model)
	if provider == nil {
		writeJSONError(w, http.StatusBadRequest, "model_not_found", "no provider available for model "+req.Model)
		return
	}

	tenant := s.tenantOf(r)
	err := providers.Fork(provider, s.sessionThread(tenant, providerName, req.From), s.sessionThread(tenant, providerName, req.To))
	switch {
	case err == nil:
	case errors.Is(err, providers.ErrForkUnsupported):
		writeJSONError(w, http.StatusNotImplemented, "fork_unsupported",
			fmt.Sprintf("provider %s cannot fork sessions: %v", providerName, err))
		return
	case errors.Is(err, providers.ErrForkUnknownSession):
		writeJSONError(w, http.StatusNotFound, "session_not_found",
			fmt.Sprintf("no upstream conversation for session %q on %s (never used, evicted, or cleared by /v1/refresh)", req.From, providerName))
		return
	case errors.Is(err, providers.ErrForkSessionExists):
		writeJSONError(w, http.StatusConflict, "session_exists",
			fmt.Sprintf("session %q already has an upstream conversation on %s; pick another \"to\"", req.To, providerName))
		return
	default:
		writeJSONError(w, http.StatusInternalServerError, "provider_error", fmt.Sprintf("fork failed: %v", err))
		return
	}

	log_.Infof("Forked session %q -> %q on %s (tenant %q)", req.From, req.To, providerName, tenant)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"object":     "session.fork",
		"session_id": req.To,
		"from":       req.From,
		"provider":   providerName,
		"model":      provider.ModelID(),
	})
}

// handleRefresh refreshes the provider tab (navigates to new chat).
// Supports ?provider=qwen&model=chimera-qwen or JSON {"model":"chimera-qwen"}.
// Used to recover from stale DOM / “no assistant messages found” after long idle.
func (s *Server) handleRefresh(w http.ResponseWriter, r *http.Request) {
	// Resolve target provider: query ?provider= or ?model= or JSON body {"model":"...","provider":"..."}
	targetModel := r.URL.Query().Get("model")
	if targetModel == "" {
		targetModel = r.URL.Query().Get("provider")
	}
	// Try JSON body as fallback (ignore error — body may be empty for GET)
	if targetModel == "" && r.Body != nil && r.ContentLength != 0 {
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		var body struct {
			Model    string `json:"model"`
			Provider string `json:"provider"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Model != "" {
			targetModel = body.Model
		} else if body.Provider != "" {
			targetModel = body.Provider
		}
	}
	var provider providers.Provider
	var mu *sync.Mutex
	var providerName string
	if targetModel != "" {
		provider, mu, providerName = s.providerForModel(targetModel)
	} else {
		// Default to single provider or deterministic first pooled
		if s.provider != nil {
			providerName = s.provider.Name()
			provider = s.provider
			mu = s.mus[providerName]
			if mu == nil {
				mu = &s.mu
			}
		} else {
			provider, mu, providerName = s.providerForModel("")
		}
	}
	if provider == nil {
		writeJSONError(w, http.StatusBadRequest, "model_not_found", "no provider found for refresh")
		return
	}
	if mu == nil {
		mu = &s.mu
	}
	tenant := s.tenantOf(r)
	if s.tenantScopedRefresh(tenant, provider) {
		// A browserless NewChat would clear every tenant's conversations; give
		// this tenant a fresh generation of its own instead. Its old upstream
		// threads are simply never addressed again and age out of the
		// provider's bounded table.
		gen := s.bumpTenantGen(tenant, providerName)
		log_.Infof("Tenant-scoped refresh for %q on provider %s (generation %d)", tenant, providerName, gen)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status":     "ok",
			"provider":   providerName,
			"model":      provider.ModelID(),
			"scope":      "tenant",
			"elapsed_ms": 0,
		})
		return
	}
	log_.Infof("Refresh requested for provider %s (model hint=%q) from %s", providerName, targetModel, r.RemoteAddr)
	if !acquireProviderLock(r.Context(), mu, 30*time.Second) {
		writeJSONError(w, http.StatusGatewayTimeout, "provider_busy", "provider busy, try again later")
		return
	}
	start := time.Now()
	err := provider.NewChat()
	elapsed := time.Since(start)
	mu.Unlock()
	if err != nil {
		log_.Errorf("Refresh failed for %s: %v (elapsed %v)", providerName, err, elapsed)
		writeJSONError(w, http.StatusInternalServerError, "provider_error", fmt.Sprintf("refresh failed for %s: %v", providerName, err))
		return
	}
	// The provider's conversation state is gone; continuation tracking must
	// not keep sending deltas into conversations that no longer hold the rest.
	s.forgetConversations(providerName)
	log_.Infof("Refresh succeeded for %s in %v", providerName, elapsed)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":     "ok",
		"provider":   providerName,
		"model":      provider.ModelID(),
		"scope":      "provider",
		"elapsed_ms": elapsed.Milliseconds(),
	})
}

// determineFinishReason returns the appropriate finish reason.
func determineFinishReason(toolCalls []models.ToolCall) string {
	if len(toolCalls) > 0 {
		return "tool_calls"
	}
	return "stop"
}

// estimateTokens provides a rough token count estimate.
func estimateTokens(text string) int {
	// Rough approximation: ~4 chars per token
	return (len(text) + 3) / 4
}
