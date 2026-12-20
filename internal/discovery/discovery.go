// Package discovery scans ~/.claude/projects/*/*.jsonl to enumerate Claude
// Code sessions that we haven't observed via hooks (yet). Each .jsonl file is
// a session transcript; line 2 carries cwd / sessionId / gitBranch metadata,
// and the first user message gives us a human-readable title.
package discovery

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/redact"
	"github.com/TakumaNakagame/ccdash/internal/transcript"
)

type Discovered struct {
	SessionID      string
	Cwd            string
	GitBranch      string
	Title          string
	TranscriptPath string
	// LastModified is when the session last did something: the newest
	// entry timestamp in the transcript, falling back to the file mtime.
	// Not the mtime itself — `claude --resume` touches the file without
	// adding entries, so merely opening a session would bump it. Drives
	// the active/idle status.
	LastModified time.Time
	// Entrypoint is how claude last ran on this transcript: "cli"
	// (interactive) or "sdk-cli" etc. (`claude -p`); "" if unrecorded.
	Entrypoint string
	// LastPrompt is when the operator last typed a prompt (falls back to
	// LastModified). This is the session's time in the list.
	LastPrompt time.Time
	// Prompts counts the operator-typed prompts, capped at PromptCap
	// (enough to decide when a session is worth an automatic title).
	Prompts int
	// AuthFailedAt is when the turn ended on a login error ("Login
	// expired · Please run /login": Claude Code's API-error entry with
	// error "authentication_failed"), when that entry is the transcript's
	// newest user / assistant message; zero otherwise.
	AuthFailedAt time.Time
}

// PromptCap is where Discovered.Prompts stops counting.
const PromptCap = 2

// Scan walks ~/.claude/projects looking for transcript files. The base
// argument lets callers override the directory for tests; pass "" for the
// default ~/.claude/projects.
func Scan(ctx context.Context, base string) ([]Discovered, error) {
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		base = filepath.Join(home, ".claude", "projects")
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []Discovered
	for _, e := range entries {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(base, e.Name())
		files, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, f := range files {
			if !strings.HasSuffix(f.Name(), ".jsonl") {
				continue
			}
			path := filepath.Join(dir, f.Name())
			d, err := readTranscript(path)
			if err != nil {
				continue
			}
			// Skip our own summarize-spawned sessions; their first user
			// prompt always begins with the marker we inject in
			// internal/summarize.
			if strings.HasPrefix(d.Title, "[ccdash:summary]") {
				continue
			}
			out = append(out, d)
		}
	}
	return out, nil
}

func readTranscript(path string) (Discovered, error) {
	d := Discovered{TranscriptPath: path}
	info, err := os.Stat(path)
	if err != nil {
		return d, err
	}
	t := tailTimes(path, info)
	d.LastModified, d.LastPrompt, d.Entrypoint, d.AuthFailedAt = t.lastEntry, t.lastPrompt, t.entrypoint, t.authFailed
	d.Prompts = countPrompts(path, info.Size())

	f, err := os.Open(path)
	if err != nil {
		return d, err
	}
	defer f.Close()

	// Use a generous buffer because individual JSONL lines can be large
	// (tool results, base64 thinking blocks, etc.).
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)

	// A session started with a slash command or skill ("/new-project
	// #31 …") has no plain typed prompt until later — maybe never. Its
	// first invocation is the title when no typed prompt turns up.
	var cmdTitle string
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		// Cheap pre-check before json.Unmarshal: every interesting line we read
		// here has a top-level "type" or "sessionId" field.
		applyLine(line, &d)
		if d.SessionID != "" && d.Title != "" {
			break
		}
		if cmdTitle == "" {
			cmdTitle = commandTitle(line)
		}
	}
	if err := sc.Err(); err != nil && !errors.Is(err, io.EOF) {
		return d, fmt.Errorf("scan %s: %w", path, err)
	}
	if d.Title == "" {
		d.Title = cmdTitle
	}
	if d.SessionID == "" {
		// Fall back to filename — Claude names transcripts <session_id>.jsonl.
		base := strings.TrimSuffix(filepath.Base(path), ".jsonl")
		d.SessionID = base
	}
	return d, nil
}

// tailCache memoizes the tail scan per transcript: discovery rescans
// every ~10 s and most files haven't changed since the last pass.
var (
	tailMu    sync.Mutex
	tailCache = map[string]tailEntry{}
)

type tailEntry struct {
	size       int64
	mtime      time.Time
	lastEntry  time.Time
	lastPrompt time.Time
	entrypoint string
	authFailed time.Time
	connLost   time.Time
}

// tailTimes returns the newest entry timestamp and the newest real user
// prompt timestamp in the transcript (plus the entrypoint and a trailing
// login error), reading only its tail (transcripts can be tens of MB).
// lastEntry falls back to the mtime, lastPrompt to lastEntry, when not
// found.
func tailTimes(path string, info os.FileInfo) tailEntry {
	tailMu.Lock()
	c, ok := tailCache[path]
	tailMu.Unlock()
	if ok && c.size == info.Size() && c.mtime.Equal(info.ModTime()) {
		return c
	}
	c = scanTail(path, info.Size())
	c.size, c.mtime = info.Size(), info.ModTime()
	if c.lastEntry.IsZero() {
		c.lastEntry = info.ModTime()
	}
	if c.lastPrompt.IsZero() {
		c.lastPrompt = c.lastEntry
	}
	tailMu.Lock()
	tailCache[path] = c
	tailMu.Unlock()
	return c
}

// promptCache remembers, per transcript, how far countPrompts has read and
// how many prompts it saw, so each tick only reads what was appended —
// and nothing at all once the count reached PromptCap.
var promptCache = map[string]promptEntry{}

type promptEntry struct {
	offset  int64
	prompts int
}

// countPrompts returns how many operator-typed prompts the transcript
// holds, up to PromptCap, reading only complete lines past the cached
// offset.
func countPrompts(path string, size int64) int {
	tailMu.Lock()
	c := promptCache[path]
	tailMu.Unlock()
	if c.prompts >= PromptCap || size == c.offset {
		return c.prompts
	}
	if size < c.offset { // rewritten
		c = promptEntry{}
	}
	f, err := os.Open(path)
	if err != nil {
		return c.prompts
	}
	defer f.Close()
	if _, err := f.Seek(c.offset, io.SeekStart); err != nil {
		return c.prompts
	}
	r := bufio.NewReaderSize(f, 1<<20)
	for c.prompts < PromptCap {
		line, err := r.ReadBytes('\n')
		if err != nil { // EOF or a partial last line: read it next time
			break
		}
		c.offset += int64(len(line))
		if _, prompt := lineTimes(line); prompt {
			c.prompts++
		}
	}
	tailMu.Lock()
	promptCache[path] = c
	tailMu.Unlock()
	return c.prompts
}

// scanTail reads growing windows from the end of the file until it has
// seen both an entry timestamp and a real prompt (a long tool run after
// the last prompt can be megabytes). Capped at 16 MiB.
func scanTail(path string, size int64) (t tailEntry) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sawMessage := false
	for win := int64(64 << 10); ; win *= 4 {
		off := size - win
		if off < 0 {
			off = 0
		}
		buf := make([]byte, size-off)
		if _, err := f.ReadAt(buf, off); err != nil && !errors.Is(err, io.EOF) {
			return
		}
		lines := strings.Split(string(buf), "\n")
		if off > 0 {
			lines = lines[1:] // first line is likely cut mid-way
		}
		t.lastEntry, t.lastPrompt, t.entrypoint, t.authFailed, t.connLost = time.Time{}, time.Time{}, "", time.Time{}, time.Time{}
		sawMessage = false
		for i := len(lines) - 1; i >= 0 && t.lastPrompt.IsZero(); i-- {
			if t.entrypoint == "" {
				t.entrypoint = entrypointOf(lines[i])
			}
			ts, prompt := lineTimes([]byte(lines[i]))
			if ts.IsZero() {
				continue
			}
			if !sawMessage && isMessageLine(lines[i]) {
				sawMessage = true
				if AuthFailedLine(lines[i]) {
					t.authFailed = ts
				}
				if ConnLostLine(lines[i]) {
					t.connLost = ts
				}
			}
			if t.lastEntry.IsZero() {
				t.lastEntry = ts
			}
			if prompt {
				t.lastPrompt = ts
			}
		}
		if !t.lastPrompt.IsZero() || off == 0 || win >= 16<<20 {
			return
		}
	}
}

// isMessageLine reports whether a transcript line is a user or assistant
// message (not a summary, a system entry or other bookkeeping).
func isMessageLine(line string) bool {
	return strings.Contains(line, `"type":"assistant"`) || strings.Contains(line, `"type":"user"`)
}

// AuthFailedLine reports whether a transcript line is Claude Code's
// API-error entry for a login that no longer works ("Login expired ·
// Please run /login", "OAuth token revoked · …", "Not logged in · …").
func AuthFailedLine(line string) bool {
	return strings.Contains(line, `"isApiErrorMessage":true`) &&
		strings.Contains(line, `"error":"authentication_failed"`)
}

// ConnLostLine reports whether a transcript line is Claude Code's API-error
// entry for a connection that dropped ("API Error: Connection lost
// mid-response. …") — the network went away under the turn (a dock swap,
// Wi-Fi ⇄ wired, sleep, a VPN reconnect), not something the session did.
func ConnLostLine(line string) bool {
	return strings.Contains(line, `"isApiErrorMessage":true`) &&
		strings.Contains(line, `"apiError":"connection_failed"`)
}

// entrypointOf pulls the "entrypoint" field out of a transcript line
// without decoding the rest of it.
func entrypointOf(line string) string {
	const key = `"entrypoint":"`
	i := strings.Index(line, key)
	if i < 0 {
		return ""
	}
	v := line[i+len(key):]
	if j := strings.IndexByte(v, '"'); j >= 0 {
		return v[:j]
	}
	return ""
}

// lineTimes parses one transcript line: its timestamp, and whether it is
// a prompt the operator actually typed — a main-thread user turn with
// text that isn't Claude Code boilerplate (tool results, meta entries,
// local-command output and sidechain turns don't count).
func lineTimes(line []byte) (time.Time, bool) {
	var e struct {
		Type        string    `json:"type"`
		Timestamp   time.Time `json:"timestamp"`
		IsMeta      bool      `json:"isMeta"`
		IsSidechain bool      `json:"isSidechain"`
		Message     struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &e) != nil || e.Timestamp.IsZero() {
		return time.Time{}, false
	}
	if e.Type != "user" || e.IsMeta || e.IsSidechain || len(e.Message.Content) == 0 {
		return e.Timestamp, false
	}
	return e.Timestamp, hasTypedText(e.Message.Content)
}

// hasTypedText reports whether a user message content (a string, or an
// array of blocks) carries operator-typed text.
func hasTypedText(content json.RawMessage) bool {
	if content[0] == '"' {
		var s string
		return json.Unmarshal(content, &s) == nil && strings.TrimSpace(s) != "" && !transcript.IsNoise(s)
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &blocks) != nil {
		return false
	}
	for _, b := range blocks {
		if b.Type == "text" && strings.TrimSpace(b.Text) != "" && !transcript.IsNoise(b.Text) {
			return true
		}
	}
	return false
}

// applyLine pulls metadata or a title out of a single transcript line.
func applyLine(line []byte, d *Discovered) {
	// Try the metadata shape first (system/bridge_status carries cwd etc.).
	var meta struct {
		Type      string          `json:"type"`
		SessionID string          `json:"sessionId"`
		Cwd       string          `json:"cwd"`
		GitBranch string          `json:"gitBranch"`
		Message   json.RawMessage `json:"message"`
		// Injected turns (a skill's body, a subagent's prompt) aren't
		// what the operator typed.
		IsMeta      bool `json:"isMeta"`
		IsSidechain bool `json:"isSidechain"`
	}
	if err := json.Unmarshal(line, &meta); err != nil {
		return
	}
	if meta.SessionID != "" && d.SessionID == "" {
		d.SessionID = meta.SessionID
	}
	if meta.Cwd != "" && d.Cwd == "" {
		d.Cwd = meta.Cwd
	}
	if meta.GitBranch != "" && d.GitBranch == "" {
		d.GitBranch = meta.GitBranch
	}
	if meta.Type == "user" && !meta.IsMeta && !meta.IsSidechain && d.Title == "" && len(meta.Message) > 0 {
		d.Title = extractUserText(meta.Message)
	}
}

// extractUserText pulls the first plain-text user prompt out of a "user"
// message. It deliberately ignores tool_result content entries (which appear
// as arrays) so we get the human-typed prompt rather than command output.
func extractUserText(msg json.RawMessage) string {
	var m struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(msg, &m); err != nil {
		return ""
	}
	if m.Role != "user" {
		return ""
	}
	// Content can be a string (typed prompt) or an array of blocks
	// (tool_result etc.).
	if len(m.Content) > 0 && m.Content[0] == '"' {
		var s string
		if err := json.Unmarshal(m.Content, &s); err == nil {
			return cleanTitle(s)
		}
	}
	return ""
}

var (
	commandName = regexp.MustCompile(`<command-name>([^<]*)</command-name>`)
	commandArgs = regexp.MustCompile(`(?s)<command-args>(.*?)</command-args>`)
)

// commandTitle returns "/name args" for a main-thread user turn that is a
// slash-command or skill invocation, as the portal's chat shows it; "" for
// anything else.
func commandTitle(line []byte) string {
	var e struct {
		Type        string `json:"type"`
		IsMeta      bool   `json:"isMeta"`
		IsSidechain bool   `json:"isSidechain"`
		Message     struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &e) != nil || e.Type != "user" || e.IsMeta || e.IsSidechain ||
		e.Message.Role != "user" || len(e.Message.Content) == 0 || e.Message.Content[0] != '"' {
		return ""
	}
	var s string
	if json.Unmarshal(e.Message.Content, &s) != nil {
		return ""
	}
	m := commandName.FindStringSubmatch(s)
	if m == nil || strings.TrimSpace(m[1]) == "" {
		return ""
	}
	name := strings.TrimSpace(m[1])
	if !strings.HasPrefix(name, "/") {
		name = "/" + name
	}
	if a := commandArgs.FindStringSubmatch(s); a != nil {
		if args := strings.TrimSpace(a[1]); args != "" {
			name += " " + args
		}
	}
	// First line only, secrets masked — like a typed prompt's title.
	if i := strings.IndexByte(name, '\n'); i >= 0 {
		name = name[:i]
	}
	return redact.String(strings.TrimSpace(name))
}

// CleanTitle is the title a typed prompt gives a session: its first line,
// pasted-content markers dropped, secrets masked; "" for text Claude Code
// injects as a user turn. The hook path uses it so a new session is titled
// at its first prompt instead of at the next discovery scan.
func CleanTitle(s string) string { return cleanTitle(s) }

var pastedMarker = regexp.MustCompile(`</?pasted_content id="[^"]*">`)

func cleanTitle(s string) string {
	s = strings.TrimSpace(s)
	// Skip text Claude Code injects as a "user" turn: slash command
	// wrappers ("<command-name>…"), local-command output and its caveat,
	// system reminders. The next real prompt becomes the title instead.
	if transcript.IsNoise(s) {
		return ""
	}
	// Claude Code wraps pasted text in <pasted_content id="…"> …
	// </pasted_content id="…">; the markers are not part of the prompt.
	s = strings.TrimSpace(pastedMarker.ReplaceAllString(s, ""))
	// First line, collapsed.
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	// The transcript may contain prompts that pasted in API keys / tokens
	// when the user was debugging an integration; mask before persisting
	// the result as a session title.
	return redact.String(strings.TrimSpace(s))
}

// AuthFailedAt is Discovered.AuthFailedAt for one transcript: when its
// newest message is the login error, else zero.
func AuthFailedAt(path string) time.Time {
	info, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return tailTimes(path, info).authFailed
}

// ConnLostAt is when the transcript's newest message is the lost-connection
// error (ConnLostLine), else zero.
func ConnLostAt(path string) time.Time {
	info, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return tailTimes(path, info).connLost
}

// Interrupted reports whether the newest message of the transcript is the
// operator stopping the turn (Esc): Claude Code then writes "[Request
// interrupted by user…]" and fires no Stop hook, so the row still says
// active.
func Interrupted(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	off := max(fi.Size()-256<<10, 0)
	b, err := io.ReadAll(io.NewSectionReader(f, off, fi.Size()-off))
	if err != nil {
		return false
	}
	lines := bytes.Split(b, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		var e struct {
			Type    string `json:"type"`
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(lines[i], &e) != nil || e.Type != "user" && e.Type != "assistant" {
			continue
		}
		return e.Type == "user" && bytes.Contains(e.Message.Content, []byte("[Request interrupted by user"))
	}
	return false
}
