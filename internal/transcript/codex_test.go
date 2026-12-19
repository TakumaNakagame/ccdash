package transcript

import (
	"testing"

	"github.com/TakumaNakagame/ccdash/internal/codex"
)

// TestCodexRollout: a Codex record reads like a Claude transcript — typed
// prompts, replies, tool calls — without the injected context, and the
// replies once.
func TestCodexRollout(t *testing.T) {
	const path = "../codex/testdata/rollout-2026-12-19T16-11-56-01a28d24-9d59-7582-b7b6-c479a2ff4a6b.jsonl"
	codex.Unknown()
	full, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []Message{
		{Kind: KindUser, Text: "カットを選んで", UUID: "u1"},
		{Kind: KindToolUse, Tool: "Bash", ToolInput: "ls -la && false", UUID: "exec-1"},
		{Kind: KindToolResult, Text: "total 0\n", IsError: true, UUID: "exec-1-result"},
		{Kind: KindToolUse, Tool: "mcp__ccdash__set_status", UUID: "c0"},
		{Kind: KindToolResult, Text: "ok", UUID: "c0-result"},
		{Kind: KindToolUse, Tool: "FutureTool", UUID: "f1"},
		{Kind: KindToolResult, UUID: "f1-result"},
		{Kind: KindAssistant, Text: "選びました", UUID: "m3"},
	}
	if len(full) != len(want) {
		t.Fatalf("%d messages, want %d: %+v", len(full), len(want), full)
	}
	for i, w := range want {
		g := full[i]
		if g.Kind != w.Kind || g.Text != w.Text || g.Tool != w.Tool || g.ToolInput != w.ToolInput || g.IsError != w.IsError || g.UUID != w.UUID || g.Timestamp.IsZero() {
			t.Errorf("%d: %+v, want %+v", i, g, w)
		}
	}
	if u := codex.Unknown(); u["FutureTool"] != 1 || len(u) != 1 {
		t.Errorf("unknown kinds = %v", u)
	}
	// A tail smaller than the conversation starts at a whole entry and
	// keeps its end; size stays the file's.
	data, _, size, err := TailBytes(path, 400)
	if err != nil || len(data) > 400 || size < 2000 {
		t.Fatalf("tail: %d bytes, size %d, %v", len(data), size, err)
	}
	if ms := ParseBytes(data); len(ms) == 0 || ms[len(ms)-1].Text != "選びました" {
		t.Errorf("tail = %+v", ms)
	}
}
