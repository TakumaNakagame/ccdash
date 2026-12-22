// Package sessfiles knows which files belong to a session: the ones its
// transcript shows it writing, and how a path in its replies maps to a file
// (docs/decisions/0020-work-folders.md). It is the one place with these
// rules; the portal, the Android app and the TUI only ask.
//
// What may be shown is still internal/fileview's to decide. This package
// adds two places to the session's working directory: the other worktrees
// of the same repository, and single files the session wrote with Write /
// Edit wherever they are.
package sessfiles

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// scan is what one transcript file says, read incrementally: a transcript
// grows to tens of MB.
type scan struct {
	off   int64
	start time.Time            // first entry
	wrote map[string]time.Time // Write / Edit targets, absolute
	named map[string]time.Time // paths in Bash commands, made absolute
	dirs  map[string]time.Time // directories Bash commands worked in
}

// maxNamed caps the paths kept from one transcript's Bash commands.
const maxNamed = 20000

var (
	scanMu sync.Mutex
	scans  = map[string]*scan{}
)

type entry struct {
	Type      string    `json:"type"`
	Timestamp time.Time `json:"timestamp"`
	Cwd       string    `json:"cwd"`
	Message   struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

type toolUse struct {
	Type  string `json:"type"`
	Name  string `json:"name"`
	Input struct {
		FilePath     string `json:"file_path"`
		NotebookPath string `json:"notebook_path"`
		Command      string `json:"command"`
	} `json:"input"`
}

func newScan() *scan {
	return &scan{wrote: map[string]time.Time{}, named: map[string]time.Time{}, dirs: map[string]time.Time{}}
}

// transcriptFacts merges the session's transcript and its subagents'.
func transcriptFacts(path string) *scan {
	out := newScan()
	if path == "" {
		return out
	}
	files := []string{path}
	subs, _ := filepath.Glob(filepath.Join(strings.TrimSuffix(path, ".jsonl"), "subagents", "agent-*.jsonl"))
	files = append(files, subs...)
	scanMu.Lock()
	defer scanMu.Unlock()
	for i, f := range files {
		s := readScan(f)
		if s == nil {
			continue
		}
		if i == 0 {
			out.start = s.start
		}
		merge(out.wrote, s.wrote)
		merge(out.named, s.named)
		merge(out.dirs, s.dirs)
	}
	return out
}

func merge(to, from map[string]time.Time) {
	for k, t := range from {
		if t.After(to[k]) || to[k].IsZero() {
			to[k] = t
		}
	}
}

// readScan brings the cached scan of one file up to date. scanMu is held.
func readScan(path string) *scan {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil
	}
	s := scans[path]
	if s == nil || fi.Size() < s.off {
		s = newScan()
		scans[path] = s
	}
	if fi.Size() == s.off {
		return s
	}
	if _, err := f.Seek(s.off, io.SeekStart); err != nil {
		return s
	}
	rd := bufio.NewReaderSize(f, 256*1024)
	for {
		line, err := rd.ReadBytes('\n')
		if err != nil {
			return s // a partial last line is read again next time
		}
		s.off += int64(len(line))
		if !s.start.IsZero() && !bytes.Contains(line, []byte(`"tool_use"`)) {
			continue
		}
		s.add(line)
	}
}

func (s *scan) add(line []byte) {
	var e entry
	if json.Unmarshal(line, &e) != nil {
		return
	}
	if s.start.IsZero() {
		s.start = e.Timestamp
	}
	if e.Type != "assistant" {
		return
	}
	var parts []toolUse
	if json.Unmarshal(e.Message.Content, &parts) != nil {
		return
	}
	for _, p := range parts {
		if p.Type != "tool_use" {
			continue
		}
		switch p.Name {
		case "Write", "Edit", "MultiEdit", "NotebookEdit":
			f := p.Input.FilePath
			if f == "" {
				f = p.Input.NotebookPath
			}
			if filepath.IsAbs(f) {
				s.wrote[filepath.Clean(f)] = e.Timestamp
			}
		case "Bash":
			named, dirs := bashPaths(p.Input.Command, e.Cwd)
			for _, d := range dirs {
				s.dirs[d] = e.Timestamp
			}
			for _, n := range named {
				if _, ok := s.named[n]; ok || len(s.named) < maxNamed {
					s.named[n] = e.Timestamp
				}
			}
		}
	}
}

var (
	heredocRE = regexp.MustCompile(`<<-?\s*['"]?([A-Za-z_][A-Za-z0-9_]*)['"]?`)
	wordRE    = regexp.MustCompile("[^\\s'\"<>|;&()=`$*?{}\\[\\]\\\\]+")
)

// bashPaths lists the words of a command that can be file paths, made
// absolute from the directory the shell was in (following `cd`), and the
// directories it worked in. Here-document bodies are skipped: they are
// file contents, not names. A guess on purpose — what isn't a file on disk
// drops out later.
func bashPaths(cmd, cwd string) (named, dirs []string) {
	base := cwd
	if base != "" {
		dirs = append(dirs, base)
	}
	abs := func(w string) string {
		if home, err := os.UserHomeDir(); err == nil && strings.HasPrefix(w, "~/") {
			return filepath.Join(home, w[2:])
		}
		if filepath.IsAbs(w) {
			return filepath.Clean(w)
		}
		if base == "" {
			return ""
		}
		return filepath.Join(base, w)
	}
	end := ""
	for _, line := range strings.Split(cmd, "\n") {
		if end != "" {
			if strings.TrimSpace(line) == end {
				end = ""
			}
			continue
		}
		if m := heredocRE.FindStringSubmatch(line); m != nil {
			end = m[1]
		}
		prev := ""
		for _, w := range wordRE.FindAllString(line, -1) {
			was := prev
			prev = w
			if was == "cd" || was == "pushd" {
				if d := abs(w); d != "" {
					base = d
					dirs = append(dirs, d)
				}
				continue
			}
			if len(w) > 300 || strings.HasPrefix(w, "-") || strings.Contains(w, "://") || !strings.ContainsAny(w, "./") {
				continue
			}
			if p := abs(w); p != "" && p != "/" {
				named = append(named, p)
			}
		}
	}
	return named, dirs
}
