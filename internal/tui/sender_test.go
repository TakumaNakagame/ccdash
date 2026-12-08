package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/TakumaNakagame/ccdash/internal/transcript"
)

// TestSenderMark: a prompt an outside sender typed carries its label on
// the USER row (0013); the others stay plain.
func TestSenderMark(t *testing.T) {
	msgs := transcript.ParseBytes([]byte(`{"type":"user","uuid":"u1","timestamp":"2026-12-09T10:00:00Z","message":{"role":"user","content":"A で進めて"}}
{"type":"user","uuid":"u2","timestamp":"2026-12-09T10:01:00Z","message":{"role":"user","content":"自分で打った"}}
`))
	transcript.MarkSenders(msgs, map[string][2]string{"u1": {"ポコ", "#f97316"}})
	lines := tailLines(msgs, 60)
	got := ansi.Strip(strings.Join(lines, "\n"))
	if !strings.Contains(got, "USER · ポコ") || strings.Count(got, "USER") != 2 || strings.Count(got, "ポコ") != 1 {
		t.Errorf("tail =\n%s", got)
	}
}
