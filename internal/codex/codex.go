// Package codex is what ccdash knows about OpenAI's Codex CLI: where its
// session records live, how to read them, and how to start it
// (docs/decisions/0016-codex-agent.md). Codex calls its record format
// unstable, so nothing outside this package may look inside a rollout:
// Convert turns it into Claude Code's transcript shape, which every reader
// (the portal, the Android app, the TUI, ccdash mcp) already understands.
package codex

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Agent is the model.Session.Agent value of a Codex session.
const Agent = "codex"

// Home is Codex's config directory: $CODEX_HOME, else ~/.codex.
func Home() (string, error) {
	if h := os.Getenv("CODEX_HOME"); h != "" {
		return h, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".codex"), nil
}

var rolloutName = regexp.MustCompile(`^rollout-.*-([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\.jsonl$`)

// RolloutID is the session id in a rollout file's name, "" for any other
// file (Claude Code names its transcripts <session id>.jsonl).
func RolloutID(path string) string {
	m := rolloutName.FindStringSubmatch(filepath.Base(path))
	if m == nil {
		return ""
	}
	return m[1]
}

// IsRollout reports whether path is a Codex session record.
func IsRollout(path string) bool { return RolloutID(path) != "" }

// Present reports whether Codex has been set up here (its config directory
// exists); ccdash offers to start it only then.
func Present() bool {
	h, err := Home()
	if err != nil {
		return false
	}
	fi, err := os.Stat(h)
	return err == nil && fi.IsDir()
}

// Args is codex's command line for a new session (resumeID "") or a resumed
// one. --no-daemon always: the shared app-server would run every session's
// hooks and MCP servers with the environment of whichever session started
// it, and ccdash tells its sessions apart by that environment.
//
// trust is a directory to mark trusted for this run ("" = none), so Codex
// doesn't stop at its folder question; the caller decides it may.
//
// mcpExe is the ccdash binary Codex runs as this session's MCP server
// ("" = none). It goes on the command line, not into Codex's config: only a
// session ccdash hosts has a use for it. The two tools it offers need no
// confirmation each time — they reach only ccdash.
func Args(resumeID, model, effort, trust, mcpExe, prompt string) []string {
	var args []string
	if resumeID != "" {
		args = append(args, "resume")
	}
	args = append(args, "--no-daemon")
	if model != "" {
		args = append(args, "--model", model)
	}
	if effort != "" {
		args = append(args, "-c", "model_reasoning_effort="+effort)
	}
	if trust != "" {
		key, _ := json.Marshal(trust) // a JSON string is a TOML one
		args = append(args, "-c", "projects={"+string(key)+`={trust_level="trusted"}}`)
	}
	if mcpExe != "" {
		exe, _ := json.Marshal(mcpExe)
		args = append(args, "-c", "mcp_servers.ccdash={command="+string(exe)+`,args=["mcp","--agent","codex"],`+
			`env_vars=["CCDASH_WRAPPER_PID","CCDASH_PORT","XDG_STATE_HOME","XDG_CONFIG_HOME"],`+
			`tools={set_status={approval_mode="approve"},tell_session={approval_mode="approve"}}}`)
	}
	if resumeID != "" {
		args = append(args, resumeID)
	}
	if prompt != "" {
		args = append(args, prompt)
	}
	return args
}

// ComposerEmpty reports whether rows (a screen, styles stripped) show Codex
// waiting for a prompt with nothing typed yet. It is the only state ccdash
// may type into: Codex's dialogs confirm with Enter, so "no dialog that we
// know of" is not good enough — anything unrecognised counts as not ready.
func ComposerEmpty(rows []string) bool {
	last := -1
	for i, r := range rows {
		if strings.TrimSpace(r) == composerHint {
			last = i
		}
	}
	// The composer's frame is a rule on a plain terminal and a shaded blank
	// line where Codex knows the background; its key hint follows. A dialog
	// takes the place of all three.
	if last < 1 || last+1 >= len(rows) || !isEdge(rows[last-1]) || !isEdge(rows[last+1]) {
		return false
	}
	hint := false
	for _, r := range rows[last+1:] {
		hint = hint || strings.Contains(r, "? for shortcuts")
	}
	if !hint {
		return false
	}
	for _, r := range rows {
		if strings.Contains(r, "esc to interrupt") { // mid-turn, or a question
			return false
		}
	}
	return true
}

const composerHint = "› Ask Codex to do anything"

// ComposerHolds reports that text still sits in Codex's composer: typed, but
// not sent. The composer is the "› " row right under its frame's top edge
// (a rule, or a shaded blank line) and the rows after it up to the bottom
// edge; a sent prompt goes into the history above, also as "› ", but never
// right under an edge. Whitespace is ignored, since Codex wraps a long draft,
// and only the start of text's first line is compared.
func ComposerHolds(rows []string, text string) bool {
	want := []rune(squash(firstLine(text)))
	if len(want) == 0 {
		return false
	}
	if len(want) > holdCompare {
		want = want[:holdCompare]
	}
	for i := len(rows) - 1; i >= 1; i-- {
		if !strings.HasPrefix(rows[i], "› ") || !isEdge(rows[i-1]) {
			continue
		}
		if strings.TrimSpace(rows[i]) == composerHint {
			return false // the empty composer's placeholder
		}
		draft := strings.TrimPrefix(rows[i], "› ")
		j := i + 1
		for ; j < len(rows) && !isEdge(rows[j]); j++ {
			draft += rows[j]
		}
		// Only the status line and the key hints come after the composer;
		// more than that is the history, with the composer hidden (a dialog).
		after := 0
		for _, r := range rows[min(j+1, len(rows)):] {
			if strings.TrimSpace(r) != "" {
				after++
			}
		}
		return after <= 3 && strings.Contains(squash(draft), string(want))
	}
	return false
}

// holdCompare is how many runes of the draft ComposerHolds compares.
const holdCompare = 24

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s
}

// squash drops every space, so a draft Codex wrapped compares whole.
func squash(s string) string {
	return strings.Join(strings.Fields(s), "")
}

func isEdge(s string) bool {
	s = strings.TrimSpace(s)
	return s == "" || len(s) >= 10*len("─") && strings.Trim(s, "─") == ""
}

// Dialog is the question a Codex dialog on screen asks the operator, "" when
// none of the known ones shows. Only for telling the operator what a session
// waits on; whether ccdash may type is ComposerEmpty's call.
func Dialog(rows []string) string {
	for i := len(rows) - 1; i >= 0; i-- {
		if !dialogFooter.MatchString(rows[i]) {
			continue
		}
		// The question: the nearest line above that ends in "?", else the
		// first line of the block is as good as any.
		for j := i - 1; j >= 0 && j > i-25; j-- {
			if t := strings.TrimSpace(rows[j]); strings.HasSuffix(t, "?") && !strings.HasPrefix(t, "›") {
				return t
			}
		}
		for j := i - 1; j >= 0 && j > i-25; j-- {
			t := strings.TrimSpace(rows[j])
			if strings.HasSuffix(t, "need review") {
				return t
			}
			if q, _, ok := strings.Cut(t, "? "); ok && !strings.HasPrefix(t, "$") {
				return q + "?"
			}
		}
		return "Codex"
	}
	return ""
}

var dialogFooter = regexp.MustCompile(`(?i)^\s*(press )?(enter (to )?(confirm|continue)\b|tab to add notes \|).*\besc\b`)
