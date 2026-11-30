package providers

import (
	"errors"
	"testing"
)

// forkingProvider is a fakeProvider that records Fork calls.
type forkingProvider struct {
	fakeProvider
	forks [][2]string
	err   error
}

func (f *forkingProvider) Fork(src, dst string) error {
	f.forks = append(f.forks, [2]string{src, dst})
	return f.err
}

func TestForkWithoutForkerIsUnsupported(t *testing.T) {
	err := Fork(&fakeProvider{name: "claude"}, "a", "b")
	if !errors.Is(err, ErrForkUnsupported) {
		t.Fatalf("err = %v, want ErrForkUnsupported", err)
	}
	if !errors.Is(Fork(nil, "a", "b"), ErrForkUnsupported) {
		t.Fatal("nil provider must be unsupported")
	}
}

func TestForkValidatesIDs(t *testing.T) {
	p := &forkingProvider{fakeProvider: fakeProvider{name: "chatgpt"}}
	if err := Fork(p, "", "b"); err == nil {
		t.Fatal("empty source accepted")
	}
	if err := Fork(p, "a", "a"); !errors.Is(err, ErrForkSessionExists) {
		t.Fatalf("same id: %v", err)
	}
	if len(p.forks) != 0 {
		t.Fatalf("invalid ids reached the transport: %v", p.forks)
	}
	if err := Fork(p, "a", "b"); err != nil || len(p.forks) != 1 {
		t.Fatalf("valid fork: err=%v forks=%v", err, p.forks)
	}
}

func TestFallbackForkDelegatesToPrimary(t *testing.T) {
	primary := &forkingProvider{fakeProvider: fakeProvider{name: "chatgpt"}}
	fb := NewFallback(primary, &fakeProvider{name: "chatgpt"}, nil, nil)
	if err := Fork(fb, "a", "b"); err != nil {
		t.Fatal(err)
	}
	if len(primary.forks) != 1 || primary.forks[0] != [2]string{"a", "b"} {
		t.Fatalf("primary forks = %v", primary.forks)
	}

	// A non-forking primary makes the wrapper unsupported too.
	fb2 := NewFallback(&fakeProvider{name: "qwen"}, &fakeProvider{name: "qwen"}, nil, nil)
	if err := Fork(fb2, "a", "b"); !errors.Is(err, ErrForkUnsupported) {
		t.Fatalf("err = %v", err)
	}
}
