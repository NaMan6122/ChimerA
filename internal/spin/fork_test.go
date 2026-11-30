package spin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClientForkSetsBranchSession(t *testing.T) {
	var got map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/sessions/fork" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		switch got["from"] {
		case "gone":
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":{"type":"session_not_found","message":"no upstream conversation"}}`)
		case "glm":
			w.WriteHeader(http.StatusNotImplemented)
			fmt.Fprint(w, `{"error":{"type":"fork_unsupported","message":"provider glm cannot fork sessions"}}`)
		default:
			fmt.Fprintf(w, `{"object":"session.fork","session_id":%q,"from":%q}`, got["to"], got["from"])
		}
	}))
	defer srv.Close()

	c := NewClient(srv.URL+"/v1", "tok", "chimera-deepseek", "spin-branch")
	if err := c.Fork("spin-base"); err != nil {
		t.Fatalf("fork: %v", err)
	}
	if got["from"] != "spin-base" || got["to"] != "spin-branch" || got["model"] != "chimera-deepseek" {
		t.Fatalf("fork request = %v", got)
	}
	// The inherited conversation already carries the system prompt and tool
	// schemas: the first turn must not re-send them.
	if c.Turns != 1 || c.Session != "spin-branch" {
		t.Fatalf("after fork: session=%q turns=%d", c.Session, c.Turns)
	}

	c2 := NewClient(srv.URL+"/v1", "tok", "chimera-deepseek", "x")
	if err := c2.Fork("gone"); err == nil || !strings.Contains(err.Error(), "no upstream conversation") {
		t.Fatalf("404: %v", err)
	}
	if c2.Turns != 0 {
		t.Fatal("a failed fork must leave the client untouched")
	}
	if err := c2.Fork("glm"); err == nil || !strings.Contains(err.Error(), "cannot fork") {
		t.Fatalf("501: %v", err)
	}
}

func TestRunnerAfterForkSendsOnlyTheTask(t *testing.T) {
	var first chatRequest
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/sessions/fork") {
			fmt.Fprint(w, `{"session_id":"b"}`)
			return
		}
		n++
		if n == 1 {
			_ = json.NewDecoder(r.Body).Decode(&first)
		}
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()

	c := NewClient(srv.URL+"/v1", "tok", "m", "b")
	if err := c.Fork("a"); err != nil {
		t.Fatal(err)
	}
	r := NewRunner(c, &Executor{Root: t.TempDir()}, 2)
	if _, err := r.Run("try the other approach"); err != nil {
		t.Fatal(err)
	}
	if len(first.Tools) != 0 {
		t.Fatalf("forked first turn re-declared %d tool schemas", len(first.Tools))
	}
	if len(first.Messages) != 1 || first.Messages[0].Role != "user" {
		t.Fatalf("forked first turn sent %+v, want only the user task", first.Messages)
	}
}

func TestLedgerUpstreamStateAndInherit(t *testing.T) {
	dir := t.TempDir()

	if _, _, ok := UpstreamState(dir, "missing"); ok {
		t.Fatal("missing ledger reported ok")
	}

	l := NewLedger(dir, "base")
	l.Observe(Event{Kind: EventTask, Text: "task"})
	l.Observe(Event{Kind: EventRound, Round: 1, PromptChars: 100, Text: "reply"})
	l.Observe(Event{Kind: EventResult, Round: 1, Result: strings.Repeat("x", 50)})
	want := l.EstUpstream()
	l.Close()

	up, chars, ok := UpstreamState(dir, "base")
	if !ok || up != "base" || chars != want {
		t.Fatalf("UpstreamState = (%q, %d, %v), want (base, %d, true)", up, chars, ok, want)
	}

	// After a compaction the live generation is "<id>-c1" with a fresh window.
	l2 := NewLedger(dir, "rot")
	l2.Observe(Event{Kind: EventRound, Round: 1, PromptChars: 90000})
	l2.Rotate()
	l2.Observe(Event{Kind: EventRound, Round: 2, PromptChars: 10})
	want2 := l2.EstUpstream()
	l2.Close()
	up, chars, _ = UpstreamState(dir, "rot")
	if up != "rot-c1" || chars != want2 {
		t.Fatalf("after rotate = (%q, %d), want (rot-c1, %d)", up, chars, want2)
	}

	// A fork inherits the estimate (so compaction counts it), and a fork of
	// the fork inherits that plus its own work.
	f := NewLedger(dir, "branch")
	f.Inherit("base", want)
	if f.EstUpstream() != want {
		t.Fatalf("inherited estimate = %d, want %d", f.EstUpstream(), want)
	}
	f.Observe(Event{Kind: EventRound, Round: 1, PromptChars: 20, Text: "ok"})
	afterRound := f.EstUpstream()
	if afterRound != want+22 {
		t.Fatalf("fork round must not re-count schemas: %d, want %d", afterRound, want+22)
	}
	f.Close()
	if _, chars, _ := UpstreamState(dir, "branch"); chars != afterRound {
		t.Fatalf("fork-of-fork inherits %d, want %d", chars, afterRound)
	}
}
