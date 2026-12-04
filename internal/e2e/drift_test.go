package e2e

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// TestFakeMatchesRealClaude guards the e2e flows against the one thing they
// can't see: fakeclaude drifting from what Claude Code really writes. It
// compares the SHAPE (keys only — never a value) of real transcripts on
// this machine with what fakeclaude writes for the same kinds of entry:
//
//   - fakeclaude must not invent a key real Claude Code doesn't write
//     (else a flow can pass on a field the real thing lacks);
//   - real Claude Code must still write every key ccdash reads (else
//     ccdash breaks in production while the flows stay green).
//
// It reads $CCDASH_REAL_CLAUDE_DIR (a Claude Code projects directory, e.g.
// ~/.claude/projects) and is skipped without it, so CI — which has no real
// Claude Code — doesn't run it; run it where Claude Code is used:
//
//	CCDASH_REAL_CLAUDE_DIR=~/.claude/projects go test ./internal/e2e/ -run TestFakeMatchesRealClaude
func TestFakeMatchesRealClaude(t *testing.T) {
	dir := os.Getenv("CCDASH_REAL_CLAUDE_DIR")
	if dir == "" {
		t.Skip("set CCDASH_REAL_CLAUDE_DIR to a Claude Code projects directory to compare fakeclaude with it")
	}
	real := shapesOf(t, recentTranscripts(t, dir, 300))
	if len(real) == 0 {
		t.Skip("no real transcripts found")
	}

	s := newStack(t)
	key := s.start(map[string]any{"prompt": "shape\n@say hello\n@tool Bash {\"command\":\"ls\",\"description\":\"list\"}\n@question Pick?|A|B"})
	id := s.sessionOfPTY(key)
	eventually(t, 20*time.Second, "question on screen", func() bool {
		r, _ := s.sessionByID(id)
		return r.Attention == "needs_you"
	})
	s.input(key, map[string]any{"keys": "1"})
	eventually(t, 20*time.Second, "answered", func() bool {
		return strings.Contains(s.transcriptText(id), "toolUseResult")
	})
	fake := shapesOf(t, []string{s.transcriptPath(id)})

	// 1. fakeclaude invents nothing.
	for kind, keys := range fake {
		rk, ok := real[kind]
		if !ok {
			t.Logf("real transcripts have no %q entries to compare with (skipped)", kind)
			continue
		}
		for k := range keys {
			if !rk[k] {
				t.Errorf("fakeclaude writes %s.%s, which real Claude Code doesn't", kind, k)
			}
		}
	}
	// 2. Real Claude Code still writes what ccdash reads.
	for kind, keys := range ccdashReads {
		rk, ok := real[kind]
		if !ok {
			continue
		}
		for _, k := range keys {
			if !rk[k] {
				t.Errorf("real Claude Code no longer writes %s.%s, which ccdash reads", kind, k)
			}
		}
	}
	var kinds []string
	for k := range real {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	t.Logf("compared %d entry kinds with real transcripts: %s", len(kinds), strings.Join(kinds, ", "))
}

// ccdashReads: the keys ccdash's transcript readers (internal/transcript,
// discovery, usage, skills, the portal) depend on, by entry kind.
var ccdashReads = map[string][]string{
	"user":                          {"type", "uuid", "sessionId", "cwd", "timestamp", "message"},
	"assistant":                     {"type", "uuid", "sessionId", "cwd", "timestamp", "message"},
	"user.message":                  {"role", "content"},
	"assistant.message":             {"role", "content", "model", "id", "usage"},
	"block:text":                    {"type", "text"},
	"block:tool_use":                {"type", "id", "name", "input"},
	"block:tool_result":             {"type", "tool_use_id", "content"},
	"toolUseResult:AskUserQuestion": {"answers"},
}

// shapes maps an entry kind ("user", "assistant.message", "block:tool_use",
// "toolUseResult:AskUserQuestion") to the set of keys seen.
type shapes map[string]map[string]bool

func (s shapes) add(kind string, m map[string]any) {
	if s[kind] == nil {
		s[kind] = map[string]bool{}
	}
	for k := range m {
		s[kind][k] = true
	}
}

func shapesOf(t *testing.T, files []string) shapes {
	t.Helper()
	out := shapes{}
	for _, f := range files {
		fh, err := os.Open(f)
		if err != nil {
			continue
		}
		toolName := map[string]string{}
		sc := bufio.NewScanner(fh)
		sc.Buffer(make([]byte, 1<<20), 32<<20)
		for sc.Scan() {
			var e map[string]any
			if json.Unmarshal(sc.Bytes(), &e) != nil {
				continue
			}
			typ, _ := e["type"].(string)
			if typ != "user" && typ != "assistant" {
				continue
			}
			out.add(typ, e)
			msg, _ := e["message"].(map[string]any)
			if msg == nil {
				continue
			}
			out.add(typ+".message", msg)
			blocks, _ := msg["content"].([]any)
			for _, b := range blocks {
				bm, _ := b.(map[string]any)
				if bm == nil {
					continue
				}
				bt, _ := bm["type"].(string)
				if bt == "" {
					continue
				}
				out.add("block:"+bt, bm)
				if bt == "tool_use" {
					id, _ := bm["id"].(string)
					name, _ := bm["name"].(string)
					toolName[id] = name
				}
				if bt == "tool_result" {
					if res, ok := e["toolUseResult"].(map[string]any); ok {
						id, _ := bm["tool_use_id"].(string)
						if toolName[id] == "AskUserQuestion" {
							out.add("toolUseResult:AskUserQuestion", res)
						}
					}
				}
			}
		}
		fh.Close()
	}
	return out
}

// recentTranscripts is up to n of the most recently modified top-level
// transcripts under dir (subagent files left out).
func recentTranscripts(t *testing.T, dir string, n int) []string {
	t.Helper()
	type f struct {
		path string
		mod  time.Time
	}
	var all []f
	matches, _ := filepath.Glob(filepath.Join(dir, "*", "*.jsonl"))
	for _, p := range matches {
		if st, err := os.Stat(p); err == nil && st.Size() < 64<<20 {
			all = append(all, f{p, st.ModTime()})
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].mod.After(all[j].mod) })
	var out []string
	for i := 0; i < len(all) && i < n; i++ {
		out = append(out, all[i].path)
	}
	return out
}

// transcriptPath is the session's transcript file (from its row).
func (s *stack) transcriptPath(id string) string {
	s.t.Helper()
	r := s.rawSession(id)
	p, _ := r["transcript_path"].(string)
	return p
}
