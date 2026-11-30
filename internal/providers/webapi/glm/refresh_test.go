package glmweb

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/chimera/chimera/internal/providers/webapi"
)

// A 200 refresh with no access token is a body-level rejection of the
// credential: it must carry ErrSessionExpired so callers print re-export.
func TestRefreshBodyRejectionIsSessionExpired(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"status":10002,"message":"refresh token invalid","result":{}}`)
	}))
	defer srv.Close()

	c := NewClient(&webapi.Session{AccessToken: "dead", Cookies: map[string]string{"x": "y"}}, 5*time.Second, "auto", "")
	c.Base = srv.URL
	err := c.Refresh()
	if !errors.Is(err, webapi.ErrSessionExpired) {
		t.Fatalf("want ErrSessionExpired, got %v", err)
	}
}
