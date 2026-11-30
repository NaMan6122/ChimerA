// chimera-ask is the one-shot, pipe-friendly client for a Chimera gateway:
//
//	git diff | chimera-ask "review this"
//	chimera-ask -s review-42 "and the tests?"
//
// It is the same code as `chimera ask`, built on its own so it stays
// stdlib-only and small (no Chromium driver, no TUI): the binary to copy into
// a container, a CI runner or a machine that only needs to ask.
package main

import (
	"os"

	"github.com/chimera/chimera/internal/ask"
)

// version is stamped at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	os.Exit(ask.Main("chimera-ask", version, os.Args[1:]))
}
