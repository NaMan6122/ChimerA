package providers

import (
	"errors"
	"fmt"
)

// Forker is optionally implemented by transports whose upstream conversation
// is a tree addressed by a parent pointer (ChatGPT conversation_id +
// parent_message_id, DeepSeek chat session + parent id, Kimi chat_id +
// parent_id, ...). Fork makes dstThread a branch of srcThread: both point at
// the SAME upstream conversation and the SAME parent message, so the next turn
// on either thread hangs a new sibling off that parent. Nothing is re-sent —
// the vendor already holds the shared context.
//
// Contract for implementations:
//
//   - Fork is a pure in-memory pointer copy; it never calls the vendor.
//   - It must be safe to call concurrently with SendMessage on srcThread. The
//     copy is atomic (webapi.ConvStore.Fork), so a fork taken while a source
//     turn is in flight branches from the last COMPLETED turn of srcThread.
//   - srcThread's own state is never modified.
//   - Unknown srcThread → ErrForkUnknownSession; existing dstThread →
//     ErrForkSessionExists (a fork never clobbers a live conversation).
//   - A transport that continues by a linear conversation id only (GLM), or
//     whose context is not server-side at all, returns ErrForkUnsupported.
//   - Turns on forks of one conversation must not run concurrently against
//     the vendor. The gateway already guarantees this: every caller (HTTP
//     API, MCP) holds the per-provider mutex around SendMessage, so siblings
//     are created one after another — the same shape as the vendor UI's own
//     "edit message" branching, never a race for one parent.
//   - A forked thread's FIRST turn must not self-heal onto a fresh upstream
//     conversation: that would silently drop the inherited context, which is
//     the whole point of the fork. It fails loudly instead; later turns use
//     the transport's normal self-heal.
//   - Transports must never delete an upstream conversation that a sibling
//     thread may still reference.
type Forker interface {
	Fork(srcThread, dstThread string) error
}

var (
	// ErrForkUnsupported: the transport cannot branch an upstream conversation.
	ErrForkUnsupported = errors.New("fork unsupported")
	// ErrForkUnknownSession: the source thread has no upstream conversation
	// (never used, evicted, or cleared by a refresh).
	ErrForkUnknownSession = errors.New("fork source session not found")
	// ErrForkSessionExists: the destination thread already maps to a
	// conversation.
	ErrForkSessionExists = errors.New("fork destination session already exists")
)

// Fork branches srcThread into dstThread on p, or returns ErrForkUnsupported
// when the transport has no Forker implementation (DOM transports, Grok).
func Fork(p Provider, srcThread, dstThread string) error {
	if p == nil {
		return ErrForkUnsupported
	}
	if srcThread == "" || dstThread == "" {
		return fmt.Errorf("fork: source and destination thread ids are required")
	}
	if srcThread == dstThread {
		return fmt.Errorf("%w: destination equals source", ErrForkSessionExists)
	}
	f, ok := p.(Forker)
	if !ok {
		return fmt.Errorf("%w: the %s transport has no upstream branch point", ErrForkUnsupported, p.Name())
	}
	return f.Fork(srcThread, dstThread)
}

// Fork delegates to the primary transport: the secondary (DOM) keeps no
// thread → conversation table to branch. A fork that later falls back to the
// secondary starts that transport fresh, exactly like any other session.
func (f *Fallback) Fork(srcThread, dstThread string) error {
	return Fork(f.Primary, srcThread, dstThread)
}

var _ Forker = (*Fallback)(nil)
