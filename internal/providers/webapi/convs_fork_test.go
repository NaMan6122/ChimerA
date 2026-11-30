package webapi

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/chimera/chimera/internal/providers"
)

func TestConvStoreFork(t *testing.T) {
	type ref struct {
		conv, parent string
		branched     bool
	}
	var st ConvStore[ref]
	st.Set("src", ref{conv: "c1", parent: "m1"})
	st.Set("taken", ref{conv: "c9"})

	mark := func(r ref) ref { r.branched = true; return r }
	if err := st.Fork("nope", "dst", mark); !errors.Is(err, providers.ErrForkUnknownSession) {
		t.Fatalf("unknown src: %v", err)
	}
	if err := st.Fork("src", "taken", mark); !errors.Is(err, providers.ErrForkSessionExists) {
		t.Fatalf("existing dst: %v", err)
	}
	if v, _ := st.Get("taken"); v.conv != "c9" {
		t.Fatalf("existing dst clobbered: %+v", v)
	}
	if err := st.Fork("src", "dst", mark); err != nil {
		t.Fatalf("fork: %v", err)
	}
	if v, _ := st.Get("dst"); v != (ref{conv: "c1", parent: "m1", branched: true}) {
		t.Fatalf("dst = %+v", v)
	}
	if v, _ := st.Get("src"); v.branched {
		t.Fatal("fork mutated the source")
	}
	// Independence: the source advancing does not move the branch.
	st.Set("src", ref{conv: "c1", parent: "m2"})
	if v, _ := st.Get("dst"); v.parent != "m1" {
		t.Fatalf("branch followed the source: %+v", v)
	}
	// Zero-value store: unknown, not a panic.
	var empty ConvStore[ref]
	if err := empty.Fork("a", "b", nil); !errors.Is(err, providers.ErrForkUnknownSession) {
		t.Fatalf("empty store: %v", err)
	}
}

func TestConvStoreForkRespectsCapacity(t *testing.T) {
	st := NewConvStore[string](2)
	st.Set("a", "1")
	st.Set("b", "2")
	if err := st.Fork("b", "c", nil); err != nil {
		t.Fatal(err)
	}
	if st.Len() != 2 {
		t.Fatalf("Len = %d, want 2", st.Len())
	}
	if _, ok := st.Get("a"); ok {
		t.Fatal("oldest entry should be evicted by the fork insert")
	}
	if v, ok := st.Get("c"); !ok || v != "2" {
		t.Fatalf("c = (%q, %v)", v, ok)
	}
}

// TestConvStoreForkConcurrentWithSet runs forks against a source that is
// being advanced, under -race: every fork must observe a whole value.
func TestConvStoreForkConcurrentWithSet(t *testing.T) {
	var st ConvStore[[2]string]
	st.Set("src", [2]string{"c1", "m0"})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 1; i <= 200; i++ {
			st.Set("src", [2]string{"c1", fmt.Sprintf("m%d", i)})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			if err := st.Fork("src", fmt.Sprintf("f%d", i), nil); err != nil {
				t.Errorf("fork %d: %v", i, err)
			}
		}
	}()
	wg.Wait()
	for i := 0; i < 200; i++ {
		if v, ok := st.Get(fmt.Sprintf("f%d", i)); !ok || v[0] != "c1" {
			t.Fatalf("f%d = %v", i, v)
		}
	}
}
