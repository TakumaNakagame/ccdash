package tui

import (
	"context"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	mdl "github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/views"
)

func viewModel(t *testing.T) *model {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	m := newModel(context.Background(), nil, RemoteInfo{})
	m.width, m.height = 120, 40
	m.allSessions = []mdl.Session{
		{SessionID: "w", Title: "work one", Project: "alpha", Repo: "ra"},
		{SessionID: "k", Title: "its child", Parent: "w", Repo: "ra"},
		{SessionID: "h", Title: "home one", Project: "beta", Repo: "rb", Attention: mdl.AttentionNeedsYou},
	}
	m.setViews([]views.View{
		{ID: "v1", Name: "Work", Color: "#6366f1", Projects: []string{"alpha"}, Ord: 1, UpdatedAt: 1},
		{ID: "v2", Name: "Home", Color: "#10b981", Rest: true, Ord: 2, UpdatedAt: 1},
	})
	m.applyGroupFilter()
	return m
}

func shownIDs(m *model) []string {
	var out []string
	for _, s := range m.sessions {
		out = append(out, s.SessionID)
	}
	slices.Sort(out)
	return out
}

func TestViewNarrows(t *testing.T) {
	m := viewModel(t)
	if got := shownIDs(m); len(got) != 3 {
		t.Fatalf("all: %v", got)
	}
	m.handleKey(tea.KeyPressMsg{Code: 'v', Text: "v"})
	m.handleKey(tea.KeyPressMsg{Code: 'j', Text: "j"})
	m.handleKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	if got := shownIDs(m); !slices.Equal(got, []string{"k", "w"}) {
		t.Fatalf("Work: %v", got)
	}
	if g := m.uniqueGroups(); slices.Contains(g, "rb") {
		t.Errorf("a tab of another View: %v", g)
	}
	if h := m.viewHeader(); !strings.Contains(h, "Work") || !strings.Contains(h, "ほか 要対応 1") {
		t.Errorf("header %q", h)
	}
	if loadViewChoice() != "v1" {
		t.Error("the choice was not kept")
	}
	m.tasks.Tasks = []mdl.Task{{ID: 1, Project: "alpha", Bucket: "today"}, {ID: 2, Project: "beta", Bucket: "today"}, {ID: 3, Bucket: "today"}}
	if rows := m.taskRows(); len(rows) != 2 {
		t.Errorf("task rows: %+v", rows)
	}
	if p := m.viewProject(); p != "alpha" {
		t.Errorf("new sessions join %q", p)
	}
	// Deleted elsewhere: everything again, not an empty list.
	m.setViews(nil)
	m.applyGroupFilter()
	if got := shownIDs(m); len(got) != 3 {
		t.Errorf("after the View went: %v", got)
	}
}

func TestViewProjectOrder(t *testing.T) {
	m := viewModel(t)
	m.viewDefs[0].Projects = []string{"alpha", "gamma"}
	m.viewSel = "v1"
	ps := []mdl.Project{{Name: "alpha", Sessions: 1}, {Name: "beta", Sessions: 1}, {Name: "gamma", Sessions: 1}}
	if got := m.visibleStep(ps, "alpha", 1); !slices.Equal(got, []string{"beta", "gamma", "alpha"}) {
		t.Errorf("down: %v", got)
	}
	if got := m.visibleStep(ps, "gamma", -1); !slices.Equal(got, []string{"gamma", "alpha", "beta"}) {
		t.Errorf("up: %v", got)
	}
	if got := m.visibleStep(ps, "gamma", 1); got != nil {
		t.Errorf("past the end: %v", got)
	}
}

// A jump to a session in another View (the children window's enter) keeps
// the View, like a link in the portal: the session joins the list until
// another View is picked.
func TestJumpKeepsView(t *testing.T) {
	m := viewModel(t)
	m.pickView("v1")
	_ = m.jumpToSession("h", "#3")
	if m.viewSel != "v1" {
		t.Fatalf("the View changed to %q", m.viewSel)
	}
	if got := shownIDs(m); !slices.Equal(got, []string{"h", "k", "w"}) {
		t.Fatalf("list %v", got)
	}
	if m.currentSessionID() != "h" || !strings.Contains(m.flash, "Work") {
		t.Errorf("selected %q, flash %q", m.currentSessionID(), m.flash)
	}
	m.pickView("v2")
	m.pickView("v1")
	if got := shownIDs(m); !slices.Equal(got, []string{"k", "w"}) {
		t.Errorf("after picking a View again: %v", got)
	}
}

// The View changes only when it is picked (`v`): moving around, the tabs,
// the help, a search, folding and the children window leave it alone.
func TestKeysKeepView(t *testing.T) {
	m := viewModel(t)
	m.pickView("v1")
	keys := []tea.KeyPressMsg{
		{Code: 'j', Text: "j"}, {Code: 'k', Text: "k"}, {Code: tea.KeyTab}, {Code: tea.KeyTab, Mod: tea.ModShift},
		{Code: 'l', Text: "l"}, {Code: 'h', Text: "h"},
		{Code: '?', Text: "?"}, {Code: tea.KeyEscape},
		{Code: '/', Text: "/"}, {Code: 'w', Text: "w"}, {Code: tea.KeyEscape},
		{Code: 'z', Text: "z"}, {Code: 'Z', Text: "Z"}, {Code: tea.KeyEscape},
		{Code: 'm', Text: "m"}, {Code: tea.KeyEscape},
		{Code: 'v', Text: "v"}, {Code: tea.KeyEscape}, // the window opened and closed without a pick
	}
	for _, k := range keys {
		m.handleKey(k)
		if m.viewSel != "v1" {
			t.Fatalf("after %q the View is %q", k.String(), m.viewSel)
		}
	}
}
