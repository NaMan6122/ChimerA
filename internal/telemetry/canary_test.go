package telemetry

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestRecordCanarySetsOneClassAndLastSuccess(t *testing.T) {
	m := New()
	classes := []string{"ok", "session_expired", "protocol_drift"}

	m.RecordCanary("deepseek", "session_expired", classes, 400*time.Millisecond)
	if got := testutil.ToFloat64(m.CanaryStatus.WithLabelValues("deepseek", "session_expired")); got != 1 {
		t.Fatalf("current class gauge = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.CanaryStatus.WithLabelValues("deepseek", "ok")); got != 0 {
		t.Fatalf("other class gauge = %v, want 0 (written, not absent)", got)
	}
	if got := testutil.ToFloat64(m.CanaryLastSuccess.WithLabelValues("deepseek")); got != 0 {
		t.Fatalf("a failing probe must not stamp last success, got %v", got)
	}

	m.RecordCanary("deepseek", "ok", classes, 2*time.Second)
	if got := testutil.ToFloat64(m.CanaryStatus.WithLabelValues("deepseek", "session_expired")); got != 0 {
		t.Fatalf("recovered provider kept a stale failure gauge: %v", got)
	}
	if got := testutil.ToFloat64(m.CanaryLastSuccess.WithLabelValues("deepseek")); got < float64(time.Now().Add(-time.Minute).Unix()) {
		t.Fatalf("last success not stamped: %v", got)
	}
	if got := testutil.ToFloat64(m.CanaryLatency.WithLabelValues("deepseek")); got != 2 {
		t.Fatalf("latency = %v, want 2", got)
	}
	if got := testutil.ToFloat64(m.CanaryRuns.WithLabelValues("deepseek", "ok")); got != 1 {
		t.Fatalf("runs{ok} = %v", got)
	}

	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if !strings.Contains(rec.Body.String(), `chimera_canary_status{class="ok",provider="deepseek"} 1`) {
		t.Fatalf("exposition missing canary gauge:\n%s", rec.Body.String())
	}
}
