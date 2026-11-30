package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/chimera/chimera/internal/models"
	"github.com/chimera/chimera/internal/providers/webapi"
	"github.com/chimera/chimera/internal/telemetry"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// deadSessionProvider fails every turn the way a two-week-idle DeepSeek
// session did on 2026-12-01.
type deadSessionProvider struct{ mockProvider }

func (m *deadSessionProvider) SendMessage(string, string) (*models.ProviderResponse, error) {
	return nil, fmt.Errorf("%w: deepseek error 40003: INVALID_TOKEN (re-export with: chimera auth login deepseek)", webapi.ErrSessionExpired)
}

// A dead session must reach the client as session_expired with the
// re-export command — not as an opaque provider_error.
func TestProviderErrorCarriesCanaryClass(t *testing.T) {
	before := testutil.ToFloat64(telemetry.Default.ProviderErrors.WithLabelValues("deepseek", "session_expired"))
	srv := NewServer(testConfig(), &deadSessionProvider{mockProvider{name: "deepseek", modelID: "chimera-deepseek"}})

	w := chatPOST(t, srv, `{"model":"chimera-deepseek","messages":[{"role":"user","content":"hi"}]}`, nil)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (wire-compatible)", w.Code)
	}
	var body struct {
		Error struct {
			Type    string `json:"type"`
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("body: %v (%s)", err, w.Body.String())
	}
	if body.Error.Type != "provider_error" {
		t.Errorf("type = %q, want provider_error (unchanged for existing clients)", body.Error.Type)
	}
	if body.Error.Code != "session_expired" {
		t.Errorf("code = %q, want session_expired", body.Error.Code)
	}
	if !strings.Contains(body.Error.Message, "chimera auth login deepseek") {
		t.Errorf("message lacks the re-export command: %q", body.Error.Message)
	}
	after := testutil.ToFloat64(telemetry.Default.ProviderErrors.WithLabelValues("deepseek", "session_expired"))
	if after != before+1 {
		t.Errorf("provider_errors_total{reason=session_expired} moved %v -> %v", before, after)
	}
}

// Non-provider errors keep their old shape: no code field.
func TestJSONErrorWithoutCodeOmitsField(t *testing.T) {
	srv := NewServer(testConfig(), &mockProvider{name: "chatgpt", modelID: "chimera-chatgpt"})
	w := chatPOST(t, srv, `{"model":"chimera-chatgpt","messages":[]}`, nil)
	if w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), `"code"`) {
		t.Fatalf("got %d %s", w.Code, w.Body.String())
	}
}
