package gitinfo

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type Info struct {
	Repo   string // basename of repo top-level
	Branch string
	Commit string
}

// Lookup runs git in cwd to derive repo/branch/commit. Returns zero values on
// any error (e.g. cwd is not a git repo, git not on PATH).
func Lookup(ctx context.Context, cwd string) Info {
	if cwd == "" {
		return Info{}
	}
	top := run(ctx, cwd, "rev-parse", "--show-toplevel")
	if top == "" {
		return Info{}
	}
	return Info{
		Repo:   filepath.Base(top),
		Branch: run(ctx, cwd, "rev-parse", "--abbrev-ref", "HEAD"),
		Commit: run(ctx, cwd, "rev-parse", "HEAD"),
	}
}

func run(ctx context.Context, cwd string, args ...string) string {
	c, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(c, "git", args...)
	cmd.Dir = cwd
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// cacheTTL is how long Cached trusts an answer: a branch switch shows on
// the session row within this long instead of on the next hook.
const cacheTTL = 30 * time.Second

type cached struct {
	info Info
	at   time.Time
}

var (
	cacheMu sync.Mutex
	cache   = map[string]cached{}
	now     = time.Now
	lookup  = Lookup
)

// Cached is Lookup remembered per cwd for cacheTTL. Every hook used to run
// git three times (hook.sh sends no git headers), which was a large part
// of handling a hook.
func Cached(ctx context.Context, cwd string) Info {
	if cwd == "" {
		return Info{}
	}
	t := now()
	cacheMu.Lock()
	c, ok := cache[cwd]
	cacheMu.Unlock()
	if ok && t.Sub(c.at) < cacheTTL {
		return c.info
	}
	info := lookup(ctx, cwd)
	cacheMu.Lock()
	if len(cache) >= 1024 {
		for k, v := range cache {
			if t.Sub(v.at) >= cacheTTL {
				delete(cache, k)
			}
		}
		if len(cache) >= 1024 {
			cache = map[string]cached{}
		}
	}
	cache[cwd] = cached{info: info, at: t}
	cacheMu.Unlock()
	return info
}
