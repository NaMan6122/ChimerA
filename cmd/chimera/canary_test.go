package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/chimera/chimera/internal/canary"
)

func TestParseCanaryArgs(t *testing.T) {
	cases := []struct {
		args    []string
		target  string
		json    bool
		cont    bool
		every   time.Duration
		wantErr bool
	}{
		{nil, "all", false, false, 0, false},
		{[]string{"deepseek"}, "deepseek", false, false, 0, false},
		{[]string{"deepseek", "--json"}, "deepseek", true, false, 0, false},
		{[]string{"--json", "--continuity", "Kimi"}, "kimi", true, true, 0, false},
		{[]string{"all", "--interval", "5m"}, "all", false, false, 5 * time.Minute, false},
		{[]string{"--interval", "1s"}, "", false, false, 0, true}, // a real turn per provider per second is abuse
		{[]string{"a", "b"}, "", false, false, 0, true},
		{[]string{"--nope"}, "", false, false, 0, true},
	}
	for _, tc := range cases {
		o, err := parseCanaryArgs(tc.args)
		if tc.wantErr {
			if err == nil {
				t.Errorf("%v: want error", tc.args)
			}
			continue
		}
		if err != nil {
			t.Errorf("%v: %v", tc.args, err)
			continue
		}
		if o.Target != tc.target || o.JSON != tc.json || o.Continuity != tc.cont || o.Interval != tc.every {
			t.Errorf("%v: got %+v", tc.args, o)
		}
		if o.Timeout != canary.DefaultTimeout {
			t.Errorf("%v: timeout = %s", tc.args, o.Timeout)
		}
	}
}

func TestCanaryTargets(t *testing.T) {
	all, explicit, err := canaryTargets("all")
	if err != nil || explicit || len(all) < 7 {
		t.Fatalf("all: %v %v %v", all, explicit, err)
	}
	one, explicit, err := canaryTargets("deepseek")
	if err != nil || !explicit || len(one) != 1 || one[0] != "deepseek" {
		t.Fatalf("deepseek: %v %v %v", one, explicit, err)
	}
	if _, _, err := canaryTargets("claude"); err == nil || !strings.Contains(err.Error(), "DOM-only") {
		t.Fatalf("claude should be refused with a pointer, got %v", err)
	}
}

func TestCanaryExitCode(t *testing.T) {
	ok := canary.Result{Provider: "a", Class: canary.OK, Stage: "done"}
	missing := canary.Result{Provider: "b", Class: canary.NoSession, Stage: "session"}
	dead := canary.Result{Provider: "c", Class: canary.SessionExpired, Stage: "init"}

	if got := canaryExitCode([]canary.Result{ok, missing}, false); got != 0 {
		t.Errorf("all-mode: a provider never set up is not a failure; got %d", got)
	}
	if got := canaryExitCode([]canary.Result{missing}, true); got != 1 {
		t.Errorf("an explicitly named provider without a session fails; got %d", got)
	}
	if got := canaryExitCode([]canary.Result{missing, missing}, false); got != 1 {
		t.Errorf("no session anywhere fails; got %d", got)
	}
	if got := canaryExitCode([]canary.Result{ok, dead}, false); got != 1 {
		t.Errorf("any non-ok probe fails; got %d", got)
	}
}

func TestRenderCanaryAndJSON(t *testing.T) {
	results := []canary.Result{
		{Provider: "kimi", Class: canary.OK, Stage: "done", LatencyMS: 2300, Detail: `answered: "OK"`},
		{Provider: "deepseek", Class: canary.SessionExpired, Stage: "init", LatencyMS: 400,
			Detail: "session expired: deepseek error 40003: INVALID_TOKEN", Hint: canary.Hint(canary.SessionExpired, "deepseek")},
		{Provider: "grok", Class: canary.NoSession, Stage: "session", Detail: "no session file at /x/grok.json", Hint: canary.Hint(canary.NoSession, "grok")},
	}
	out := renderCanary(results, false)
	for _, want := range []string{
		"3 provider(s)", "✓ kimi", "✗ deepseek", "session_expired", "init: session expired",
		"→ re-export the session: chimera auth login deepseek", "· grok", "1 ok, 1 failing, 1 without a session",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("table missing %q:\n%s", want, out)
		}
	}

	var buf bytes.Buffer
	writeCanary(&buf, results, canaryOptions{JSON: true})
	var doc struct {
		OK      bool `json:"ok"`
		Results []struct {
			Provider  string `json:"provider"`
			Class     string `json:"class"`
			LatencyMS int64  `json:"latency_ms"`
			Hint      string `json:"hint"`
		} `json:"results"`
	}
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatalf("--json output is not JSON: %v\n%s", err, buf.String())
	}
	if doc.OK || len(doc.Results) != 3 || doc.Results[1].Class != "session_expired" || doc.Results[0].LatencyMS != 2300 {
		t.Fatalf("unexpected doc: %+v", doc)
	}
}
