package codex

import (
	"bytes"
	"encoding/json"
	"strings"
	"sync"
)

// line is one rollout record. Two kinds carry the conversation:
// event_msg / item_completed (what the person typed, commands, file
// changes, MCP calls — already in display form) and event_msg /
// task_started | task_complete | turn_aborted (the turn's edges).
// response_item records repeat the same things in the model API's shape,
// with injected instructions mixed in, so they are not read.
type line struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

type event struct {
	Type   string          `json:"type"`
	TurnID string          `json:"turn_id"`
	Item   json.RawMessage `json:"item"`
}

type item struct {
	Type    string `json:"type"`
	ID      string `json:"id"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	SummaryText []string `json:"summary_text"` // Reasoning
	// CommandExecution
	Command  []string `json:"command"`
	Output   string   `json:"aggregated_output"`
	ExitCode *int     `json:"exit_code"`
	Status   string   `json:"status"`
	// McpToolCall
	Server    string          `json:"server"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
	Result    json.RawMessage `json:"result"`
	Error     json.RawMessage `json:"error"`
	// FileChange: path → change
	Changes json.RawMessage `json:"changes"`
	// WebSearch
	Query string `json:"query"`
}

// Convert turns rollout JSONL into Claude Code transcript JSONL: user
// prompts, replies, reasoning summaries, and one tool_use + tool_result
// pair per finished tool call. Everything else is dropped; item kinds it
// doesn't know are counted (Unknown).
func Convert(data []byte) []byte {
	var out bytes.Buffer
	for _, raw := range bytes.Split(data, []byte{'\n'}) {
		// Most of a rollout is records we skip: look before parsing.
		if !bytes.Contains(raw, []byte(`"item_completed"`)) {
			continue
		}
		var l line
		if json.Unmarshal(raw, &l) != nil || l.Type != "event_msg" {
			continue
		}
		var e event
		if json.Unmarshal(l.Payload, &e) != nil || e.Type != "item_completed" {
			continue
		}
		var it item
		if json.Unmarshal(e.Item, &it) != nil {
			// A known kind whose fields changed shape: say so too.
			var k struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal(e.Item, &k)
			countUnknown(k.Type + " (unreadable)")
			continue
		}
		for _, entry := range entries(it, l.Timestamp, e.Item) {
			b, err := json.Marshal(entry)
			if err != nil {
				continue
			}
			out.Write(b)
			out.WriteByte('\n')
		}
	}
	return out.Bytes()
}

type obj = map[string]any

func entries(it item, ts string, raw json.RawMessage) []obj {
	user := func(uuid string, content any) obj {
		return obj{"type": "user", "uuid": uuid, "timestamp": ts, "message": obj{"role": "user", "content": content}}
	}
	assistant := func(uuid string, block obj) obj {
		return obj{"type": "assistant", "uuid": uuid, "timestamp": ts, "message": obj{"role": "assistant", "content": []obj{block}}}
	}
	call := func(name string, input any, result string, failed bool) []obj {
		return []obj{
			assistant(it.ID, obj{"type": "tool_use", "id": it.ID, "name": name, "input": input}),
			user(it.ID+"-result", []obj{{"type": "tool_result", "tool_use_id": it.ID, "content": result, "is_error": failed}}),
		}
	}
	switch it.Type {
	case "UserMessage":
		if t := it.text(); t != "" {
			return []obj{user(it.ID, t)}
		}
	case "AgentMessage", "Plan":
		if t := it.text(); t != "" {
			return []obj{assistant(it.ID, obj{"type": "text", "text": t})}
		}
	case "Reasoning":
		if t := strings.TrimSpace(strings.Join(it.SummaryText, "\n\n")); t != "" {
			return []obj{assistant(it.ID, obj{"type": "thinking", "thinking": t})}
		}
	case "CommandExecution":
		failed := it.ExitCode != nil && *it.ExitCode != 0 || it.Status == "failed" || it.Status == "declined"
		return call("Bash", obj{"command": shellCommand(it.Command)}, it.Output, failed)
	case "McpToolCall":
		var res struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		}
		_ = json.Unmarshal(it.Result, &res)
		var parts []string
		for _, c := range res.Content {
			if c.Text != "" {
				parts = append(parts, c.Text)
			}
		}
		failed := len(it.Error) > 0 && string(it.Error) != "null"
		if failed && len(parts) == 0 {
			parts = append(parts, errorText(it.Error))
		}
		return call("mcp__"+it.Server+"__"+it.Tool, object(it.Arguments), strings.Join(parts, "\n"), failed)
	case "FileChange":
		return call("apply_patch", obj{"file_path": strings.Join(changedPaths(it.Changes), ", "), "changes": object(it.Changes)},
			it.Status, it.Status == "failed" || it.Status == "declined")
	case "WebSearch":
		return call("WebSearch", obj{"query": it.Query}, "", false)
	case "EnteredReviewMode", "ExitedReviewMode", "HookPrompt", "Sleep":
		// Nothing to show.
	default:
		countUnknown(it.Type)
		// A tool we have no reading for still shows that it ran.
		if it.ID != "" && it.Type != "" {
			return call(it.Type, object(raw), "", false)
		}
	}
	return nil
}

func (it item) text() string {
	var parts []string
	for _, c := range it.Content {
		switch {
		case c.Text != "":
			parts = append(parts, c.Text)
		case strings.Contains(strings.ToLower(c.Type), "image"):
			parts = append(parts, "[image]")
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

// shellCommand is what the model asked to run: Codex records the argv it
// used, the command wrapped in ["/bin/bash", "-lc", "<command>"].
func shellCommand(argv []string) string {
	if len(argv) == 3 && strings.HasPrefix(argv[1], "-") && strings.HasSuffix(argv[1], "c") {
		return argv[2]
	}
	return strings.Join(argv, " ")
}

// object is raw when it is a JSON object, else an empty one (a tool_use
// input is always an object).
func object(raw json.RawMessage) any {
	if b := bytes.TrimSpace(raw); len(b) > 0 && b[0] == '{' && json.Valid(b) {
		return json.RawMessage(b)
	}
	return obj{}
}

func errorText(raw json.RawMessage) string {
	var e struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &e) == nil && e.Message != "" {
		return e.Message
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

// changedPaths lists a FileChange's files in the record's order.
func changedPaths(raw json.RawMessage) []string {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil
	}
	var out []string
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return out
		}
		var v json.RawMessage
		if dec.Decode(&v) != nil {
			return out
		}
		out = append(out, k.(string))
	}
	return out
}

var (
	unknownMu sync.Mutex
	unknown   = map[string]int{}
)

func countUnknown(kind string) {
	unknownMu.Lock()
	unknown[kind]++
	unknownMu.Unlock()
}

// Unknown returns how often Convert met each item kind it couldn't read
// since the last call, and starts over: the collector logs it, which is how
// a Codex update that changed its records shows.
func Unknown() map[string]int {
	unknownMu.Lock()
	defer unknownMu.Unlock()
	out := unknown
	unknown = map[string]int{}
	return out
}
