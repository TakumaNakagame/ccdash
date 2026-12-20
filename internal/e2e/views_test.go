package e2e

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

type viewList struct {
	Views []struct {
		Name     string   `json:"name"`
		Projects []string `json:"projects"`
		Deleted  bool     `json:"deleted"`
	} `json:"views"`
}

func (l viewList) projects(name string) string {
	for _, v := range l.Views {
		if v.Name == name && !v.Deleted {
			return strings.Join(v.Projects, ",")
		}
	}
	return "(none)"
}

// A View made on the hub reaches both collectors; a session on one narrows
// by it through ccdash mcp and renames a project; the hub and the other
// machine follow.
func TestFlowViews(t *testing.T) {
	t.Parallel()
	h := newHub(t)
	a := newStack(t, joined(h, "view-a"))
	b := newStack(t, joined(h, "view-b"))
	h.online(a.deviceID)
	h.online(b.deviceID)
	_, in := a.idleSession("work in the view", map[string]any{"project": "alpha"})
	_, out := a.idleSession("something else", nil)
	eventually(t, 10*time.Second, "the session's project", func() bool {
		r := a.rawSession(in)
		return r != nil && r["project"] == "alpha"
	})
	if code, body := h.do(http.MethodPost, "/api/views", map[string]any{"name": "Work", "projects": []string{"alpha"}}); code != http.StatusOK {
		t.Fatalf("POST /api/views: %d %s", code, body)
	}
	for _, s := range []*stack{a, b} {
		eventually(t, 20*time.Second, "the view on a collector", func() bool {
			var l viewList
			s.getJSON("/api/views", &l)
			return l.projects("Work") == "alpha"
		})
	}
	key, id := a.idleSession("organizer", nil)
	a.runTurn(key, id, mcpCall("list_sessions", map[string]any{"view": "Work"}))
	eventually(t, 15*time.Second, "list_sessions within the view", func() bool { return strings.Contains(a.transcriptText(id), in) })
	if strings.Contains(a.transcriptText(id), out) {
		t.Error("the view let another session through")
	}
	a.runTurn(key, id, mcpCall("rename_project", map[string]any{"from": "alpha", "to": "alpha2"}))
	eventually(t, 20*time.Second, "the other machine follows the rename", func() bool {
		var l viewList
		b.getJSON("/api/views", &l)
		return l.projects("Work") == "alpha,alpha2"
	})
}

// v picks a View in the TUI, n in its window makes one, and the choice is
// there again after a restart.
func TestTUIViews(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.idleSession("tui view work", map[string]any{"project": "alpha"})
	s.idleSession("tui view other", map[string]any{"project": "beta"})
	p := s.openTUI()
	p.see("tui view work", "tui view other")
	p.press("v")
	p.see("n new")
	p.press("n", "F", "o", "c", "u", "s", "\r")
	p.see("[ ] alpha", "[ ] beta")
	for !strings.Contains(lineWith(p.screen(), "[x]"), "alpha") { // the list's order is the projects'
		p.press(" ")
		p.see("[x]")
		if strings.Contains(lineWith(p.screen(), "[x]"), "alpha") {
			break
		}
		p.press(" ", "j")
	}
	p.press("\r")
	p.see("Focus")
	p.press("j", "\r")
	p.see("[Focus]", "tui view work")
	eventually(t, 5*time.Second, "the other session is hidden", func() bool { return !strings.Contains(p.screen(), "tui view other") })
	p2 := s.openTUI()
	p2.see("[Focus]", "tui view work")
}

func lineWith(screen, what string) string {
	for _, l := range strings.Split(screen, "\n") {
		if strings.Contains(l, what) {
			return l
		}
	}
	return ""
}
