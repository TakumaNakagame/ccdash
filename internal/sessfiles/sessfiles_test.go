package sessfiles

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

type fixture struct {
	t          *testing.T
	dir        string // holds everything
	transcript string
}

func newFixture(t *testing.T) *fixture {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{t: t, dir: dir, transcript: filepath.Join(dir, "s1.jsonl")}
}

func (f *fixture) write(p string, age time.Duration) string {
	f.t.Helper()
	p = filepath.Join(f.dir, p)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("x\n"), 0o644); err != nil {
		f.t.Fatal(err)
	}
	at := time.Now().Add(-age)
	_ = os.Chtimes(p, at, at)
	return p
}

// tool appends one tool call to the transcript.
func (f *fixture) tool(cwd, name string, input map[string]string) {
	f.t.Helper()
	b, _ := json.Marshal(map[string]any{"type": "assistant", "cwd": cwd, "timestamp": time.Now().Add(-time.Hour).UTC(),
		"message": map[string]any{"content": []any{map[string]any{"type": "tool_use", "name": name, "input": input}}}})
	h, err := os.OpenFile(f.transcript, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		f.t.Fatal(err)
	}
	defer h.Close()
	_, _ = h.Write(append(b, '\n'))
}

func (f *fixture) open(cwd string) *Index {
	f.t.Helper()
	x, err := Open(context.Background(), cwd, f.transcript)
	if err != nil {
		f.t.Fatal(err)
	}
	return x
}

func (f *fixture) git(dir string, args ...string) {
	f.t.Helper()
	c := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)...)
	c.Dir = dir
	if out, err := c.CombinedOutput(); err != nil {
		f.t.Fatalf("git %v: %v %s", args, err, out)
	}
}

func want(t *testing.T, x *Index, ref, path string, line int, dir bool, more ...string) {
	t.Helper()
	r, ok := x.Resolve(ref)
	if path == "" {
		if ok {
			t.Errorf("%s = %+v, want text", ref, r)
		}
		return
	}
	if !ok || r.Path != path || r.Line != line || r.Dir != dir || !reflect.DeepEqual(r.More, more) {
		t.Errorf("%s = %+v %v, want %s:%d dir=%v more=%v", ref, r, ok, path, line, dir, more)
	}
}

// TestHeredocFiles is the case this package was written for: a session in
// a project's folder makes a folder of documents with Bash and names them
// bare, in Japanese.
func TestHeredocFiles(t *testing.T) {
	f := newFixture(t)
	p := filepath.Join(f.dir, "proj")
	f.write("proj/other/README.md", 48*time.Hour)
	f.tool(p, "Bash", map[string]string{"command": "cat other/README.md; mkdir -p " + p + "/local-llm && cd " + p + "/local-llm\ncat > 01-決裁資料.md <<'E'\nsee inside.md\nE\ncat > 構成図.svg <<E\n<svg/>\nE"})
	f.write("proj/local-llm/01-決裁資料.md", time.Minute)
	f.write("proj/local-llm/構成図.svg", 0)
	f.write("proj/inside.md", 0) // only named in a document's text
	f.write("proj/local-llm/.env", 0)
	x := f.open(p)
	want(t, x, "01-決裁資料.md", "local-llm/01-決裁資料.md", 0, false)
	want(t, x, "構成図.svg", "local-llm/構成図.svg", 0, false)
	want(t, x, p+"/local-llm/", "local-llm", 0, true)
	want(t, x, "local-llm/", "local-llm", 0, true)
	want(t, x, p, ".", 0, true)
	want(t, x, "other/README.md:12", "other/README.md", 12, false)
	want(t, x, "other/README.md:3-9", "other/README.md", 3, false)
	want(t, x, "local-llm/.env", "", 0, false)
	want(t, x, "/etc/hosts", "", 0, false)
	want(t, x, "v1.6.0", "", 0, false)
	want(t, x, "../s1.jsonl", "", 0, false)
	var got []string
	for _, e := range x.Files() {
		got = append(got, e.Path)
	}
	// Newest first; the file it only read is older than the session.
	if w := []string{"local-llm/構成図.svg", "local-llm/01-決裁資料.md"}; !reflect.DeepEqual(got, w) {
		t.Errorf("files = %v, want %v", got, w)
	}
}

// TestOutside: outside the cwd only a file written with Write / Edit is
// shown — not its neighbours, not a secret, not one named in a command,
// not a link put in its place.
func TestOutside(t *testing.T) {
	f := newFixture(t)
	p := filepath.Join(f.dir, "proj")
	_ = os.MkdirAll(p, 0o755)
	note, side := f.write("notes/a.md", 0), f.write("notes/b.md", 0)
	ssh, link := f.write("h/.ssh/config", 0), filepath.Join(f.dir, "notes/link.md")
	_ = os.Symlink(side, link)
	for _, w := range []string{note, ssh, link} {
		f.tool(p, "Write", map[string]string{"file_path": w})
	}
	f.tool(p, "Bash", map[string]string{"command": "echo x > " + side})
	x := f.open(p)
	want(t, x, note, note, 0, false)
	want(t, x, "a.md", note, 0, false)
	want(t, x, side, "", 0, false)
	want(t, x, "b.md", "", 0, false)
	want(t, x, ssh, "", 0, false)
	want(t, x, link, "", 0, false)
	want(t, x, filepath.Dir(note), "", 0, true)
	at, err := x.Place(note)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := at.Root.Read(at.Rel, at.One); err != nil || string(got.Data) != "x\n" {
		t.Errorf("read = %q %v", got.Data, err)
	}
	if len(x.Files()) != 1 {
		t.Errorf("files = %+v", x.Files())
	}
}

// TestWorktrees: a file in another worktree of the same repository opens;
// a "worktree" that doesn't point back at the repository is no root.
func TestWorktrees(t *testing.T) {
	f := newFixture(t)
	repo, wt := filepath.Join(f.dir, "repo"), filepath.Join(f.dir, "repo-wt")
	f.write("repo/docs/a/guide.md", 48*time.Hour)
	f.write("repo/x/tasks.md", 48*time.Hour)
	f.write("repo/y/tasks.md", 48*time.Hour)
	f.git(repo, "init", "-q")
	f.git(repo, "add", ".")
	f.git(repo, "commit", "-qm", "init")
	f.git(repo, "worktree", "add", "-q", wt, "-b", "b")
	made := f.write("repo-wt/op/1.plan.md", 0)
	f.write("victim/secret-plan.md", 0)
	forged := filepath.Join(repo, ".git/worktrees/forged")
	_ = os.MkdirAll(forged, 0o755)
	for n, s := range map[string]string{"gitdir": f.dir + "/victim/.git\n", "HEAD": "ref: refs/heads/b\n", "commondir": "../..\n"} {
		_ = os.WriteFile(filepath.Join(forged, n), []byte(s), 0o644)
	}
	x := f.open(repo)
	want(t, x, "op/1.plan.md", made, 0, false)
	want(t, x, made, made, 0, false)
	want(t, x, "guide.md", "docs/a/guide.md", 0, false)
	want(t, x, "tasks.md", "x/tasks.md", 0, false, "y/tasks.md")
	want(t, x, f.dir+"/victim/secret-plan.md", "", 0, false)
	at, err := x.Place(filepath.Join(wt, "op"))
	if err != nil || at.Name("op/1.plan.md") != made {
		t.Errorf("place = %+v %v", at, err)
	}
}

// TestIncremental: a transcript that grew is read on from where it was.
func TestIncremental(t *testing.T) {
	f := newFixture(t)
	p := filepath.Join(f.dir, "proj")
	_ = os.MkdirAll(p, 0o755)
	a := f.write("n/a.md", 0)
	f.tool(p, "Write", map[string]string{"file_path": a})
	want(t, f.open(p), "a.md", a, 0, false)
	b := f.write("n/b.md", 0)
	want(t, f.open(p), "b.md", "", 0, false)
	f.tool(p, "Edit", map[string]string{"file_path": b})
	want(t, f.open(p), "b.md", b, 0, false)
}
