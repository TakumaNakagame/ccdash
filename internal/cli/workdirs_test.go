package cli

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TakumaNakagame/ccdash/internal/model"
)

// TestFindWorkdirs: only a worktree with nothing left to lose is called
// removable, and the command printed for it works.
func TestFindWorkdirs(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git := func(dir string, args ...string) {
		t.Helper()
		c := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "init.defaultBranch=main"}, args...)...)
		c.Dir = dir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	up, repo := filepath.Join(root, "up"), filepath.Join(root, "repo")
	_ = os.MkdirAll(up, 0o755)
	git(up, "init", "-q")
	git(up, "commit", "-qm", "one", "--allow-empty")
	git(root, "clone", "-q", up, "repo")
	var rows []model.Session
	add := func(cwd, base string, st model.SessionStatus, archived bool) {
		rows = append(rows, model.Session{SessionID: cwd, Num: int64(len(rows) + 1), Cwd: cwd, BaseDir: base, Status: st, Archived: archived})
	}
	for _, n := range []string{"done", "dirty", "ahead", "live", "open"} {
		git(repo, "worktree", "add", "-q", "-b", "work/"+n, repo+"-wt-"+n)
		st := model.StatusStopped
		if n == "live" {
			st = model.StatusIdle
		}
		add(repo+"-wt-"+n, repo, st, n != "open")
	}
	_ = os.WriteFile(repo+"-wt-dirty/new.md", []byte("x"), 0o644)
	_ = os.WriteFile(repo+"-wt-ahead/new.md", []byte("x"), 0o644)
	git(repo+"-wt-ahead", "add", ".")
	git(repo+"-wt-ahead", "commit", "-qm", "two")
	plain := filepath.Join(root, "p", "work", "20261223-x")
	_ = os.MkdirAll(plain, 0o755)
	add(plain, filepath.Join(root, "p"), model.StatusStopped, true)
	add(filepath.Join(root, "gone"), repo, model.StatusStopped, true)
	add(repo, "", model.StatusStopped, true) // not a work folder

	got := map[string]workdir{}
	for _, w := range findWorkdirs(context.Background(), rows) {
		got[strings.TrimPrefix(filepath.Base(w.dir), "repo-wt-")] = w
	}
	want := map[string]string{"done": "removable", "dirty": "look", "ahead": "look", "live": "in use", "open": "in use", "20261223-x": "look"}
	if len(got) != len(want) {
		t.Errorf("found %d: %+v", len(got), got)
	}
	for n, st := range want {
		if got[n].state != st || (st == "removable") != (got[n].remove != "") {
			t.Errorf("%s = %+v, want %s", n, got[n], st)
		}
	}
	if out, err := exec.Command("sh", "-c", got["done"].remove).CombinedOutput(); err != nil {
		t.Errorf("%s: %v %s", got["done"].remove, err, out)
	}
	if _, err := os.Stat(repo + "-wt-done"); !os.IsNotExist(err) {
		t.Error("the worktree is still there")
	}
}
