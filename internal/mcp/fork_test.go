package mcp

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/chimera/chimera/internal/models"
	"github.com/chimera/chimera/internal/providers"
	"github.com/chimera/chimera/internal/providers/webapi"
)

// forkMock is a parent-pointer transport over the real ConvStore: each turn
// records the parent it continued from and advances the thread's pointer.
type forkMock struct {
	mockProvider
	convs   webapi.ConvStore[string]
	parents []string
	n       int
}

func (m *forkMock) SendMessage(text, threadID string) (*models.ProviderResponse, error) {
	parent, _ := m.convs.Get(threadID)
	m.mu.Lock()
	m.parents = append(m.parents, parent)
	m.n++
	next := fmt.Sprintf("m%d", m.n)
	m.mu.Unlock()
	m.convs.Set(threadID, next)
	return &models.ProviderResponse{Message: "ok", ThreadID: threadID}, nil
}

func (m *forkMock) Fork(src, dst string) error { return m.convs.Fork(src, dst, nil) }

var _ providers.Forker = (*forkMock)(nil)

func forkCall(id int, args map[string]any) string {
	return reqJSON(id, "tools/call", map[string]any{"name": "fork", "arguments": args})
}

func chatCall(id int, msg, session string) string {
	return reqJSON(id, "tools/call", map[string]any{"name": "chat", "arguments": map[string]any{"message": msg, "session_id": session}})
}

func TestForkTool(t *testing.T) {
	mock := &forkMock{mockProvider: mockProvider{name: "alpha", model: "chimera-alpha"}}
	raw := runServe(t, newDeps(mock),
		chatCall(1, "seed", "base"), // base → m1
		forkCall(2, map[string]any{"from": "base", "to": "branch"}),
		chatCall(3, "source moves", "base"), // from m1 → m2
		chatCall(4, "what if", "branch"),    // must continue from m1
		forkCall(5, map[string]any{"from": "nope"}),
		forkCall(6, map[string]any{"from": "base", "to": "branch"}),
		forkCall(7, map[string]any{"from": "base"}),
		forkCall(8, map[string]any{}),
	)
	resp := responses(t, raw)
	if len(resp) != 8 {
		t.Fatalf("want 8 responses, got %d", len(resp))
	}

	var out map[string]string
	if err := json.Unmarshal([]byte(toolText(t, resp[1])), &out); err != nil {
		t.Fatalf("fork result is not JSON: %v", err)
	}
	if out["session_id"] != "branch" || out["from"] != "base" || out["provider"] != "alpha" {
		t.Fatalf("fork result = %v", out)
	}
	mock.mu.Lock()
	parents := append([]string(nil), mock.parents...)
	mock.mu.Unlock()
	if len(parents) != 3 || parents[1] != "m1" || parents[2] != "m1" {
		t.Fatalf("parents = %v, want [\"\" m1 m1] (branch continues from the fork point)", parents)
	}

	if res := resultOf(t, resp[4]); res["isError"] != true || !strings.Contains(toolText(t, resp[4]), "no upstream conversation") {
		t.Errorf("unknown source: %v", res)
	}
	if res := resultOf(t, resp[5]); res["isError"] != true || !strings.Contains(toolText(t, resp[5]), "already exists") {
		t.Errorf("existing destination: %v", res)
	}
	if !strings.Contains(toolText(t, resp[6]), `"session_id":"mcp-fork-`) {
		t.Errorf("minted id missing: %s", toolText(t, resp[6]))
	}
	if errorCode(t, resp[7]) != codeInvalidParams {
		t.Errorf("missing from must be invalid params")
	}
}

func TestForkToolUnsupported(t *testing.T) {
	mock := &mockProvider{name: "alpha", model: "chimera-alpha"}
	raw := runServe(t, newDeps(mock), forkCall(1, map[string]any{"from": "base"}))
	resp := responses(t, raw)
	res := resultOf(t, resp[0])
	if res["isError"] != true || !strings.Contains(toolText(t, resp[0]), "fork unsupported") {
		t.Fatalf("non-forking provider: %v", res)
	}
}
