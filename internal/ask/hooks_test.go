package ask

import (
	"bytes"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The example git hooks promise to fail open. These tests run them for real —
// a throwaway repository, the chimera-ask binary built from this tree, and the
// fake gateway — so "the commit proceeds untouched when the gateway is down"
// is checked rather than asserted in a comment.

func buildAskBinary(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("builds a binary")
	}
	for _, tool := range []string{"git", "sh", "go"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available", tool)
		}
	}
	bin := t.TempDir()
	cmd := exec.Command("go", "build", "-o", filepath.Join(bin, "chimera-ask"), "../../cmd/chimera-ask")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build chimera-ask: %v\n%s", err, out)
	}
	return bin
}

type repo struct {
	t   *testing.T
	dir string
	env []string
}

func newRepo(t *testing.T, bin, baseURL string) *repo {
	t.Helper()
	r := &repo{t: t, dir: t.TempDir()}
	r.env = []string{
		"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"CHIMERA_ASK_STATE=" + filepath.Join(t.TempDir(), "s.json"),
		"CHIMERA_BASE_URL=" + baseURL,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
	}
	r.git("init", "-q")
	r.write("a.txt", "one\n")
	r.git("add", "a.txt")
	r.git("commit", "-q", "-m", "init")
	return r
}

func (r *repo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Env = r.dir, r.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *repo) write(name, content string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.dir, name), []byte(content), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

// hook runs examples/hooks/<name> in the repo and returns exit code and stderr.
func (r *repo) hook(name, stdin string, extraEnv []string, args ...string) (int, string) {
	r.t.Helper()
	path, _ := filepath.Abs(filepath.Join("..", "..", "examples", "hooks", name))
	cmd := exec.Command("sh", append([]string{path}, args...)...)
	cmd.Dir, cmd.Env = r.dir, append(append([]string{}, r.env...), extraEnv...)
	cmd.Stdin = strings.NewReader(stdin)
	var errb bytes.Buffer
	cmd.Stderr = &errb
	err := cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode(), errb.String()
	} else if err != nil {
		r.t.Fatal(err)
	}
	return 0, errb.String()
}

func TestPrepareCommitMsgHook(t *testing.T) {
	bin := buildAskBinary(t)
	g := newFake(t, "deepseek", jsonAnswer("```\nAdd a second line to a.txt\n\nIt was lonely.\n```"))

	r := newRepo(t, bin, g.base())
	r.write("a.txt", "one\ntwo\n")
	r.git("add", "a.txt")
	msg := filepath.Join(r.dir, ".git", "COMMIT_EDITMSG")
	template := "\n# Please enter the commit message for your changes.\n"
	_ = os.WriteFile(msg, []byte(template), 0o644)

	if code, errOut := r.hook("prepare-commit-msg", "", nil, msg); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	got, _ := os.ReadFile(msg)
	if !strings.HasPrefix(string(got), "Add a second line to a.txt\n\nIt was lonely.\n") || strings.Contains(string(got), "```") {
		t.Fatalf("message file:\n%s", got)
	}
	if !strings.HasSuffix(string(got), template) {
		t.Fatalf("git's template was not kept:\n%s", got)
	}
	if c := g.requests()[0].body.Messages[0].Content; !strings.Contains(c, "+two") {
		t.Fatalf("staged diff not sent: %q", c)
	}

	// -m / --amend / merges: hands off, no request.
	_ = os.WriteFile(msg, []byte("mine\n"), 0o644)
	r.hook("prepare-commit-msg", "", nil, msg, "message")
	if got, _ := os.ReadFile(msg); string(got) != "mine\n" || len(g.requests()) != 1 {
		t.Fatalf("hook touched a -m commit: %q (%d requests)", got, len(g.requests()))
	}
}

func TestPrepareCommitMsgHookFailsOpen(t *testing.T) {
	bin := buildAskBinary(t)
	for name, base := range map[string]string{
		"gateway down": deadTarget(t),
		"provider error": newFake(t, "deepseek", func(w http.ResponseWriter, _ chatRequest, _ int) {
			w.WriteHeader(500)
		}).base(),
	} {
		t.Run(name, func(t *testing.T) {
			r := newRepo(t, bin, base)
			r.write("a.txt", "changed\n")
			r.git("add", "a.txt")
			msg := filepath.Join(r.dir, ".git", "COMMIT_EDITMSG")
			_ = os.WriteFile(msg, []byte("# template\n"), 0o644)
			start := time.Now()
			code, _ := r.hook("prepare-commit-msg", "", nil, msg)
			if code != 0 {
				t.Fatalf("exit %d: the commit would be aborted", code)
			}
			if got, _ := os.ReadFile(msg); string(got) != "# template\n" {
				t.Fatalf("message file changed: %q", got)
			}
			if d := time.Since(start); d > 10*time.Second {
				t.Fatalf("took %s to fail open", d)
			}
		})
	}
}

func TestPrePushHookIsAdvisory(t *testing.T) {
	bin := buildAskBinary(t)
	g := newFake(t, "deepseek", jsonAnswer("VERDICT: CONCERNS\n- two is not tested"))
	r := newRepo(t, bin, g.base())
	base := r.git("rev-parse", "HEAD")
	r.write("a.txt", "one\ntwo\n")
	r.git("commit", "-qam", "two")
	head := r.git("rev-parse", "HEAD")
	refs := "refs/heads/main " + head + " refs/heads/main " + base + "\n"

	code, errOut := r.hook("pre-push", refs, nil, "origin", "url")
	if code != 0 || !strings.Contains(errOut, "two is not tested") {
		t.Fatalf("advisory: exit %d stderr %q", code, errOut)
	}
	if code, _ := r.hook("pre-push", refs, []string{"CHIMERA_PREPUSH_STRICT=1"}, "origin", "url"); code != 1 {
		t.Fatalf("strict + CONCERNS: exit %d, want 1", code)
	}
	// The branch keeps one reviewer conversation across pushes.
	if reqs := g.requests(); reqs[0].session != reqs[1].session {
		t.Fatalf("pushes of one branch used different sessions: %q %q", reqs[0].session, reqs[1].session)
	}

	down := newRepo(t, bin, deadTarget(t))
	dbase := down.git("rev-parse", "HEAD")
	down.write("a.txt", "one\ntwo\n")
	down.git("commit", "-qam", "two")
	drefs := "refs/heads/main " + down.git("rev-parse", "HEAD") + " refs/heads/main " + dbase + "\n"
	if code, _ := down.hook("pre-push", drefs, []string{"CHIMERA_PREPUSH_STRICT=1"}, "origin", "url"); code != 0 {
		t.Fatalf("gateway down blocked the push: exit %d", code)
	}
}
