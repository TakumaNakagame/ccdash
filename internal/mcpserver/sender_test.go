package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/TakumaNakagame/ccdash/internal/store"
)

// TestSenderMode: --sender offers its seven tools only, without host and
// in the sender's words, refuses the rest before reaching the store, and
// fits the instructions limit.
func TestSenderMode(t *testing.T) {
	s := New(store.NewSender("http://127.0.0.1:1", "ccdx_tok"), "test", false).WithSender("duet")
	var names []string
	for _, tl := range s.tools() {
		names = append(names, tl["name"].(string))
		b, _ := json.Marshal(tl)
		if strings.Contains(string(b), `"host"`) || strings.Contains(string(b), "SendMessage") || strings.Contains(string(b), "calling session") {
			t.Errorf("%s still speaks to a session: %s", tl["name"], b)
		}
		if d, _ := tl["description"].(string); len([]rune(d)) > DescriptionMax {
			t.Errorf("%s: description over DescriptionMax", tl["name"])
		}
	}
	if strings.Join(names, ",") != strings.Join(senderToolNames, ",") {
		t.Errorf("tools = %v", names)
	}
	for _, name := range []string{"set_status", "stop_session", "resume_session", "adopt_session", "mark_seen", "list_tasks", "add_task", "schedule_restart", "open_file", "list_hosts"} {
		if _, err := s.call(context.Background(), name, nil); err == nil || !strings.Contains(err.Error(), "not available") {
			t.Errorf("%s = %v, want refused", name, err)
		}
	}
	if s.self() != "sender:duet" {
		t.Errorf("self = %q", s.self())
	}
	for _, links := range []bool{false, true} {
		ins := senderInstructions("duet", links)
		if n := chars(ins); n > InstructionsMax {
			t.Errorf("instructions %d characters", n)
		}
		if strings.Contains(ins, "Status rule") || !strings.Contains(ins, `"duet"`) {
			t.Errorf("instructions = %q", ins)
		}
	}
	// The originals are not changed by the sender copies.
	for _, tl := range writeTools {
		if tl["name"] == "start_session" {
			if _, ok := tl["inputSchema"].(map[string]any)["properties"].(map[string]any)["host"]; !ok {
				t.Error("start_session lost host for ordinary sessions")
			}
		}
	}
}
