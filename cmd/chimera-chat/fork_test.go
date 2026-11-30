package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/chimera/chimera/internal/spin"
)

func TestForkCommandBranchesConversation(t *testing.T) {
	var req map[string]string
	refreshed := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/sessions/fork":
			_ = json.NewDecoder(r.Body).Decode(&req)
			fmt.Fprintf(w, `{"session_id":%q}`, req["to"])
		case "/v1/refresh":
			refreshed = true
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	m := newTestModel()
	m.sessionsDir = t.TempDir()
	m.token = "t"
	m.client = spin.NewClient(srv.URL+"/v1", "t", "chimera-deepseek", "chat-1")
	m.rewire()

	// Nothing to branch before the first turn.
	m.input.SetValue("/fork")
	if _, cmd := m.submit(); cmd != nil {
		t.Fatal("/fork before any turn must not call the gateway")
	}

	m.client.Turns = 3
	m.ledger.Observe(spin.Event{Kind: spin.EventRound, Round: 1, PromptChars: 500, Text: "reply"})
	inherited := m.ledger.EstUpstream()

	m.input.SetValue("/fork chat-branch")
	_, cmd := m.submit()
	if cmd == nil {
		t.Fatal("/fork returned no command")
	}
	msg, ok := cmd().(forkedMsg)
	if !ok || msg.err != nil {
		t.Fatalf("fork msg = %+v", msg)
	}
	m.Update(msg)

	if req["from"] != "chat-1" || req["to"] != "chat-branch" || req["model"] != "chimera-deepseek" {
		t.Fatalf("fork request = %v", req)
	}
	if refreshed {
		t.Fatal("/fork must never call /v1/refresh (it would clear the source conversation)")
	}
	if m.client.Session != "chat-branch" || m.client.Turns != 1 {
		t.Fatalf("after fork: session=%q turns=%d", m.client.Session, m.client.Turns)
	}
	if m.runner.Client != m.client {
		t.Fatal("runner not rewired onto the branch client")
	}
	if m.ledger.EstUpstream() != inherited {
		t.Fatalf("branch ledger estimate = %d, want inherited %d", m.ledger.EstUpstream(), inherited)
	}
	if !strings.Contains(stripANSI(m.View()), "forked") {
		t.Fatal("no fork notice in the transcript")
	}
}
