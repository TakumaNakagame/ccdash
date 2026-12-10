package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	mdl "github.com/TakumaNakagame/ccdash/internal/model"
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

// TestSenderParentMark: a session an outside sender started (parent
// "sender:<name>", 0014) is marked "↳<label>" in the list — the name until
// the labels have loaded — and stays a plain root of the tree.
func TestSenderParentMark(t *testing.T) {
	m := newModel(context.Background(), nil, RemoteInfo{})
	m.width, m.height = 120, 40
	now := time.Now()
	m.allSessions = []mdl.Session{
		{SessionID: "kid", Num: 7, Title: "duet's job", Parent: "sender:duet", Status: mdl.StatusIdle, FirstSeen: now, LastSeen: now},
		{SessionID: "own", Num: 8, Title: "mine", Status: mdl.StatusIdle, FirstSeen: now, LastSeen: now},
	}
	m.applyGroupFilter()
	deco := func(id string) rowDeco {
		for i, s := range m.sessions {
			if s.SessionID == id {
				return m.decoAt(i)
			}
		}
		t.Fatalf("%s not listed", id)
		return rowDeco{}
	}
	if d := deco("kid"); d.via != "duet" {
		t.Errorf("before the labels: via = %q", d.via)
	}
	if d := deco("own"); d.via != "" {
		t.Errorf("the operator's own session: via = %q", d.via)
	}
	m.senderLabels = map[string]string{"duet": "Duet"}
	if d := deco("kid"); d.via != "Duet" {
		t.Errorf("with the labels: via = %q", d.via)
	}
	if out := ansi.Strip(m.renderSessionsList(80, 40)); !strings.Contains(out, viaMark+"Duet") {
		t.Errorf("list:\n%s", out)
	}
}
