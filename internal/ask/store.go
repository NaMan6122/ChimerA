package ask

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Record is one remembered conversation: the id the gateway knows it by and
// where it lives. The transcript itself is never stored here — the provider
// holds it upstream, which is the point.
type Record struct {
	ID      string    `json:"id"`
	BaseURL string    `json:"base_url,omitempty"`
	Model   string    `json:"model,omitempty"`
	Turns   int       `json:"turns"`
	Created time.Time `json:"created"`
	Used    time.Time `json:"used"`
}

// Store is the whole state file: named sessions, the last anonymous one (so
// `-c` can follow up an unnamed ask), and which of them was used last.
type Store struct {
	Sessions map[string]*Record `json:"sessions"`
	Anon     *Record            `json:"anon,omitempty"`
	Last     string             `json:"last,omitempty"` // name, or "" for Anon

	path string
}

// StatePath resolves where named sessions are remembered. It is a small JSON
// file of ids — no secrets, no transcripts — kept apart from auth_data.
func StatePath(getenv func(string) string) string {
	if v := strings.TrimSpace(getenv("CHIMERA_ASK_STATE")); v != "" {
		return v
	}
	if v := strings.TrimSpace(getenv("CHIMERA_HOME")); v != "" {
		return filepath.Join(v, "ask-sessions.json")
	}
	if v := strings.TrimSpace(getenv("XDG_STATE_HOME")); v != "" {
		return filepath.Join(v, "chimera", "ask-sessions.json")
	}
	home := getenv("HOME")
	if home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			home = h
		}
	}
	if home == "" {
		return ".chimera-ask-sessions.json"
	}
	return filepath.Join(home, ".local", "state", "chimera", "ask-sessions.json")
}

// LoadStore reads the state file. A missing file is an empty store; a corrupt
// one is reported, because silently starting over would orphan every named
// conversation without saying so.
func LoadStore(path string) (*Store, error) {
	s := &Store{Sessions: map[string]*Record{}, path: path}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(raw, s); err != nil {
		return &Store{Sessions: map[string]*Record{}, path: path}, err
	}
	if s.Sessions == nil {
		s.Sessions = map[string]*Record{}
	}
	s.path = path
	return s, nil
}

// Save writes atomically (temp file + rename), so two hooks racing never leave
// a half-written file behind; the later writer wins.
func (s *Store) Save() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".ask-sessions-*.json")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), s.path)
}

// NewSessionID mints an id for a conversation. The random suffix matters: a
// gateway is often shared, and two people who both say `-s review` must not
// land in one upstream conversation.
func NewSessionID(name string) string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand does not fail on supported platforms; a clock suffix is
		// still unique enough for one user's state file.
		return "ask-" + slug(name) + "-" + time.Now().Format("150405.000000000")
	}
	if s := slug(name); s != "" {
		return "ask-" + s + "-" + hex.EncodeToString(b[:])
	}
	return "ask-" + hex.EncodeToString(b[:])
}

// slug keeps a session name readable inside a header value.
func slug(name string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
		if b.Len() >= 40 {
			break
		}
	}
	return strings.Trim(b.String(), "-")
}
