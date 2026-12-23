package server

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/model"
)

func testGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "init.defaultBranch=main"}, args...)...)
	c.Dir = dir
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func realTemp(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

var workDay = time.Date(2026, 12, 23, 9, 0, 0, 0, time.Local)

// TestWorkFolderPlain: outside a repository a job gets work/<date>-<name>;
// one made from inside another job's folder goes beside it, never into it,
// and a taken name gets a number.
func TestWorkFolderPlain(t *testing.T) {
	ctx, dir := context.Background(), realTemp(t)
	a, err := makeWorkFolder(ctx, dir, "個人情報 llm", workDay)
	if err != nil {
		t.Fatal(err)
	}
	if want := (workFolder{dir: dir + "/work/20261223-個人情報-llm", base: dir}); a != want {
		t.Fatalf("made %+v, want %+v", a, want)
	}
	_ = os.MkdirAll(a.dir+"/sub", 0o755)
	b, err := makeWorkFolder(ctx, a.dir+"/sub", "個人情報-llm", workDay)
	if err != nil || b.dir != a.dir+"-2" || b.base != dir {
		t.Errorf("from a work folder: %+v %v", b, err)
	}
	for _, bad := range []string{"", "../x", "a/b", ".git", "-rf", "x.lock", "a..b", "a;b", "a$b", strings.Repeat("a", 61)} {
		if w, err := makeWorkFolder(ctx, dir, bad, workDay); err == nil {
			t.Errorf("%q made %+v", bad, w)
		}
	}
}

// TestWorkFolderRepo: in a repository a job gets a worktree beside the main
// checkout on its own branch from the remote's default branch, at the same
// place in the tree; from inside a worktree it goes beside the main one.
func TestWorkFolderRepo(t *testing.T) {
	ctx, dir := context.Background(), realTemp(t)
	up, repo := filepath.Join(dir, "up"), filepath.Join(dir, "repo")
	_ = os.MkdirAll(filepath.Join(up, "projects/x"), 0o755)
	_ = os.WriteFile(filepath.Join(up, "projects/x/a.md"), []byte("a"), 0o644)
	testGit(t, up, "init", "-q")
	testGit(t, up, "add", ".")
	testGit(t, up, "commit", "-qm", "one")
	testGit(t, dir, "clone", "-q", up, "repo")
	testGit(t, up, "commit", "-qm", "two", "--allow-empty")
	_ = os.WriteFile(filepath.Join(repo, "dirty.md"), []byte("mine"), 0o644)

	w, err := makeWorkFolder(ctx, filepath.Join(repo, "projects/x"), "fix", workDay)
	if err != nil {
		t.Fatal(err)
	}
	if want := (workFolder{dir: repo + "-wt-fix/projects/x", base: repo + "/projects/x", repo: true}); w != want {
		t.Fatalf("made %+v, want %+v", w, want)
	}
	if b := testGit(t, w.dir, "branch", "--show-current"); b != "work/fix" {
		t.Errorf("branch = %q", b)
	}
	if a, b := testGit(t, w.dir, "rev-parse", "HEAD"), testGit(t, up, "rev-parse", "HEAD"); a != b {
		t.Errorf("starts at %s, want the remote's newest %s", a, b)
	}
	if b := testGit(t, repo, "branch", "--show-current"); b != "main" {
		t.Errorf("the main checkout moved to %q", b)
	}
	if _, err := os.Stat(filepath.Join(repo, "dirty.md")); err != nil {
		t.Error(err)
	}
	w2, err := makeWorkFolder(ctx, repo+"-wt-fix", "fix", workDay)
	if err != nil || w2.dir != repo+"-wt-fix-2" || w2.base != repo {
		t.Errorf("from a worktree: %+v %v", w2, err)
	}
	for d, job := range map[string]bool{repo: false, repo + "/projects/x": false, w.dir: true} {
		if _, _, got := workPlace(ctx, d); got != job {
			t.Errorf("%s is a job's folder = %v", d, got)
		}
	}
}

// TestWorkdirRule: a caller that knows the rule gets a folder even when it
// names none; an older one, and a directory that already is a job's, start as asked.
func TestWorkdirRule(t *testing.T) {
	ctx, dir := context.Background(), realTemp(t)
	job := filepath.Join(dir, "work", "20261201-old")
	_ = os.MkdirAll(job, 0o755)
	for name, c := range map[string]struct {
		req  ptyStartReq
		want string // cwd, "" = refused
	}{
		"nothing named":         {ptyStartReq{Cwd: dir, WorkdirRule: true, Prompt: "## 見積もり（LLM）を直す\nbody"}, filepath.Join(dir, "work", time.Now().Format("20060102")+"-見積もり-LLM-を直す")},
		"no prompt either":      {ptyStartReq{Cwd: dir, WorkdirRule: true}, filepath.Join(dir, "work", time.Now().Format("20060102")+"-job")},
		"an older MCP server":   {ptyStartReq{Cwd: dir}, dir},
		"with a reason":         {ptyStartReq{Cwd: dir, WorkdirRule: true, InPlace: "tidying it"}, dir},
		"a job's folder":        {ptyStartReq{Cwd: job, WorkdirRule: true}, job},
		"named":                 {ptyStartReq{Cwd: dir, WorkdirRule: true, Workdir: "new"}, filepath.Join(dir, "work", time.Now().Format("20060102")+"-new")},
		"a name that is a path": {ptyStartReq{Cwd: dir, WorkdirRule: true, Workdir: "/etc"}, ""},
	} {
		got, _, err := inWorkFolder(ctx, c.req)
		if c.want == "" {
			if err == nil {
				t.Errorf("%s: started in %s", name, got.Cwd)
			}
			continue
		}
		if err != nil || got.Cwd != c.want {
			t.Errorf("%s: %s %v, want %s", name, got.Cwd, err, c.want)
		}
	}
}

// TestPrepareStartWorkdir: the session is told where it is, after the notes,
// and the folder a project starts in stays its own directory.
func TestPrepareStartWorkdir(t *testing.T) {
	s, d, _ := newTestServer(t)
	ctx, dir := context.Background(), realTemp(t)
	if err := d.SetBriefCommon(ctx, "日本語で"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"src", "./x", dir + "/../x"} {
		if _, code, err := s.prepareStart(ctx, ptyStartReq{Cwd: bad, Prompt: "x"}); err == nil || code != 400 {
			t.Errorf("cwd %q: %d %v", bad, code, err)
		}
	}
	req, _, err := s.prepareStart(ctx, ptyStartReq{Cwd: dir, Prompt: "見積もり\n", Workdir: "llm", WorkdirRule: true})
	if err != nil {
		t.Fatal(err)
	}
	if req.base != dir || !strings.HasPrefix(req.Prompt, "見積もり\n\n## 共通の注意\n\n日本語で\n\n## 作業フォルダ\n") || !strings.Contains(req.Prompt, req.Cwd) ||
		!reflect.DeepEqual(req.notes, []string{"common", "workdir"}) || req.own != "見積もり" {
		t.Errorf("prepared %+v", req)
	}
	if err := d.UpsertSession(ctx, &model.Session{SessionID: "w1", Cwd: req.Cwd, Status: model.StatusIdle}); err != nil {
		t.Fatal(err)
	}
	if err := d.SetProject(ctx, "w1", "p"); err != nil {
		t.Fatal(err)
	}
	if err := d.SetBaseDir(ctx, "w1", req.base); err != nil {
		t.Fatal(err)
	}
	ps, err := d.ListProjects(ctx)
	if err != nil || len(ps) != 1 || ps[0].RecentDir != dir {
		t.Errorf("projects = %+v %v, want recent %s", ps, err, dir)
	}
	if b := s.baseFor(ptyStartReq{ResumeID: "w1", Cwd: req.Cwd}); b != dir {
		t.Errorf("a resume's base = %q", b)
	}
}

// TestWorkArgs: a plain work folder keeps its base's rules and memory; what
// an untrusted base allows is not carried, what it denies is; a worktree
// needs nothing.
func TestWorkArgs(t *testing.T) {
	home := realTemp(t)
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	base := filepath.Join(home, "ka-nabell")
	cwd := filepath.Join(base, "work", "20261223-llm")
	_ = os.MkdirAll(cwd, 0o755)
	_ = os.MkdirAll(filepath.Join(base, ".claude"), 0o755)
	_ = os.WriteFile(filepath.Join(base, ".claude/settings.json"), []byte(`{"permissions":{"allow":["Bash(ls:*)"],"deny":["Bash(rm:*)"]},"env":{"A":"1"}}`), 0o644)
	_ = os.WriteFile(filepath.Join(base, ".claude/settings.local.json"), []byte(`{"permissions":{"allow":["WebSearch"]},"enabledMcpjsonServers":["gw"]}`), 0o644)
	read := func() string {
		t.Helper()
		args := workArgs(context.Background(), base, cwd)
		if len(args) != 2 || args[1] != "--add-dir="+base {
			t.Fatalf("args = %v", args)
		}
		p := strings.TrimPrefix(args[0], "--settings=")
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("settings file: %v %v", fi, err)
		}
		b, _ := os.ReadFile(p)
		return string(b)
	}
	same := func(got, want string) {
		t.Helper()
		var a, b any
		_ = json.Unmarshal([]byte(got), &a)
		_ = json.Unmarshal([]byte(want), &b)
		if !reflect.DeepEqual(a, b) {
			t.Errorf("carried %s\nwant %s", got, want)
		}
	}
	memory := filepath.Join(home, ".claude/projects", notAlnum.ReplaceAllString(base, "-"), "memory")
	same(read(), `{"permissions":{"deny":["Bash(rm:*)"]},"autoMemoryDirectory":"`+memory+`"}`)
	_ = os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"projects":{"`+base+`":{"hasTrustDialogAccepted":true}}}`), 0o600)
	same(read(), `{"permissions":{"allow":["Bash(ls:*)","WebSearch"],"deny":["Bash(rm:*)"]},"env":{"A":"1"},"enabledMcpjsonServers":["gw"],"autoMemoryDirectory":"`+memory+`"}`)
	if a := workArgs(context.Background(), "", cwd); a != nil {
		t.Errorf("no base: %v", a)
	}
	repo := filepath.Join(home, "repo")
	_ = os.MkdirAll(repo, 0o755)
	testGit(t, repo, "init", "-q")
	if a := workArgs(context.Background(), base, repo); a != nil {
		t.Errorf("a repository: %v", a)
	}
}
