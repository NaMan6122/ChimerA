package canary

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// gatewayTurner probes one provider through a running Chimera gateway:
// POST <base>/chat/completions, model chimera-<provider>, X-Session-Id = the
// probe's thread. The gateway classifies provider failures itself (error.code
// carries the canary class), so nothing is re-derived from vendor text here.
type gatewayTurner struct {
	base, token, model string
	http               *http.Client
	// rateWait spaces retries after the GATEWAY's own limiter answered 429
	// (rate_limit_exceeded) — that is the gateway pacing its callers, not the
	// vendor throttling the account, so it is retried rather than reported.
	rateWait time.Duration
	retries  int
}

func newGatewayTurner(base, token, provider string) *gatewayTurner {
	return &gatewayTurner{
		base:     strings.TrimRight(base, "/"),
		token:    token,
		model:    "chimera-" + provider,
		http:     &http.Client{Timeout: 5 * time.Minute},
		rateWait: 2500 * time.Millisecond,
		retries:  4,
	}
}

// Init is a no-op: the gateway already holds and probed the session, and the
// model list is resolved once per run by the caller (/v1/models is throttled).
func (g *gatewayTurner) Init() error { return nil }

func (g *gatewayTurner) Send(prompt, threadID string) (string, error) {
	body, _ := json.Marshal(map[string]any{
		"model":    g.model,
		"stream":   false, // in-stream errors arrive as HTTP 200 (README known issue #2)
		"messages": []map[string]string{{"role": "user", "content": prompt}},
	})
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequest(http.MethodPost, g.base+"/chat/completions", bytes.NewReader(body))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Session-Id", threadID)
		if g.token != "" {
			req.Header.Set("Authorization", "Bearer "+g.token)
		}
		resp, err := g.http.Do(req)
		if err != nil {
			return "", &GatewayError{Class: Unreachable, Message: err.Error()}
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			return parseCompletion(raw)
		}
		gerr := parseGatewayError(resp.StatusCode, raw)
		if gerr.Type == "rate_limit_exceeded" && attempt < g.retries {
			time.Sleep(g.rateWait)
			continue
		}
		return "", gerr
	}
}

func parseCompletion(raw []byte) (string, error) {
	var doc struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Error *struct {
			Message string `json:"message"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", &GatewayError{Class: ProtocolDrift, Message: "gateway answered 200 with a non-JSON body: " + clip(string(raw))}
	}
	if doc.Error != nil {
		return "", &GatewayError{Class: classOrDrift(doc.Error.Code, doc.Error.Message), Message: doc.Error.Message}
	}
	if len(doc.Choices) == 0 {
		return "", &GatewayError{Class: ProtocolDrift, Message: "gateway answered 200 with no choices"}
	}
	return doc.Choices[0].Message.Content, nil
}

// GatewayError is a failure reported by (or reaching) the gateway, already
// classified. Classify honours its Class.
type GatewayError struct {
	Status  int
	Type    string // the gateway's error.type (provider_error, rate_limit_exceeded, …)
	Class   Class
	Message string
}

func (e *GatewayError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("gateway HTTP %d %s: %s", e.Status, e.Type, e.Message)
	}
	return "gateway: " + e.Message
}

func parseGatewayError(status int, raw []byte) *GatewayError {
	var doc struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &doc)
	e := &GatewayError{Status: status, Type: doc.Error.Type, Message: doc.Error.Message}
	if e.Message == "" {
		e.Message = clip(string(raw))
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		e.Class = Unreachable
		e.Message += " — the gateway rejected the token (pass --token or set CHIMERA_TOKEN)"
	case doc.Error.Type == "model_not_found" || status == http.StatusNotFound:
		e.Class = NoSession
		e.Message += " — the gateway does not serve this provider (no session, or not in its pool)"
	case status == http.StatusTooManyRequests:
		e.Class = RateLimited
	default:
		e.Class = classOrDrift(doc.Error.Code, e.Message)
	}
	return e
}

// classOrDrift trusts the gateway's error.code when it is a known class and
// falls back to classifying the message text.
func classOrDrift(code, message string) Class {
	if c := Class(code); IsClass(c) && c != OK {
		return c
	}
	return Classify(errors.New(message))
}
