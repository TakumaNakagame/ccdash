package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/TakumaNakagame/ccdash/internal/claudecfg"
	"github.com/TakumaNakagame/ccdash/internal/paths"
)

// Work folders (docs/decisions/0020-work-folders.md §1): a job started with
// start_session gets a folder of its own under the directory it belongs to
// — its base — and claude starts there.
//
//	base in a git repository   <repo>-wt-<name>, a worktree beside the main
//	                           checkout, on a new branch work/<name>
//	any other directory        <base>/work/<yyyymmdd>-<name>
//
// The base is kept on the session's row (base_dir): it is what the project's
// "recent" directory and the groups go by, so a work folder never becomes
// the base of the next one.

// workNameMax caps a work folder's name, in characters.
const workNameMax = 60

// workName checks the name a caller gave: one path element that is also a
// fine branch name, in any language.
func workName(s string) (string, error) {
	s = strings.Join(strings.Fields(s), "-")
	bad := func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) && !strings.ContainsRune("-_.", r)
	}
	if s == "" || utf8.RuneCountInString(s) > workNameMax || strings.IndexFunc(s, bad) >= 0 ||
		strings.HasPrefix(s, "-") || strings.HasPrefix(s, ".") || strings.HasSuffix(s, ".") || strings.HasSuffix(s, ".lock") || strings.Contains(s, "..") {
		return "", fmt.Errorf("workdir is a short name such as local-llm (letters, digits, - _ and ., at most %d), not a path: got %q", workNameMax, s)
	}
	return s, nil
}

var workFolderRE = regexp.MustCompile(`^(.+)/work/\d{8}-[^/]+(?:/.*)?$`)

// workPlace says what dir is: the main checkout of its repository ("" when
// it is in none), and whether dir is already a folder made for one job — a
// worktree, or a folder under work/ — whose plain base is then root.
func workPlace(ctx context.Context, dir string) (repo, root string, job bool) {
	home, _ := os.UserHomeDir()
	common := gitLine(ctx, dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if filepath.Base(common) == ".git" && filepath.Dir(common) != filepath.Clean(home) {
		repo = filepath.Dir(common)
		return repo, repo, gitLine(ctx, dir, "rev-parse", "--path-format=absolute", "--git-dir") != common
	}
	if m := workFolderRE.FindStringSubmatch(filepath.Clean(dir)); m != nil {
		return "", m[1], true
	}
	return "", filepath.Clean(dir), false
}

func gitLine(ctx context.Context, dir string, args ...string) string {
	b, err := runGit(ctx, dir, args...)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// workFolder is one made by makeWorkFolder.
type workFolder struct {
	dir  string // where claude starts
	base string // what it was made for
	repo bool   // a git worktree
}

// makeWorkFolder creates the folder for a job called name that belongs to
// base. A name already taken gets -2, -3 …: a new job never lands in
// another one's folder.
func makeWorkFolder(ctx context.Context, base, name string, now time.Time) (workFolder, error) {
	name, err := workName(name)
	if err != nil {
		return workFolder{}, err
	}
	repo, root, _ := workPlace(ctx, base)
	if repo == "" {
		parent := filepath.Join(root, "work")
		if err := os.MkdirAll(parent, 0o755); err != nil {
			return workFolder{}, fmt.Errorf("make the work folder: %w", err)
		}
		for i := 1; i < 100; i++ {
			dir := filepath.Join(parent, now.Format("20060102")+"-"+numbered(name, i))
			switch err := os.Mkdir(dir, 0o755); {
			case err == nil:
				return workFolder{dir: dir, base: root}, nil
			case !os.IsExist(err):
				return workFolder{}, fmt.Errorf("make the work folder: %w", err)
			}
		}
		return workFolder{}, fmt.Errorf("make the work folder: %s is taken in %s", name, parent)
	}
	// Where the caller's directory sits in its checkout; the new session
	// starts at the same place in the new one.
	sub := ""
	if top := gitLine(ctx, base, "rev-parse", "--show-toplevel"); top != "" {
		if real, err := filepath.EvalSymlinks(base); err == nil {
			if rel, err := filepath.Rel(top, real); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
				sub = rel
			}
		}
	}
	from := startPoint(ctx, repo)
	for i := 1; i < 100; i++ {
		n := numbered(name, i)
		dir, branch := repo+"-wt-"+n, "work/"+n
		if _, err := os.Lstat(dir); err == nil {
			continue
		}
		if gitLine(ctx, repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch) != "" {
			continue
		}
		if err := addWorktree(ctx, repo, dir, branch, from); err != nil {
			return workFolder{}, err
		}
		start := dir
		if fi, err := os.Stat(filepath.Join(dir, sub)); err == nil && fi.IsDir() {
			start = filepath.Join(dir, sub)
		}
		return workFolder{dir: start, base: filepath.Join(repo, sub), repo: true}, nil
	}
	return workFolder{}, fmt.Errorf("make the worktree: %s is taken beside %s", name, repo)
}

func numbered(name string, i int) string {
	if i == 1 {
		return name
	}
	return fmt.Sprintf("%s-%d", name, i)
}

// startPoint is what a new worktree's branch starts from: the remote's
// default branch, freshly fetched when the remote answers, else HEAD.
func startPoint(ctx context.Context, repo string) string {
	fctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	c := exec.CommandContext(fctx, "git", "fetch", "--quiet", "origin")
	c.Dir = repo
	// Never stop at a password or host-key question nobody can see.
	c.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_SSH_COMMAND=ssh -o BatchMode=yes")
	_ = c.Run() // offline: start from what is here
	for _, ref := range []string{"refs/remotes/origin/HEAD", "refs/remotes/origin/main", "refs/remotes/origin/master"} {
		if gitLine(ctx, repo, "rev-parse", "--verify", "--quiet", ref) != "" {
			return ref
		}
	}
	return "HEAD"
}

func addWorktree(ctx context.Context, repo, dir, branch, from string) error {
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, "git", "worktree", "add", "--quiet", "--no-track", "-b", branch, dir, from)
	c.Dir = repo
	if out, err := c.CombinedOutput(); err != nil {
		return fmt.Errorf("make the worktree (git worktree add in %s): %v%s", repo, err, stderrTail(string(out)))
	}
	return nil
}

// workNote tells the new session where it is; it goes after the operator's
// notes, whose git rules would otherwise have it make another worktree.
func workNote(w workFolder) string {
	s := "## 作業フォルダ\n\n- ccdash がこの作業用に `" + w.dir + "` を作り、ここで起動した。成果物はここに置く\n- 元の場所: `" + w.base + "`"
	if w.repo {
		s += "\n- ここは専用のブランチの git worktree。コードを変えるときも、別の worktree を切らなくてよい。git の管理外のファイル（.env、.envrc など）は元の場所にだけある"
	}
	return s
}

// workArgs is what a session in a plain work folder needs on claude's
// command line to keep what its base gives. Claude Code reads
// .claude/settings*.json and the auto memory of the directory it starts in
// only; CLAUDE.md and .mcp.json it finds from below, and a git worktree
// shares all of it with the main checkout, so that one needs nothing.
// Read anew at every start, a resume included.
func workArgs(ctx context.Context, base, cwd string) []string {
	if base == "" || cwd == "" || filepath.Clean(base) == filepath.Clean(cwd) {
		return nil
	}
	if repo, _, _ := workPlace(ctx, cwd); repo != "" {
		return nil
	}
	set := carriedSettings(base)
	b, err := json.Marshal(set)
	if err != nil {
		return nil
	}
	state, err := paths.StateDir()
	if err != nil {
		return nil
	}
	// A file, not the JSON itself: settings can hold an env value, and a
	// command line is readable by everybody on the machine.
	sum := sha256.Sum256([]byte(base))
	p := filepath.Join(state, "work-settings", hex.EncodeToString(sum[:8])+".json")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), "tmp-*")
	if err != nil {
		return nil
	}
	_, err = tmp.Write(b)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), p)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		log.Printf("pty: work settings of %s: %v", base, err)
		return nil
	}
	// "=": --add-dir takes several values and would swallow the prompt.
	return []string{"--settings=" + p, "--add-dir=" + base}
}

// carriedSettings merges base's settings.json and settings.local.json and
// names its auto memory. Without the operator's trust in base only what
// restricts is carried — Claude Code wouldn't take the rest from there
// either.
func carriedSettings(base string) map[string]any {
	out := map[string]any{}
	for _, f := range []string{"settings.json", "settings.local.json"} {
		b, err := os.ReadFile(filepath.Join(base, ".claude", f))
		if err != nil {
			continue
		}
		var m map[string]any
		if json.Unmarshal(b, &m) != nil {
			log.Printf("pty: %s/.claude/%s is not readable JSON; not carried into its work folders", base, f)
			continue
		}
		mergeSettings(out, m)
	}
	trusted := false
	if p, err := claudecfg.Path(); err == nil {
		trusted = claudecfg.Trusted(p, base)
	}
	if !trusted {
		kept := map[string]any{}
		if perm, ok := out["permissions"].(map[string]any); ok {
			for _, k := range []string{"deny", "ask"} {
				if v, ok := perm[k]; ok {
					kept[k] = v
				}
			}
		}
		out = map[string]any{}
		if len(kept) > 0 {
			out["permissions"] = kept
		}
	}
	if _, set := out["autoMemoryDirectory"]; !set {
		if d := memoryDir(base); d != "" {
			out["autoMemoryDirectory"] = d
		}
	}
	return out
}

// mergeSettings lays from over to: objects key by key, lists joined
// (permission rules add up), anything else replaced.
func mergeSettings(to, from map[string]any) {
	for k, v := range from {
		switch v := v.(type) {
		case map[string]any:
			if old, ok := to[k].(map[string]any); ok {
				mergeSettings(old, v)
				continue
			}
		case []any:
			if old, ok := to[k].([]any); ok {
				to[k] = append(append([]any{}, old...), v...)
				continue
			}
		}
		to[k] = v
	}
}

var notAlnum = regexp.MustCompile(`[^A-Za-z0-9]`)

// memoryDir is where Claude Code keeps the auto memory of a session started
// in dir (outside a git repository); "" when it can't be told — Claude Code
// shortens a long name its own way.
func memoryDir(dir string) string {
	cfg := os.Getenv("CLAUDE_CONFIG_DIR")
	if cfg == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		cfg = filepath.Join(home, ".claude")
	}
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	name := notAlnum.ReplaceAllString(dir, "-")
	if len(name) > 200 {
		return ""
	}
	return filepath.Join(cfg, "projects", name, "memory")
}

// baseFor is the base of the session a start is about: made just now, or —
// for a resume — kept on its row.
func (s *Server) baseFor(req ptyStartReq) string {
	if req.ResumeID == "" || s.db == nil {
		return req.base
	}
	x, ok, err := s.db.GetSession(context.Background(), req.ResumeID)
	if err != nil || !ok {
		return ""
	}
	return x.BaseDir
}

// autoWorkName names a job nobody named, after the first line of its prompt.
func autoWorkName(prompt string) string {
	var b strings.Builder
	n, gap := 0, false
	for _, r := range briefTitle(prompt) {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) {
			gap = n > 0
			continue
		}
		if n >= 24 {
			break
		}
		if gap {
			b.WriteByte('-')
			gap = false
		}
		b.WriteRune(r)
		n++
	}
	if name, err := workName(b.String()); err == nil {
		return name
	}
	return "job"
}

// inWorkFolder applies the rule to a start: it makes the folder req asks
// for and moves the start there. A caller that knows the rule (WorkdirRule)
// and names neither a folder nor a reason to do without gets a folder named
// after the prompt — unless the directory already is one job's own. It is
// not refused: a resumed conversation may not know the argument, and an
// orchestrator that can't start sessions can do nothing at all.
func inWorkFolder(ctx context.Context, req ptyStartReq) (ptyStartReq, *workFolder, error) {
	name := strings.TrimSpace(req.Workdir)
	if name == "" {
		if !req.WorkdirRule || strings.TrimSpace(req.InPlace) != "" {
			return req, nil, nil
		}
		if _, _, job := workPlace(ctx, req.Cwd); job {
			return req, nil, nil
		}
		name = autoWorkName(req.Prompt)
	}
	w, err := makeWorkFolder(ctx, req.Cwd, name, time.Now())
	if err != nil {
		return req, nil, err
	}
	req.Cwd, req.base = w.dir, w.base
	return req, &w, nil
}
