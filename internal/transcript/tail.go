package transcript

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/codex"
)

// rolloutFactor: a Codex rollout holds each message about twice plus token
// counts and instructions, so a tail of it reads this many times the budget
// to end up with about as much conversation.
const rolloutFactor = 4

// tailReach: how much conversation a tail may hold beyond its budget while
// it looks for something that was said. A turn of large tool results can put
// the prompt it answers far back; past this the tool calls have to do.
const tailReach = 1 << 20

// Tail is the end of a transcript as the viewers read it.
type Tail struct {
	Data  []byte // JSONL, conversation entries only, oldest first
	Mtime time.Time
	Size  int64 // the file's own (clients compare it to see changes)
	Whole bool  // Data holds all the conversation there is
}

// TailBytes is ReadTail for callers that don't care whether it is whole.
func TailBytes(path string, budget int64) (data []byte, mtime time.Time, size int64, err error) {
	t, err := ReadTail(path, budget)
	return t.Data, t.Mtime, t.Size, err
}

// ReadTail returns the last whole entries of the transcript at path that fit
// in budget bytes. It is the shared primitive behind LoadTail (the local
// Store) and the server's transcript API (GET
// /api/sessions/{id}/transcript?mode=tail), so a remote TUI sees exactly what
// the local one does.
//
// A plain "last N bytes" is not enough: Claude Code also writes its own
// bookkeeping to the file (api-request-blob repeats what was sent, images
// included; instructions, tool lists…), and one such line, or one prompt
// with a screenshot, can be larger than the budget. The chat then said there
// were no messages while claude was working. So:
//
//   - only conversation entries are returned and counted (isConversation);
//   - the window reaches back past the budget, entry by entry, until it
//     holds something that was said (a prompt or a reply), up to tailReach;
//     beyond that it goes on only until it holds anything a viewer draws.
//
// An empty Data therefore means there is nothing to show at all.
//
// A Codex rollout comes back converted to the same shape.
func ReadTail(path string, budget int64) (Tail, error) {
	if budget <= 0 {
		budget = 256 * 1024
	}
	f, err := os.Open(path)
	if err != nil {
		return Tail{}, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return Tail{}, err
	}
	t := Tail{Mtime: fi.ModTime(), Size: fi.Size()}
	rollout := codex.IsRollout(path)
	// A subagent's own file is all sidechain; in a session's file those
	// entries are not part of its chat.
	sidechain := filepath.Base(filepath.Dir(path)) == "subagents"
	// Twice the budget: bookkeeping is about half of a transcript.
	read := budget * 2
	if rollout {
		read = budget * rolloutFactor
	}
	for {
		start := max(fi.Size()-read, 0)
		raw := make([]byte, fi.Size()-start)
		n, err := f.ReadAt(raw, start)
		if err != nil && err != io.EOF {
			return t, err
		}
		raw = raw[:n]
		if start > 0 {
			// The first line may be cut by the seek.
			if i := bytes.IndexByte(raw, '\n'); i >= 0 {
				raw = raw[i+1:]
			} else {
				raw = nil
			}
		}
		if rollout {
			raw = codex.Convert(raw)
		}
		data, all, enough := window(raw, budget, sidechain)
		if enough || start == 0 {
			t.Data, t.Whole = data, all && start == 0
			return t, nil
		}
		read *= 4
	}
}

// window picks the conversation entries ReadTail returns from the end of
// raw. all: every one of them is in data. enough: raw need not start earlier.
func window(raw []byte, budget int64, sidechain bool) (data []byte, all, enough bool) {
	var keep [][]byte
	var size int64
	var said, drawn bool
	end := len(raw)
	for end > 0 {
		i := bytes.LastIndexByte(raw[:end-1], '\n') + 1
		line := raw[i:end]
		end = i
		e, ok := parseEntry(line)
		if !ok || !e.isConversation() {
			continue
		}
		n := int64(len(line))
		if size+n > budget && (said || (drawn && size+n > max(budget, tailReach))) {
			return join(keep, size), false, true
		}
		keep = append(keep, line)
		size += n
		s, d := e.shows(sidechain)
		said, drawn = said || s, drawn || d
	}
	return join(keep, size), true, said
}

// join puts the lines, collected newest first, back in file order.
func join(lines [][]byte, size int64) []byte {
	out := make([]byte, 0, size)
	for i := len(lines) - 1; i >= 0; i-- {
		out = append(out, lines[i]...)
	}
	return out
}

// tailEntry is the part of a transcript entry that decides whether a viewer
// shows it.
type tailEntry struct {
	Type       string `json:"type"`
	IsMeta     bool   `json:"isMeta"`
	Sidechain  bool   `json:"isSidechain"`
	Origin     origin `json:"origin"`
	Attachment struct {
		Type   string `json:"type"`
		Origin origin `json:"origin"`
	} `json:"attachment"`
	Message struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

type origin struct {
	Kind string `json:"kind"`
}

func (o origin) human() bool { return o.Kind == "" || o.Kind == "human" }

func parseEntry(line []byte) (e tailEntry, ok bool) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return e, false
	}
	return e, json.Unmarshal(line, &e) == nil
}

// isConversation: the entry kinds a viewer reads (ParseBytes, parseTranscript
// in app.js and in the Android app). A list of what to keep, not of what to
// drop: Claude Code adds bookkeeping kinds, and a new one must not fill the
// window again.
func (e tailEntry) isConversation() bool {
	switch e.Type {
	case "user", "assistant", "system":
		return true
	case "attachment": // a message sent while claude was working
		return e.Attachment.Type == "queued_command"
	}
	return false
}

// shows: said = a prompt or a reply, drawn = anything a viewer draws (a tool
// call too; a tool result alone is not, it belongs to its call).
func (e tailEntry) shows(sidechain bool) (said, drawn bool) {
	if e.Sidechain && !sidechain {
		return false, false
	}
	switch e.Type {
	case "attachment":
		h := e.Attachment.Origin.human()
		return h, h
	case "user":
		if e.IsMeta || !e.Origin.human() {
			return false, false
		}
	case "assistant":
	default:
		return false, false
	}
	isText := func(s string) bool {
		return strings.TrimSpace(s) != "" && (e.Type == "assistant" || !IsNoise(s))
	}
	var text string
	if json.Unmarshal(e.Message.Content, &text) == nil {
		said = isText(text)
		return said, said
	}
	var blocks []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		Thinking string `json:"thinking"`
	}
	if json.Unmarshal(e.Message.Content, &blocks) != nil {
		return false, false
	}
	for _, b := range blocks {
		switch b.Type {
		case "text":
			said = said || isText(b.Text)
		case "image":
			said = true
		case "tool_use":
			drawn = true
		case "thinking":
			drawn = drawn || strings.TrimSpace(b.Thinking) != ""
		}
	}
	return said, said || drawn
}
