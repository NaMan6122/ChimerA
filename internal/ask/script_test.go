package ask

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The POSIX client (scripts/chimera.sh) lives beside the Go one and promises
// the same core: one user message per turn, a stable X-Session-Id per name,
// answer on stdout, exit codes 0/1/2/3. These tests hold it to that against the
// same fake gateway, once with jq and once on the sed/awk fallback.

func runScript(t *testing.T, env []string, stdin string, args ...string) (int, string, string) {
	t.Helper()
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "chimera.sh"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", append([]string{script}, args...)...)
	cmd.Env = env
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err = cmd.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0, out.String(), errb.String()
	case errors.As(err, &ee):
		return ee.ExitCode(), out.String(), errb.String()
	}
	t.Fatalf("run %s: %v", script, err)
	return -1, "", ""
}

func TestShellClient(t *testing.T) {
	for _, sh := range []string{"sh", "curl"} {
		if _, err := exec.LookPath(sh); err != nil {
			t.Skipf("%s not available", sh)
		}
	}
	modes := map[string]string{"awk-fallback": "1"}
	if _, err := exec.LookPath("jq"); err == nil {
		modes["jq"] = ""
	}
	// Go's encoder escapes <, > and & as <… — the fallback decoder must undo it.
	answer := "line one\n\"quoted\" <b>&</b> é ✓ \\ tab\there"
	for mode, noJQ := range modes {
		t.Run(mode, func(t *testing.T) {
			g := newFake(t, "deepseek", jsonAnswer(answer))
			env := []string{
				"PATH=" + os.Getenv("PATH"),
				"HOME=" + t.TempDir(),
				"XDG_STATE_HOME=" + t.TempDir(),
				"CHIMERA_BASE_URL=" + g.URL, // bare origin: the script adds /v1
				"CHIMERA_TOKEN=tok",
				"CHIMERA_NO_JQ=" + noJQ,
			}

			code, out, errOut := runScript(t, env, "ctx \"line\"\n\ttabbed\n", "-s", "pr 7", "review this")
			if code != 0 {
				t.Fatalf("exit %d stderr %q", code, errOut)
			}
			if out != answer+"\n" {
				t.Fatalf("stdout = %q, want %q", out, answer+"\n")
			}
			code, _, errOut = runScript(t, env, "", "--no-stdin", "-s", "pr 7", "and the tests?")
			if code != 0 {
				t.Fatalf("turn 2 exit %d stderr %q", code, errOut)
			}
			reqs := g.requests()
			if len(reqs) != 2 || reqs[0].session == "" || reqs[0].session != reqs[1].session {
				t.Fatalf("sessions not pinned: %+v", reqs)
			}
			if reqs[0].auth != "Bearer tok" {
				t.Errorf("auth = %q", reqs[0].auth)
			}
			if c := reqs[0].body.Messages[0].Content; c != "```\nctx \"line\"\n\ttabbed\n\n```\n\nreview this" {
				t.Errorf("turn 1 content = %q", c)
			}
			if m := reqs[1].body.Messages; len(m) != 1 || m[0].Content != "and the tests?" {
				t.Fatalf("turn 2 messages = %+v, want only the new one", m)
			}

			code, _, _ = runScript(t, env, "", "--no-stdin", "-n", "-s", "pr 7", "fresh")
			if code != 0 || g.requests()[2].session == reqs[0].session {
				t.Fatalf("-n did not start a new conversation (exit %d)", code)
			}
			if code, _, _ := runScript(t, env, "", "--no-stdin"); code != 2 {
				t.Fatalf("no prompt: exit %d, want 2", code)
			}
		})
	}

	t.Run("errors", func(t *testing.T) {
		g := newFake(t, "deepseek", func(w http.ResponseWriter, _ chatRequest, _ int) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(500)
			_, _ = w.Write([]byte(`{"error":{"type":"provider_error","message":"provider error: boom"}}`))
		})
		env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "CHIMERA_BASE_URL=" + g.base(), "CHIMERA_NO_JQ=1"}
		code, out, errOut := runScript(t, env, "", "--no-stdin", "hi")
		if code != 1 || out != "" || !strings.Contains(errOut, "boom") {
			t.Fatalf("500: exit %d stdout %q stderr %q", code, out, errOut)
		}
		env[2] = "CHIMERA_BASE_URL=" + deadTarget(t)
		if code, _, errOut := runScript(t, env, "", "--no-stdin", "hi"); code != 3 {
			t.Fatalf("dead gateway: exit %d stderr %q", code, errOut)
		}
	})
}
