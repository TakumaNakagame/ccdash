package tui

// Views (docs/decisions/0017-views.md): `v` opens a window to pick the View
// the list, the grid and the task pane are narrowed to, and to edit them.
// The Views themselves are shared (Store.Views); which one is picked is
// this machine's own choice, kept in its state dir. The TUI lists one
// collector's sessions, so its counts are that collector's.

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/lipgloss"
	"github.com/mattn/go-runewidth"

	"github.com/TakumaNakagame/ccdash/internal/i18n"
	mdl "github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/paths"
	"github.com/TakumaNakagame/ccdash/internal/views"
)

const viewsPollEvery = 3 * time.Second

type viewsMsg []views.View

type viewMode int

const (
	viewPick viewMode = iota
	viewProjects
	viewNaming
)

// viewWindow is the `v` window's state.
type viewWindow struct {
	open     bool
	mode     viewMode
	sel      int
	scroll   int
	draft    views.View // being edited
	names    []string   // the projects offered for it
	removing bool       // x was pressed: y deletes
}

func viewFile() string {
	dir, err := paths.StateDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "tui-view")
}

// loadViewChoice reads the View picked last on this machine.
func loadViewChoice() string {
	b, err := os.ReadFile(viewFile())
	if s := strings.TrimSpace(string(b)); err == nil && s != "" {
		return s
	}
	return views.All
}

func (m *model) fetchViewsCmd() tea.Cmd {
	return func() tea.Msg {
		vs, err := m.store.Views(m.ctx)
		if err != nil {
			return nil // a collector from before Views
		}
		return viewsMsg(vs)
	}
}

// narrowed reports whether a View limits the list. --group is a narrower
// lock of its own and wins.
func (m *model) narrowed() bool {
	return m.viewSel != "" && m.viewSel != views.All && !m.groupLocked
}

func (m *model) viewIndex() *views.Index { return views.NewIndex(m.viewDefs, m.allSessions) }

// viewSessions is allSessions within the picked View.
func (m *model) viewSessions() []mdl.Session {
	if !m.narrowed() {
		return m.allSessions
	}
	ix := m.viewIndex()
	out := make([]mdl.Session, 0, len(m.allSessions))
	for _, s := range m.allSessions {
		if ix.Has(m.viewSel, s) || s.SessionID == m.viewGuest {
			out = append(out, s)
		}
	}
	return out
}

func (m *model) viewLabel() (name, color string) {
	if v, err := views.Find(m.viewDefs, m.viewSel); err == nil {
		return v.Name, v.Color
	}
	if m.viewSel == views.Unfiled {
		return i18n.T("未分類"), ""
	}
	return i18n.T("すべて"), ""
}

// setViews takes a fresh list. --view names a View, so it is resolved here,
// once the list is known; a View deleted elsewhere falls back to all.
func (m *model) setViews(vs []views.View) {
	m.viewDefs = vs
	if m.viewSel == "" || m.viewSel == views.All || m.viewSel == views.Unfiled {
		return
	}
	v, err := views.Find(vs, m.viewSel)
	if err != nil {
		m.flash = i18n.Tf("View「%s」はありません。すべてを表示します", m.viewSel)
		m.viewSel = views.All
		return
	}
	m.viewSel = v.ID
}

// pickView narrows everything to sel and remembers it.
func (m *model) pickView(sel string) tea.Cmd {
	m.viewSel = sel
	m.viewGuest = ""
	if f := viewFile(); f != "" {
		_ = os.MkdirAll(filepath.Dir(f), 0o700)
		_ = os.WriteFile(f, []byte(sel+"\n"), 0o600)
	}
	sid := m.currentSessionID()
	m.groupFilter = "" // its tab may have nothing in the new View
	m.applyGroupFilter()
	m.selSess = slices.IndexFunc(m.sessions, func(s mdl.Session) bool { return s.SessionID == sid })
	if m.selSess < 0 {
		m.selSess = m.defaultSelectionIdx()
	}
	m.sessScroll, m.tailScroll = 0, 0
	m.tailPath, m.tailMtime = "", time.Time{}
	if m.gridOpen && len(m.gridSessions()) == 0 {
		m.gridOpen = false
		m.closeAllGridLive()
	}
	return m.loadTailCmd()
}

// viewChoices are the rows of the picker: all, the Views, and what no View
// names while no View takes the rest.
func (m *model) viewChoices() []views.View {
	live := views.Live(m.viewDefs)
	out := append([]views.View{{ID: views.All, Name: i18n.T("すべて")}}, live...)
	if len(live) > 0 && !slices.ContainsFunc(live, func(v views.View) bool { return v.Rest }) {
		out = append(out, views.View{ID: views.Unfiled, Name: i18n.T("未分類")})
	}
	return out
}

func (m *model) openViews() {
	m.viewWin = viewWindow{open: true}
	for i, v := range m.viewChoices() {
		if v.ID == m.viewSel {
			m.viewWin.sel = i
		}
	}
}

// editView opens the project list of v (zero = a new View).
func (m *model) editView(v views.View) tea.Cmd {
	v.Projects = slices.Clone(v.Projects)
	m.viewWin = viewWindow{open: true, mode: viewProjects, draft: v, names: slices.Clone(v.Projects)}
	if v.ID == "" {
		m.viewWin.mode = viewNaming
	}
	return func() tea.Msg {
		ps, err := m.store.ListProjects(m.ctx)
		if err != nil {
			return errMsg{err}
		}
		return viewNamesMsg(ps)
	}
}

type viewNamesMsg []mdl.Project

func (m *model) addViewNames(ps []mdl.Project) {
	for _, p := range ps {
		if !slices.Contains(m.viewWin.names, p.Name) {
			m.viewWin.names = append(m.viewWin.names, p.Name)
		}
	}
}

func (m *model) putViewCmd(v views.View) tea.Cmd {
	return func() tea.Msg {
		if _, err := m.store.PutView(m.ctx, v); err != nil {
			return errMsg{err}
		}
		vs, err := m.store.Views(m.ctx)
		if err != nil {
			return errMsg{err}
		}
		return viewsMsg(vs)
	}
}

func (m *model) handleKeyViews(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	w := &m.viewWin
	k := msg.String()
	if k == "ctrl+c" {
		w.open = false
		return m, nil
	}
	switch w.mode {
	case viewNaming:
		switch k {
		case "esc":
			m.openViews()
		case "enter":
			if strings.TrimSpace(w.draft.Name) != "" {
				w.mode = viewProjects
			}
		case "backspace":
			if r := []rune(w.draft.Name); len(r) > 0 {
				w.draft.Name = string(r[:len(r)-1])
			}
		default:
			w.draft.Name += msg.Text
		}
		return m, nil
	case viewProjects:
		rows := len(w.names) + 1 // the last one is "everything else"
		switch k {
		case "esc":
			m.openViews()
		case "j", "down":
			w.sel = (w.sel + 1) % rows
		case "k", "up":
			w.sel = (w.sel + rows - 1) % rows
		case "t":
			w.mode = viewNaming
		case "space":
			if w.sel == len(w.names) {
				w.draft.Rest = !w.draft.Rest
			} else if p := w.names[w.sel]; slices.Contains(w.draft.Projects, p) {
				w.draft.Projects = slices.DeleteFunc(w.draft.Projects, func(x string) bool { return x == p })
			} else {
				w.draft.Projects = append(w.draft.Projects, p)
			}
		case "enter":
			v := w.draft
			m.openViews()
			return m, m.putViewCmd(v)
		}
		return m, nil
	}
	choices := m.viewChoices()
	w.sel = clamp(w.sel, 0, len(choices)-1)
	cur := choices[w.sel]
	real := cur.ID != views.All && cur.ID != views.Unfiled
	if w.removing {
		w.removing = false
		if k == "y" {
			cur.Deleted = true
			return m, m.putViewCmd(cur)
		}
		return m, nil
	}
	switch k {
	case "esc", "v", "q":
		w.open = false
	case "j", "down":
		w.sel = (w.sel + 1) % len(choices)
	case "k", "up":
		w.sel = (w.sel + len(choices) - 1) % len(choices)
	case "enter":
		w.open = false
		return m, m.pickView(cur.ID)
	case "n":
		return m, m.editView(views.View{})
	case "e":
		if real {
			return m, m.editView(cur)
		}
	case "x":
		w.removing = real
	}
	return m, nil
}

// viewsBox renders the window.
func (m *model) viewsBox() string {
	w := &m.viewWin
	width := min(max(m.width-8, 30), 64)
	inner := width - 4
	var head, rows []string
	foot := i18n.T("j/k 移動 · enter 選ぶ · e 編集 · n 新規 · x 削除 · esc 閉じる")
	line := func(i int, text string) {
		text = padRight(runewidth.Truncate(text, inner, "…"), inner)
		if i == w.sel {
			text = selectedRow.Render(text)
		}
		rows = append(rows, text)
	}
	switch w.mode {
	case viewNaming:
		head = []string{i18n.T("View の名前"), "> " + w.draft.Name + "▏"}
		foot = i18n.T("enter 次へ · esc やめる")
	case viewProjects:
		head = []string{titleStyle.Render(runewidth.Truncate(w.draft.Name, inner, "…")), ""}
		mark := func(on bool) string { return map[bool]string{true: "[x] ", false: "[ ] "}[on] }
		for i, p := range w.names {
			line(i, mark(slices.Contains(w.draft.Projects, p))+p)
		}
		line(len(w.names), mark(w.draft.Rest)+i18n.T("残り全部（どの View にも無いもの）"))
		foot = i18n.T("space 入れる/外す · t 名前 · enter 保存 · esc やめる")
	default:
		ix := m.viewIndex()
		for i, v := range m.viewChoices() {
			n := 0
			for _, s := range m.allSessions {
				if s.Attention == mdl.AttentionNeedsYou && ix.Has(v.ID, s) {
					n++
				}
			}
			line(i, map[bool]string{true: "> ", false: "  "}[v.ID == m.viewSel]+padRight(strconv.Itoa(n), 4)+v.Name)
		}
		head = []string{subtitleStyle.Render(i18n.T("数字は要対応の件数（この collector の分）")), ""}
		if w.removing {
			foot = i18n.T("この View を削除しますか？ y 削除 · ほか やめる（セッションは消えません）")
		}
	}
	if room := max(m.height-10, 4); len(rows) > room {
		w.scroll = clamp(w.scroll, max(w.sel-room+1, 0), min(w.sel, len(rows)-room))
		rows = rows[w.scroll : w.scroll+room]
	}
	lines := append(append(head, rows...), "", subtitleStyle.Render(runewidth.Truncate(foot, inner, "…")))
	return lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("39")).
		Padding(0, 1).Width(width - 2).Render(strings.Join(lines, "\n"))
}

// viewHeader is the header's View part: its name, and how many sessions
// outside it need the operator.
func (m *model) viewHeader() string {
	if !m.narrowed() {
		return ""
	}
	name, color := m.viewLabel()
	st := titleStyle
	if color != "" {
		st = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color(color))
	}
	out := " " + st.Render("["+runewidth.Truncate(name, 24, "…")+"]")
	ix, hidden := m.viewIndex(), 0
	for _, s := range m.allSessions {
		if s.Attention == mdl.AttentionNeedsYou && !ix.Has(m.viewSel, s) {
			hidden++
		}
	}
	if hidden > 0 {
		out += " " + pendingStyle.Render(i18n.Tf("ほか 要対応 %d", hidden))
	}
	return out
}

// viewProject is the project a new session joins when no row is selected:
// the one used last in the View, else its first.
func (m *model) viewProject() string {
	v, err := views.Find(m.viewDefs, m.viewSel)
	if err != nil || v.Rest || len(v.Projects) == 0 || !m.narrowed() {
		return ""
	}
	best, at := v.Projects[0], time.Time{}
	for _, s := range m.allSessions {
		if slices.Contains(v.Projects, s.Project) && s.LastSeen.After(at) {
			best, at = s.Project, s.LastSeen
		}
	}
	return best
}

// visibleStep turns a one-place move of project (dir in the stored order)
// into the order to store, past projects the View hides. nil = it can't go
// further.
func (m *model) visibleStep(ps []mdl.Project, project string, dir int) []string {
	ix := m.viewIndex()
	names, from := make([]string, len(ps)), -1
	for i, p := range ps {
		names[i] = p.Name
		if p.Name == project {
			from = i
		}
	}
	to := from + dir
	for to >= 0 && to < len(names) && !(ix.HasProject(m.viewSel, names[to]) && ps[to].Sessions > 0) {
		to += dir
	}
	if from < 0 || to < 0 || to >= len(names) {
		return nil
	}
	names = slices.Delete(names, from, from+1)
	return slices.Insert(names, to, project)
}
