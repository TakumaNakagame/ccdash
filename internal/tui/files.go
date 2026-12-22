package tui

// The session's files (`i`): what it wrote or changed, newest first, and
// one of them as text — the TUI's part of the portal's file pane
// (docs/decisions/0012, 0020). Which files those are and what may be shown
// is internal/sessfiles' and internal/fileview's to say.

import (
	"context"
	"path"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/lipgloss"
	"github.com/mattn/go-runewidth"

	"github.com/TakumaNakagame/ccdash/internal/i18n"
	"github.com/TakumaNakagame/ccdash/internal/sessfiles"
)

// filesWin is the window's state.
type filesWin struct {
	open   bool
	sid    string
	head   string
	list   []sessfiles.File
	loaded bool
	err    string
	sel    int
	scroll int
	// file is the one shown ("" = the list), text its lines (nil while
	// it loads).
	file string
	text []string
	top  int
}

type filesListMsg struct {
	sid  string
	list []sessfiles.File
	err  error
}

type filesTextMsg struct {
	sid, file, text string
	err             error
}

func (m *model) openFiles() tea.Cmd {
	if m.selSess < 0 || m.selSess >= len(m.sessions) || m.sessions[m.selSess].SessionID == "" {
		return nil
	}
	s := m.sessions[m.selSess]
	m.filesWin = filesWin{open: true, sid: s.SessionID, head: strings.TrimSpace(s.Ref() + " " + s.DisplayTitle())}
	st := m.store
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		l, err := st.SessionFiles(ctx, s.SessionID)
		return filesListMsg{s.SessionID, l, err}
	}
}

func (m *model) gotFilesList(msg filesListMsg) {
	w := &m.filesWin
	if !w.open || w.sid != msg.sid {
		return
	}
	w.loaded, w.list = true, msg.list
	if msg.err != nil {
		w.err = msg.err.Error()
	}
}

func (m *model) gotFilesText(msg filesTextMsg) {
	w := &m.filesWin
	if !w.open || w.sid != msg.sid || w.file != msg.file {
		return
	}
	if msg.err != nil {
		w.text = []string{i18n.T("開けません: ") + msg.err.Error()}
		return
	}
	w.text = strings.Split(plainText(msg.text), "\n")
	if n := len(w.text); n > 1 && w.text[n-1] == "" {
		w.text = w.text[:n-1]
	}
}

// plainText drops what a terminal would act on: a file is shown, never run.
func plainText(s string) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\t", "    ")
	return strings.Map(func(r rune) rune {
		if r != '\n' && (r < 0x20 || r >= 0x7f && r < 0xa0) {
			return -1
		}
		return r
	}, s)
}

// filesRoom is how many rows the window's body has.
func (m *model) filesRoom() int { return max(m.height-9, 4) }

func (m *model) handleKeyFiles(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	w := &m.filesWin
	key := msg.String()
	if w.file != "" {
		room := m.filesRoom()
		switch key {
		case "j", "down":
			w.top++
		case "k", "up":
			w.top--
		case "pgdown", "space", "J":
			w.top += room
		case "pgup", "K":
			w.top -= room
		case "g", "home":
			w.top = 0
		case "G", "end":
			w.top = len(w.text)
		case "esc", "q", "h", "left":
			w.file, w.text, w.top = "", nil, 0
		case "i":
			w.open = false
		}
		w.top = clamp(w.top, 0, max(len(w.text)-room, 0))
		return m, nil
	}
	switch key {
	case "j", "down":
		w.sel = min(w.sel+1, max(len(w.list)-1, 0))
	case "k", "up":
		w.sel = max(w.sel-1, 0)
	case "g", "home":
		w.sel = 0
	case "G", "end":
		w.sel = max(len(w.list)-1, 0)
	case "enter", "l", "right":
		if w.sel < len(w.list) {
			sid, file, st := w.sid, w.list[w.sel].Path, m.store
			w.file, w.text, w.top = file, nil, 0
			return m, func() tea.Msg {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				text, err := st.SessionFile(ctx, sid, file)
				return filesTextMsg{sid, file, text, err}
			}
		}
	case "esc", "q", "i":
		w.open = false
	}
	return m, nil
}

func (m *model) filesBox() string {
	w := &m.filesWin
	width := min(max(m.width-6, 30), 140)
	inner, room := width-4, m.filesRoom()
	cut := func(s string) string { return runewidth.Truncate(s, inner, "…") }
	head, foot := w.head, i18n.T("j/k 選ぶ · enter 開く · esc 閉じる")
	var body []string
	switch {
	case w.file != "":
		head, foot = w.file, i18n.T("j/k スクロール · g/G 先頭・末尾 · esc 一覧へ")
		if w.text == nil {
			body = []string{i18n.T("読み込み中…")}
			break
		}
		for _, l := range w.text[min(w.top, len(w.text)):min(w.top+room, len(w.text))] {
			body = append(body, cut(l))
		}
	case w.err != "":
		body = []string{cut(w.err)}
	case !w.loaded:
		body = []string{i18n.T("読み込み中…")}
	case len(w.list) == 0:
		body = []string{cut(i18n.T("このセッションが作ったり変えたりしたファイルはまだありません"))}
	default:
		if w.sel < w.scroll {
			w.scroll = w.sel
		}
		w.scroll = clamp(max(w.scroll, w.sel-room+1), 0, max(len(w.list)-room, 0))
		for i := w.scroll; i < min(w.scroll+room, len(w.list)); i++ {
			f := w.list[i]
			tail := " " + f.MTime.Local().Format("01/02 15:04")
			name := "  " + f.Name
			if i == w.sel {
				name = "> " + f.Name
			}
			if d := path.Dir(f.Path); d != "." {
				name += "  " + d
			}
			n := inner - runewidth.StringWidth(tail)
			row := padRight(runewidth.Truncate(plainText(name), n, "…"), n) + tail
			if i == w.sel {
				row = selectedRow.Render(row)
			}
			body = append(body, row)
		}
	}
	for len(body) < min(room, 6) {
		body = append(body, "")
	}
	lines := append([]string{titleStyle.Render(cut(plainText(head))), ""}, body...)
	lines = append(lines, "", subtitleStyle.Render(cut(foot)))
	return lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("39")).
		Padding(0, 1).Width(width - 2).Render(strings.Join(lines, "\n"))
}
