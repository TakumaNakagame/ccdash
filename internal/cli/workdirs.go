package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/TakumaNakagame/ccdash/internal/model"
)

// workdirsCmd lists the folders ccdash made for start_session jobs on this
// machine and which of them can go (docs/decisions/0020-work-folders.md).
// It only reads: removing one is the operator's to do.
func workdirsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "workdirs",
		Short: "List the work folders made for start_session jobs, and which can be removed",
		Long: `Every job start_session hands out runs in a folder of its own: a git worktree
beside the repository, or <dir>/work/<date>-<name>. ccdash never deletes one.
This lists them:

  in use     a session still runs there, or isn't archived yet
  removable  a worktree with nothing left to lose: no uncommitted or untracked
             files, every commit on the remote's default branch (as last fetched)
  look       anything else: work that is only there, or a plain folder, whose
             files exist nowhere else

Nothing is removed; the command to do it is printed for a removable worktree.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			d, err := openDB()
			if err != nil {
				return err
			}
			defer d.Close()
			var rows []model.Session
			for _, archived := range []bool{false, true} {
				ss, err := d.ListSessions(cmd.Context(), archived)
				if err != nil {
					return err
				}
				rows = append(rows, ss...)
			}
			printWorkdirs(cmd.OutOrStdout(), findWorkdirs(cmd.Context(), rows))
			return nil
		},
	}
}

// workdir is one work folder that still exists.
type workdir struct {
	dir    string // the worktree's root, or the plain folder
	refs   []string
	state  string // "in use" | "removable" | "look"
	why    string
	remove string // the command, for a removable one
}

func findWorkdirs(ctx context.Context, rows []model.Session) []workdir {
	by := map[string]*workdir{}
	base := map[string]string{}
	seen := map[string]bool{}
	for _, s := range rows {
		if s.BaseDir == "" || s.Cwd == "" || seen[s.SessionID] {
			continue
		}
		seen[s.SessionID] = true
		if fi, err := os.Stat(s.Cwd); err != nil || !fi.IsDir() {
			continue
		}
		dir := s.Cwd
		if top := gitOut(ctx, s.Cwd, "rev-parse", "--show-toplevel"); top != "" {
			dir = top
		}
		w := by[dir]
		if w == nil {
			w = &workdir{dir: dir}
			by[dir], base[dir] = w, s.BaseDir
		}
		w.refs = append(w.refs, fmt.Sprintf("#%d", s.Num))
		running := s.Status == model.StatusActive || s.Status == model.StatusIdle
		switch {
		case running:
			w.state, w.why = "in use", "a session runs here"
		case !s.Archived && w.state == "":
			w.state, w.why = "in use", "its session isn't archived"
		}
	}
	out := make([]workdir, 0, len(by))
	for dir, w := range by {
		if w.state == "" {
			w.judge(ctx, base[dir])
		}
		out = append(out, *w)
	}
	order := map[string]int{"removable": 0, "look": 1, "in use": 2}
	sort.Slice(out, func(i, j int) bool {
		if a, b := order[out[i].state], order[out[j].state]; a != b {
			return a < b
		}
		return out[i].dir < out[j].dir
	})
	return out
}

func (w *workdir) judge(ctx context.Context, base string) {
	w.state = "look"
	fi, err := os.Lstat(filepath.Join(w.dir, ".git"))
	if err != nil {
		w.why = "a plain folder: its files are only here"
		return
	}
	if fi.IsDir() {
		w.why = "a repository of its own, not a worktree"
		return
	}
	st, err := gitRun(ctx, w.dir, "status", "--porcelain")
	switch {
	case err != nil:
		w.why = "git status failed here"
		return
	case st != "":
		w.why = fmt.Sprintf("%d uncommitted or untracked files", len(strings.Split(st, "\n")))
		return
	}
	main := ""
	for _, r := range []string{"refs/remotes/origin/HEAD", "refs/remotes/origin/main", "refs/remotes/origin/master"} {
		if gitOut(ctx, w.dir, "rev-parse", "--verify", "--quiet", r) != "" {
			main = r
			break
		}
	}
	if main == "" {
		w.why = "no remote to compare its commits with"
		return
	}
	// By content too (cherry), so a rebased merge counts; a squashed one
	// doesn't, and is left to look at.
	ahead, err := gitRun(ctx, w.dir, "cherry", main, "HEAD")
	if err != nil {
		w.why = "its commits can't be compared with the remote's"
		return
	}
	if n := strings.Count("\n"+ahead, "\n+"); n > 0 {
		w.why = fmt.Sprintf("%d commits not on the remote's default branch", n)
		return
	}
	w.state, w.why = "removable", "clean, and its commits are on the remote's default branch"
	w.remove = fmt.Sprintf("git -C %s worktree remove %s", shellQuote(base), shellQuote(w.dir))
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func gitRun(ctx context.Context, dir string, args ...string) (string, error) {
	c := exec.CommandContext(ctx, "git", args...)
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	out, err := c.Output()
	return strings.TrimSpace(string(out)), err
}

func gitOut(ctx context.Context, dir string, args ...string) string {
	s, _ := gitRun(ctx, dir, args...)
	return s
}

func printWorkdirs(w io.Writer, ds []workdir) {
	if len(ds) == 0 {
		fmt.Fprintln(w, "(no work folders)")
		return
	}
	for _, d := range ds {
		fmt.Fprintf(w, "%-10s %s  %s\n           %s\n", d.state, d.dir, strings.Join(d.refs, " "), d.why)
		if d.remove != "" {
			fmt.Fprintf(w, "           %s\n", d.remove)
		}
	}
}
