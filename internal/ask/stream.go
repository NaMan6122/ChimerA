package ask

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// errProvider marks a failure the gateway reported while the turn was running:
// the gateway was reached, the provider was not able to answer. Exit code 1.
type errProvider struct{ msg string }

func (e *errProvider) Error() string { return e.msg }

func providerErr(format string, a ...any) error { return &errProvider{fmt.Sprintf(format, a...)} }

type chunk struct {
	Model   string `json:"model"`
	Choices []struct {
		Delta struct {
			Content string `json:"content"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Error *apiError `json:"error"`
}

// apiError accepts both OpenAI's {"error":{"message":…}} and the bare
// {"error":"…"} some middleware writes.
type apiError struct {
	Type    string
	Message string
}

func (e *apiError) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		e.Message = s
		return nil
	}
	var o struct {
		Type    string `json:"type"`
		Code    any    `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(b, &o); err != nil {
		return err
	}
	e.Type, e.Message = o.Type, o.Message
	return nil
}

// readStream copies the answer from an SSE body to out and returns the model
// the gateway reported.
//
// The gateway commits HTTP 200 and the SSE headers before the provider has
// answered, so a provider failure cannot change the status code. It arrives
// instead as one chunk whose delta reads "Error: …" and which carries
// finish_reason in the same chunk — a real answer never does, its finish
// chunk is empty — and the stream then closes without the [DONE] terminator.
// Both signals are checked: the chunk is never printed as if it were the
// answer, and a stream that stops short of [DONE] is a failure even if what
// arrived looked fine.
//
// raw, when non-nil, receives every data payload verbatim, one per line
// (--json with --stream: NDJSON of chunks).
func readStream(body io.Reader, out *escapeFilter, raw io.Writer) (model string, err error) {
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	done := false
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if !strings.HasPrefix(line, "data:") {
			continue // event:, id:, comments, blank separators
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			done = true
			break
		}
		var c chunk
		if err := json.Unmarshal([]byte(data), &c); err != nil {
			return model, providerErr("malformed stream chunk: %v", err)
		}
		if c.Error != nil {
			return model, providerErr("%s", describeAPIError(c.Error))
		}
		if c.Model != "" {
			model = c.Model
		}
		for _, ch := range c.Choices {
			content := ch.Delta.Content
			if ch.FinishReason != "" && strings.HasPrefix(strings.TrimSpace(content), "Error:") {
				return model, providerErr("%s", strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(content), "Error:")))
			}
			if raw == nil && content != "" {
				if err := out.Write(content); err != nil {
					return model, err
				}
			}
		}
		if raw != nil {
			if _, err := fmt.Fprintln(raw, data); err != nil {
				return model, err
			}
		}
	}
	if err := sc.Err(); err != nil {
		return model, providerErr("stream interrupted: %v", err)
	}
	if !done {
		return model, providerErr("stream ended without [DONE]: the provider failed mid-turn")
	}
	return model, nil
}

func describeAPIError(e *apiError) string {
	switch {
	case e.Type != "" && e.Message != "":
		return e.Type + ": " + e.Message
	case e.Message != "":
		return e.Message
	case e.Type != "":
		return e.Type
	}
	return "unknown error"
}

// escapeFilter removes the <escape>…</escape> markers chatgpt.com wraps fenced
// blocks in (a transport artifact, not content — chimera-spin strips them the
// same way). Streaming splits text every 20 runes, so a marker can straddle
// two chunks: any tail that could still grow into one is held back until the
// next write or Flush.
type escapeFilter struct {
	w       io.Writer
	pending string
	last    byte
	wrote   bool
}

var escapeTags = [...]string{"<escape>", "</escape>"}

func (f *escapeFilter) Write(s string) error {
	buf := f.pending + s
	for _, t := range escapeTags {
		buf = strings.ReplaceAll(buf, t, "")
	}
	hold := 0
	for k := min(len(buf), len("</escape>")-1); k > 0; k-- {
		suf := buf[len(buf)-k:]
		if strings.HasPrefix(escapeTags[0], suf) || strings.HasPrefix(escapeTags[1], suf) {
			hold = k
			break
		}
	}
	f.pending = buf[len(buf)-hold:]
	return f.emit(buf[:len(buf)-hold])
}

// Flush writes whatever was held back; at end of stream it cannot be a tag.
func (f *escapeFilter) Flush() error {
	p := f.pending
	f.pending = ""
	return f.emit(p)
}

func (f *escapeFilter) emit(s string) error {
	if s == "" {
		return nil
	}
	if _, err := io.WriteString(f.w, s); err != nil {
		return err
	}
	f.wrote = true
	f.last = s[len(s)-1]
	return nil
}

// EndLine terminates the answer with a newline when it did not bring one, so
// `chimera ask … > file` and shell prompts both come out clean.
func (f *escapeFilter) EndLine() error {
	if f.wrote && f.last != '\n' {
		_, err := io.WriteString(f.w, "\n")
		return err
	}
	return nil
}

var errNoChoices = errors.New("gateway returned no choices")
