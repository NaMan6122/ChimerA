package glmweb

import (
	"errors"
	"testing"

	"github.com/chimera/chimera/internal/config"
	"github.com/chimera/chimera/internal/providers"
)

// GLM continues by conversation_id only: there is no parent pointer to branch
// at, and its self-heal deletes replaced conversations, so a shared id would
// let one thread destroy another's context. Fork must refuse.
func TestForkUnsupported(t *testing.T) {
	p := New(&config.Config{LogDir: t.TempDir(), LogLevel: "error"})
	p.convs.Set("src", "conv-1")
	err := providers.Fork(p, "src", "dst")
	if !errors.Is(err, providers.ErrForkUnsupported) {
		t.Fatalf("err = %v, want ErrForkUnsupported", err)
	}
	if _, ok := p.convs.Get("dst"); ok {
		t.Fatal("unsupported fork still created a thread")
	}
}
