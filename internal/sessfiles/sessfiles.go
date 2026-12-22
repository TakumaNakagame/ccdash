package sessfiles

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/fileview"
	"github.com/TakumaNakagame/ccdash/internal/model"
)

// Index answers for one session at one moment.
type Index struct {
	ctx   context.Context
	cwd   string
	root  fileview.Root
	facts *scan
	trees []fileview.Root // the repository's other worktrees
	files []string        // git ls-files of the cwd, read when first needed
	lsRun bool
	dirs  []string // workDirs, once asked for
}

// Open prepares the index of the session working in cwd. transcript is a
// Claude Code transcript ("" = none: only the directory rules apply).
func Open(ctx context.Context, cwd, transcript string) (*Index, error) {
	root, err := fileview.Open(cwd)
	if err != nil {
		return nil, err
	}
	x := &Index{ctx: ctx, cwd: filepath.Clean(cwd), root: root, facts: transcriptFacts(transcript)}
	if !root.Broad {
		x.trees = worktrees(ctx, root.Dir())
	}
	return x, nil
}

// ForSession opens the index of a session's row.
func ForSession(ctx context.Context, s model.Session) (*Index, error) {
	transcript := s.TranscriptPath
	if s.Agent == model.AgentCodex {
		transcript = "" // Codex's records have another shape
	}
	return Open(ctx, s.Cwd, transcript)
}

// Text reads a file that is shown as text (secrets masked).
func (x *Index) Text(p string) (string, error) {
	at, err := x.Place(p)
	if err != nil {
		return "", err
	}
	f, err := at.Root.Read(at.Rel, at.One)
	if err != nil {
		return "", err
	}
	if f.Kind == fileview.KindImage || f.Kind == fileview.KindBinary {
		return "", ErrNotText
	}
	return string(f.Data), nil
}

// ErrNotText: an image or a binary, for a client that shows text only.
var ErrNotText = errors.New("not a text file: open it in the portal")

// Place is where a path may be shown from.
type Place struct {
	Root fileview.Root
	Rel  string // relative to Root
	Path string // what clients call it: relative to the cwd, else absolute
	// One: only this file, not what is around it.
	One bool
}

// Name is the client's name for a path relative to p.Root.
func (p Place) Name(rel string) string {
	if !filepath.IsAbs(p.Path) {
		return rel
	}
	return filepath.Join(p.Root.Dir(), filepath.FromSlash(rel))
}

// Place finds the root that lets p (relative to the cwd, or absolute) be
// shown: the cwd, another worktree of its repository, or — for one file —
// the session having written it with Write / Edit. It says nothing about
// the file being there.
//
// Containment is decided on the names alone: a path outside these places
// is refused without touching the disk, so asking about one says nothing.
func (x *Index) Place(p string) (Place, error) {
	if !filepath.IsAbs(p) {
		rel, err := x.root.Rel(p)
		return Place{Root: x.root, Rel: rel, Path: rel}, err
	}
	abs := filepath.Clean(p)
	if !x.root.Broad {
		for _, dir := range []string{x.cwd, x.root.Dir()} {
			if rel, ok := under(dir, abs); ok {
				return Place{Root: x.root, Rel: rel, Path: rel}, nil
			}
		}
	}
	for _, t := range x.trees {
		if rel, ok := under(t.Dir(), abs); ok {
			return Place{Root: t, Rel: rel, Path: filepath.Join(t.Dir(), filepath.FromSlash(rel))}, nil
		}
	}
	// The transcript's own string is what gets opened, never the caller's.
	for own := range x.facts.wrote {
		if own == abs && ownFile(own) {
			return Place{Root: fileview.System(), Rel: strings.TrimPrefix(own, "/"), Path: own, One: true}, nil
		}
	}
	return Place{}, fileview.ErrOutside
}

// under: abs relative to dir, when it is dir or lies in it by name.
func under(dir, abs string) (string, bool) {
	rel, err := filepath.Rel(dir, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	if rel == "." {
		rel = ""
	}
	return filepath.ToSlash(rel), true
}

// ownFile: the file itself isn't a link, so what is read is what was
// written and not something swapped in for it.
func ownFile(abs string) bool {
	st, err := os.Lstat(abs)
	return err == nil && st.Mode().IsRegular()
}

// look is Place plus "it is there and may be shown".
func (x *Index) look(p string) (path string, dir bool, st fs.FileInfo, ok bool) {
	pl, err := x.Place(p)
	if err != nil || pl.Root.Broad && !pl.One {
		return "", false, nil, false
	}
	dir, st, err = pl.Root.Look(pl.Rel)
	if err != nil || dir && pl.One {
		return "", false, nil, false
	}
	path = pl.Path
	if path == "" {
		path = "."
	}
	return path, dir, st, true
}

// Ref is what a path in a reply turned out to be.
type Ref struct {
	Ref  string `json:"ref"`
	Path string `json:"path"` // for /hub/fs/read, or list when Dir
	Line int    `json:"line,omitempty"`
	Dir  bool   `json:"dir,omitempty"`
	// More: other files the reference fits as well; the reader picks.
	More []string `json:"more,omitempty"`
}

// maxMatches caps the files offered for one ambiguous reference.
const maxMatches = 8

var lineRE = regexp.MustCompile(`^(.+?)(?::(\d+)(?:-\d+)?(?::\d+)?|#L(\d+)(?:-L?\d+)?)$`)

// Resolve finds the file or directory ref names: as written from the cwd,
// then among the files the session wrote or named in its commands, in the
// repository's other worktrees, in the directories it worked in, and last
// by a unique ending among the repository's files. false = it names
// nothing that can be shown, so it stays text.
func (x *Index) Resolve(ref string) (Ref, bool) {
	p, out := strings.TrimSpace(ref), Ref{Ref: ref}
	if m := lineRE.FindStringSubmatch(p); m != nil {
		p = m[1]
		out.Line, _ = strconv.Atoi(m[2] + m[3])
	}
	if p == "" || len(p) > 300 || strings.ContainsAny(p, "\n\x00") || strings.Contains(p, "://") {
		return out, false
	}
	if home, err := os.UserHomeDir(); err == nil && (p == "~" || strings.HasPrefix(p, "~/")) {
		p = filepath.Join(home, p[1:])
	}
	set := func(cands []string) bool {
		seen := map[string]bool{}
		for _, c := range cands {
			path, dir, _, ok := x.look(c)
			if !ok || seen[path] {
				continue
			}
			seen[path] = true
			if len(seen) == 1 {
				out.Path, out.Dir = path, dir
			} else if len(out.More) < maxMatches-1 {
				out.More = append(out.More, path)
			}
		}
		return len(seen) > 0
	}
	if filepath.IsAbs(p) {
		return out, set([]string{p})
	}
	// Absolute from here on, so a ".." can lead to another worktree.
	if set([]string{filepath.Join(x.cwd, p)}) {
		return out, true
	}
	p = strings.TrimSuffix(filepath.ToSlash(filepath.Clean(p)), "/")
	if p == "." || strings.HasPrefix(p, "..") {
		return out, false
	}
	if set(newest(x.facts.wrote, "/"+p)) || set(newest(x.facts.named, "/"+p)) {
		return out, true
	}
	var in []string
	for _, t := range x.trees {
		in = append(in, filepath.Join(t.Dir(), p))
	}
	if set(in) {
		return out, true
	}
	in = in[:0]
	for _, d := range x.workDirs() {
		in = append(in, filepath.Join(d, p))
	}
	if set(in) {
		return out, true
	}
	in = in[:0]
	for _, f := range x.lsFiles() {
		if strings.HasSuffix(f, "/"+p) {
			in = append(in, filepath.Join(x.cwd, f))
		}
	}
	return out, set(in)
}

// newest lists m's paths that end in suffix, latest first.
func newest(m map[string]time.Time, suffix string) []string {
	var out []string
	for p := range m {
		if strings.HasSuffix(p, suffix) {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if a, b := m[out[i]], m[out[j]]; !a.Equal(b) {
			return a.After(b)
		}
		return out[i] < out[j]
	})
	return out
}

// workDirs lists the directories the session's commands ran in that may be
// shown, latest first.
func (x *Index) workDirs() []string {
	if x.dirs == nil {
		x.dirs = []string{}
		for _, d := range newest(x.facts.dirs, "") {
			if _, dir, _, ok := x.look(d); ok && dir {
				x.dirs = append(x.dirs, d)
			}
		}
	}
	return x.dirs
}

func (x *Index) lsFiles() []string {
	if !x.lsRun && !x.root.Broad {
		x.lsRun = true
		x.files = strings.Split(git(x.ctx, x.cwd, "ls-files", "-z"), "\x00")
	}
	return x.files
}

// File is one of the session's own files.
type File struct {
	Path  string    `json:"path"` // for /hub/fs/read
	Name  string    `json:"name"`
	Size  int64     `json:"size"`
	MTime time.Time `json:"mtime"`
}

// maxFiles caps the session's file list.
const maxFiles = 300

// Files lists what the session made or changed, newest first: its Write /
// Edit targets, files its commands named and changed files of the
// repository — the last two only when modified since the session began
// (naming a file isn't writing it).
func (x *Index) Files() []File {
	seen := map[string]bool{}
	out := []File{}
	add := func(p string, since time.Time) {
		path, dir, st, ok := x.look(p)
		if !ok || dir || seen[path] || st.ModTime().Before(since) || vendored(path) {
			return
		}
		seen[path] = true
		out = append(out, File{Path: path, Name: filepath.Base(path), Size: st.Size(), MTime: st.ModTime().UTC()})
	}
	for p := range x.facts.wrote {
		add(p, time.Time{})
	}
	if since := x.facts.start; !since.IsZero() {
		for p := range x.facts.named {
			add(p, since)
		}
		if !x.root.Broad {
			for _, p := range changed(x.ctx, x.cwd) {
				add(p, since)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].MTime.Equal(out[j].MTime) {
			return out[i].MTime.After(out[j].MTime)
		}
		return out[i].Path < out[j].Path
	})
	if len(out) > maxFiles {
		out = out[:maxFiles]
	}
	return out
}

// vendored: installed or built, never what somebody looks for.
func vendored(p string) bool {
	return strings.Contains("/"+p, "/node_modules/") || strings.Contains("/"+p, "/__pycache__/")
}

// changed lists the repository's modified and new files under cwd.
func changed(ctx context.Context, cwd string) []string {
	top := strings.TrimSpace(git(ctx, cwd, "rev-parse", "--show-toplevel"))
	if top == "" {
		return nil
	}
	var out []string
	recs := strings.Split(git(ctx, cwd, "status", "--porcelain", "-z", "-uall", "--no-renames", "--", "."), "\x00")
	for _, r := range recs {
		if len(r) > 3 {
			out = append(out, filepath.Join(top, r[3:]))
		}
	}
	return out
}

func git(ctx context.Context, dir string, args ...string) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, "git", args...)
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	b, err := c.Output()
	if err != nil {
		return ""
	}
	return string(b)
}

type treesAt struct {
	roots []fileview.Root
	at    time.Time
}

var (
	treesMu sync.Mutex
	treesOf = map[string]treesAt{}
)

// treesTTL: a chat asks about many replies at once.
const treesTTL = 10 * time.Second

// worktrees lists the other worktrees of dir's repository. Git's list is
// only files in .git that anybody working there can write, so each one
// must point back at the same repository.
func worktrees(ctx context.Context, dir string) []fileview.Root {
	treesMu.Lock()
	defer treesMu.Unlock()
	if c, ok := treesOf[dir]; ok && time.Since(c.at) < treesTTL {
		return c.roots
	}
	var out []fileview.Root
	common := strings.TrimSpace(git(ctx, dir, "rev-parse", "--path-format=absolute", "--git-common-dir"))
	if common != "" {
		for _, l := range strings.Split(git(ctx, dir, "worktree", "list", "--porcelain"), "\n") {
			p, ok := strings.CutPrefix(l, "worktree ")
			if !ok {
				continue
			}
			r, err := fileview.Open(p)
			if err != nil || r.Broad || r.Dir() == dir || !belongs(r.Dir(), common) {
				continue
			}
			out = append(out, r)
		}
	}
	treesOf[dir] = treesAt{out, time.Now()}
	return out
}

func belongs(tree, common string) bool {
	dot := filepath.Join(tree, ".git")
	if dot == common {
		return true
	}
	b, err := os.ReadFile(dot)
	if err != nil {
		return false
	}
	to, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir: ")
	return ok && filepath.Dir(filepath.Clean(to)) == filepath.Join(common, "worktrees")
}
