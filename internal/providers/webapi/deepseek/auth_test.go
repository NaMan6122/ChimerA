package deepseekweb

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/chimera/chimera/internal/config"
	"github.com/chimera/chimera/internal/providers/webapi"
)

// invalidTokenBody is the envelope a two-week-idle session got on every call
// (measured live 2026-12-01): HTTP 200, code 40003.
const invalidTokenBody = `{"code":40003,"msg":"INVALID_TOKEN","data":null}`

// authServer answers every endpoint with the given status and body.
func authServer(t *testing.T, status int, body string) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	c := NewClient(&webapi.Session{AccessToken: "dead", Cookies: map[string]string{"aws-waf-token": "x"}}, 10*time.Second)
	c.BaseURL = srv.URL
	return c
}

// The 40003 regression: it used to be a plain "deepseek error 40003" that the
// gateway surfaced as provider_error, and Init logged the provider "ready".
func TestInvalidTokenEnvelopeIsSessionExpired(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"http200 code 40003", 200, invalidTokenBody},
		{"http401 code 40003", 401, invalidTokenBody},
		{"http200 code 40002", 200, `{"code":40002,"msg":"Authorization Failed (invalid token)","data":null}`},
		{"http200 code 40001", 200, `{"code":40001,"msg":"MISSING_TOKEN","data":null}`},
		{"biz code with token message", 200, `{"code":0,"data":{"biz_code":7,"biz_msg":"TOKEN_EXPIRED"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := authServer(t, tc.status, tc.body)
			_, err := c.CreatePowChallenge(CompletionPath)
			if !errors.Is(err, webapi.ErrSessionExpired) {
				t.Fatalf("want ErrSessionExpired, got %v", err)
			}
			if !strings.Contains(err.Error(), "chimera auth login deepseek") {
				t.Errorf("error should carry the re-export command: %v", err)
			}
			if tc.status != 200 {
				var he *webapi.HTTPError
				if !errors.As(err, &he) || he.Status != tc.status {
					t.Errorf("non-200 must keep the HTTPError in the chain: %v", err)
				}
			}
		})
	}
}

func TestOtherEnvelopeCodesAreNotSessionExpired(t *testing.T) {
	c := authServer(t, 200, `{"code":50000,"msg":"internal","data":null}`)
	_, err := c.CreateChatSession()
	if err == nil || errors.Is(err, webapi.ErrSessionExpired) {
		t.Fatalf("a non-auth code must not read as a dead session: %v", err)
	}
}

// A turn on a dead session must surface ErrSessionExpired from the provider,
// so the gateway prints the re-export instruction.
func TestSendMessageOnDeadSessionIsSessionExpired(t *testing.T) {
	c := authServer(t, 200, invalidTokenBody)
	p := New(&config.Config{ResponseTimeout: 10 * time.Second})
	p.client = c
	_, err := p.SendMessage("hi", "t1")
	if !errors.Is(err, webapi.ErrSessionExpired) {
		t.Fatalf("want ErrSessionExpired, got %v", err)
	}
	if webapi.Reason(err) != "session_expired" {
		t.Errorf("fallback reason = %q, want session_expired", webapi.Reason(err))
	}
}

// The completion endpoint can answer 200 + a JSON envelope instead of a
// stream when the token dies between the PoW call and the turn.
func TestCompletionEnvelopeOnDeadSession(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/create_pow_challenge") {
			fmt.Fprintf(w, `{"code":0,"data":{"biz_data":{"challenge":{"challenge":%q,"salt":%q,"expire_at":%d,"difficulty":144000}}}}`,
				vecChallenge, vecSalt, vecExpireAt)
			return
		}
		fmt.Fprint(w, invalidTokenBody)
	}))
	defer srv.Close()
	c := NewClient(&webapi.Session{AccessToken: "t", Cookies: map[string]string{"aws-waf-token": "x"}}, 30*time.Second)
	c.BaseURL = srv.URL
	_, err := c.Send("sess-1", "", "hi", false)
	if !errors.Is(err, webapi.ErrSessionExpired) {
		t.Fatalf("want ErrSessionExpired, got %v", err)
	}
}
