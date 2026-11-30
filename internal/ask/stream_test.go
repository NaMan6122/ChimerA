package ask

import (
	"bytes"
	"io"
	"strings"
	"testing"
	"time"
)

func TestSilentStdinIsExplainedNotDropped(t *testing.T) {
	saved := stdinHintAfter
	stdinHintAfter = 20 * time.Millisecond
	t.Cleanup(func() { stdinHintAfter = saved })

	pr, pw := io.Pipe()
	go func() {
		time.Sleep(80 * time.Millisecond) // a slow producer, past the hint
		_, _ = pw.Write([]byte("late context"))
		_ = pw.Close()
	}()
	var errb bytes.Buffer
	raw, err := readStdin(pr, &errb, "chimera ask")
	if err != nil || string(raw) != "late context" {
		t.Fatalf("raw %q err %v", raw, err)
	}
	if !strings.Contains(errb.String(), "--no-stdin") {
		t.Fatalf("no hint on stderr: %q", errb.String())
	}
}

func TestEscapeFilterAcrossChunkBoundaries(t *testing.T) {
	cases := [][]string{
		{"a<escape>b</escape>c"},
		{"a<", "escape>b<", "/esc", "ape>c"},
		{"a", "<", "e", "s", "c", "a", "p", "e", ">", "b", "</escape>", "c"},
	}
	for _, parts := range cases {
		var buf bytes.Buffer
		f := &escapeFilter{w: &buf}
		for _, p := range parts {
			if err := f.Write(p); err != nil {
				t.Fatal(err)
			}
		}
		_ = f.Flush()
		if buf.String() != "abc" {
			t.Errorf("%q -> %q, want abc", parts, buf.String())
		}
	}
	// A lone "<" that never becomes a tag is released at the end.
	var buf bytes.Buffer
	f := &escapeFilter{w: &buf}
	_ = f.Write("x <")
	_ = f.Flush()
	_ = f.EndLine()
	if buf.String() != "x <\n" {
		t.Fatalf("got %q", buf.String())
	}
}

func TestSlugAndSessionID(t *testing.T) {
	id := NewSessionID("PR #42 / review")
	if len(id) < len("ask-PR-42---review-") || id[:4] != "ask-" {
		t.Fatalf("id = %q", id)
	}
	for _, r := range id {
		if r == ' ' || r == '#' || r == '/' {
			t.Fatalf("id %q has a character unsafe in a header", id)
		}
	}
	if NewSessionID("x") == NewSessionID("x") {
		t.Fatal("two ids for the same name collided")
	}
}
