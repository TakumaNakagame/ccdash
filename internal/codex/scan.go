package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Discovered is one Codex session found on disk.
type Discovered struct {
	SessionID string
	Cwd       string
	Path      string
	Title     string // the first prompt, as typed
	Model     string
	// Exec: a `codex exec` run (Codex's counterpart of `claude -p`).
	Exec       bool
	LastEntry  time.Time
	Prompts    int // how many prompts were typed
	LastPrompt time.Time
	// Busy: the newest turn started and has not ended. Only meaningful
	// while the process lives — a killed codex leaves it true.
	Busy bool
}

// Scan lists the sessions under <home>/sessions (home "" = Home()).
// Subagents' rollouts are left out: they are part of their parent's work.
func Scan(ctx context.Context, home string) ([]Discovered, error) {
	if home == "" {
		h, err := Home()
		if err != nil {
			return nil, err
		}
		home = h
	}
	var out []Discovered
	err := filepath.WalkDir(filepath.Join(home, "sessions"), func(path string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil // no Codex here, or a file that just went away
			}
			return nil
		}
		if d.IsDir() || !IsRollout(path) {
			return nil
		}
		if x, ok := read(path); ok {
			out = append(out, x)
		}
		return nil
	})
	return out, err
}

// cached remembers a file's reading and how far it went: a scan reads only
// what was appended since the last one.
type cached struct {
	offset int64
	skip   bool
	d      Discovered
	st     Status
}

var (
	cacheMu sync.Mutex
	cache   = map[string]cached{}
)

func read(path string) (Discovered, bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return Discovered{}, false
	}
	cacheMu.Lock()
	c := cache[path]
	cacheMu.Unlock()
	if fi.Size() < c.offset { // rewritten
		c = cached{}
	}
	if fi.Size() > c.offset {
		if err := c.advance(path); err != nil {
			return Discovered{}, false
		}
		cacheMu.Lock()
		cache[path] = c
		cacheMu.Unlock()
	}
	d := c.d
	d.Path = path
	if d.SessionID == "" {
		d.SessionID = RolloutID(path)
	}
	if d.LastEntry.IsZero() {
		d.LastEntry = fi.ModTime()
	}
	if d.LastPrompt.IsZero() {
		d.LastPrompt = d.LastEntry
	}
	return d, !c.skip
}

func (c *cached) advance(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Seek(c.offset, io.SeekStart); err != nil {
		return err
	}
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		b, err := r.ReadBytes('\n')
		if err != nil { // EOF, or a partial last line: next time
			return nil
		}
		c.offset += int64(len(b))
		c.apply(b)
	}
}

func (c *cached) apply(b []byte) {
	if !bytes.Contains(b, []byte(`"session_meta"`)) && !bytes.Contains(b, []byte(`"event_msg"`)) &&
		!bytes.Contains(b, []byte(`"turn_context"`)) {
		return
	}
	var l line
	if json.Unmarshal(b, &l) != nil {
		return
	}
	ts, _ := time.Parse(time.RFC3339Nano, l.Timestamp)
	switch l.Type {
	case "session_meta":
		if c.d.SessionID != "" { // a fork copies its source's records in
			return
		}
		var m struct {
			ID     string          `json:"id"`
			Cwd    string          `json:"cwd"`
			Source json.RawMessage `json:"source"`
		}
		if json.Unmarshal(l.Payload, &m) != nil {
			return
		}
		c.d.SessionID, c.d.Cwd = m.ID, m.Cwd
		// "cli", "exec", "vscode" …; an object for a subagent.
		var src string
		if json.Unmarshal(m.Source, &src) != nil && len(m.Source) > 0 {
			c.skip = true
		}
		c.d.Exec = src == "exec"
	case "turn_context":
		var m struct {
			Model  string `json:"model"`
			Effort string `json:"effort"`
		}
		if json.Unmarshal(l.Payload, &m) == nil && m.Model != "" {
			c.d.Model = m.Model
			c.st.Model, c.st.Effort = m.Model, m.Effort
		}
	case "event_msg":
		var e event
		if json.Unmarshal(l.Payload, &e) != nil {
			return
		}
		switch e.Type {
		case "task_started":
			c.d.Busy = true
		case "task_complete", "turn_aborted":
			c.d.Busy = false
		case "item_completed":
			var it item
			if json.Unmarshal(e.Item, &it) != nil {
				return
			}
			if it.Type == "UserMessage" {
				c.d.LastPrompt = ts
				c.d.Prompts++
				if c.d.Title == "" {
					c.d.Title = it.text()
				}
			}
		case "thread_settings_applied": // /model between turns
			var m struct {
				Settings struct {
					Model  string `json:"model"`
					Effort string `json:"reasoning_effort"`
				} `json:"thread_settings"`
			}
			if json.Unmarshal(l.Payload, &m) == nil && m.Settings.Model != "" {
				c.st.Model, c.st.Effort = m.Settings.Model, m.Settings.Effort
			}
			return
		case "token_count":
			var m struct {
				Info *struct {
					Last struct {
						Total int64 `json:"total_tokens"`
					} `json:"last_token_usage"`
					Window int64 `json:"model_context_window"`
				} `json:"info"`
				Limits *struct {
					Primary   *Limit `json:"primary"`
					Secondary *Limit `json:"secondary"`
				} `json:"rate_limits"`
			}
			if json.Unmarshal(l.Payload, &m) != nil {
				return
			}
			if m.Info != nil {
				c.st.ContextUsed, c.st.ContextWindow = m.Info.Last.Total, m.Info.Window
			}
			if m.Limits != nil {
				c.st.Limits = nil
				for _, x := range []*Limit{m.Limits.Primary, m.Limits.Secondary} {
					if x != nil {
						c.st.Limits = append(c.st.Limits, *x)
					}
				}
			}
			return
		default:
			return // not activity
		}
		if !ts.IsZero() {
			c.d.LastEntry = ts
		}
	}
}
