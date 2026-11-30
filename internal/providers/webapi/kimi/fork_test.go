package kimiweb

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/chimera/chimera/internal/config"
	"github.com/chimera/chimera/internal/providers"
	"github.com/chimera/chimera/internal/providers/webapi"
)

func newForkProvider(t *testing.T, base string) *Provider {
	t.Helper()
	dir := t.TempDir()
	p := New(&config.Config{KimiWebModel: "auto", ResponseTimeout: 10 * time.Second, LogDir: dir, LogLevel: "error"})
	p.client = NewClient(&webapi.Session{
		AccessToken: "refresh-original",
		Cookies:     map[string]string{"kimi_session": "harvested"},
	}, 10*time.Second, "auto", "")
	p.client.Base = base
	return p
}

func TestForkBranchesChat(t *testing.T) {
	fake := &fakeKimi{}
	srv := newFakeKimiServer(t, fake)
	defer srv.Close()
	p := newForkProvider(t, srv.URL)

	if _, err := p.SendMessage("seed", "src"); err != nil { // → chat, parent1
		t.Fatalf("seed: %v", err)
	}
	if err := p.Fork("src", "dst"); err != nil {
		t.Fatalf("fork: %v", err)
	}
	if _, err := p.SendMessage("source moves on", "src"); err != nil { // parent1 → parent2
		t.Fatal(err)
	}
	if _, err := p.SendMessage("what if", "dst"); err != nil {
		t.Fatal(err)
	}

	bodies := fake.bodies()
	if len(bodies) != 3 {
		t.Fatalf("bodies = %d, want 3", len(bodies))
	}
	src2, fork1 := bodies[1], bodies[2]
	if !strings.Contains(src2, `"parent_id":"`+fixtureParent1+`"`) {
		t.Fatalf("source turn 2 did not continue from parent1:\n%.300s", src2)
	}
	// The source has moved to parent2, but the fork continues the SAME chat
	// from the fork point.
	if !strings.Contains(fork1, `"chat_id":"`+fixtureChat+`"`) || !strings.Contains(fork1, `"parent_id":"`+fixtureParent1+`"`) {
		t.Fatalf("forked turn must send chat_id + the fork-point parent_id:\n%.300s", fork1)
	}
	if st, _ := p.convs.Get("src"); st.parentID != fixtureParent2 || st.branched {
		t.Fatalf("source state = %+v, want parent2 and unbranched", st)
	}
	if st, _ := p.convs.Get("dst"); st.branched {
		t.Fatal("fork still marked branched after a completed turn")
	}

	if err := p.Fork("missing", "x"); !errors.Is(err, providers.ErrForkUnknownSession) {
		t.Fatalf("unknown source: %v", err)
	}
	if err := p.Fork("src", "dst"); !errors.Is(err, providers.ErrForkSessionExists) {
		t.Fatalf("existing destination: %v", err)
	}
}

// TestForkFirstTurnDoesNotSelfHeal: a dead pointer on a plain thread retries
// on a fresh chat; a fork's first turn must fail instead of silently dropping
// the inherited context.
func TestForkFirstTurnDoesNotSelfHeal(t *testing.T) {
	fake := &fakeKimi{}
	srv := newFakeKimiServer(t, fake)
	defer srv.Close()
	p := newForkProvider(t, srv.URL)

	p.convs.Set("src", convRef{chatID: "poison", parentID: "stale"})
	if err := p.Fork("src", "dst"); err != nil {
		t.Fatal(err)
	}
	_, err := p.SendMessage("what if", "dst")
	if err == nil || !strings.Contains(err.Error(), "forked session") {
		t.Fatalf("err = %v, want a loud forked-session failure", err)
	}
	for _, b := range fake.bodies() {
		if !strings.Contains(b, `"chat_id":"poison"`) {
			t.Fatalf("fork retried on a fresh chat:\n%.300s", b)
		}
	}
	// A plain thread on the same dead pointer still self-heals.
	if _, err := p.SendMessage("plain", "src"); err != nil {
		t.Fatalf("plain thread self-heal: %v", err)
	}
}
