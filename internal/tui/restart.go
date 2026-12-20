package tui

// "Restart ccdash" (settings page action): a confirmation window drawn
// over the screen like the `n` picker, listing what a restart breaks,
// then — on y — quitting with ErrRestart so the CLI restarts the collector
// (POST /api/restart, else stops it) and re-execs the (possibly newly
// installed) binary. Where the collector can restart itself the window
// offers "When idle" first: a scheduled restart (POST /api/restart
// {"when":"idle"}) that waits until no hosted claude is busy. While one is
// pending the header says so in a few words (restartMark) and the window
// offers to cancel it. Restart now lists what it cuts off.

import (
	"errors"
	"fmt"
	"github.com/TakumaNakagame/ccdash/internal/i18n"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/mattn/go-runewidth"

	"github.com/TakumaNakagame/ccdash/internal/buildinfo"
	mdl "github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/selfupdate"
)

// ErrRestart is returned by Run when the operator confirmed a restart.
// The caller restarts or stops the collector (local mode) and re-execs ccdash.
var ErrRestart = errors.New("ccdash: restart requested")

// liveSessionTitles lists the sessions whose claude runs under the ccdash
// server — the ones a collector restart stops.
func (m *model) liveSessionTitles() []string {
	var out []string
	for _, s := range m.allSessions {
		if m.ptyAlive[s.SessionID] {
			out = append(out, s.DisplayTitle())
		}
	}
	return out
}

// pendingApprovalCount is how many PermissionRequests ccdash is holding.
func (m *model) pendingApprovalCount() int {
	n := 0
	for _, a := range m.approvals {
		if a.Status == mdl.ApprovalPending {
			n++
		}
	}
	return n
}

// restartPollEvery is how often the TUI reads the scheduled restart.
const restartPollEvery = 3 * time.Second

// restartStateMsg carries GET /api/restart (or a schedule / cancel reply);
// note, when set, becomes the flash.
type restartStateMsg struct {
	st   mdl.RestartState
	err  error
	note string
}

func (m *model) fetchRestartCmd() tea.Cmd {
	return func() tea.Msg {
		st, err := m.store.RestartStatus(m.ctx)
		return restartStateMsg{st: st, err: err}
	}
}

// handleRestartState keeps the polled state; a collector without the route
// (older, or unreachable) just means no scheduled restart.
func (m *model) handleRestartState(msg restartStateMsg) {
	if msg.err != nil {
		if msg.note != "" {
			m.flash = msg.note + ": " + msg.err.Error()
		}
		m.restartState = mdl.RestartState{}
		return
	}
	m.restartState = msg.st
	if msg.note != "" {
		m.flash = msg.note
	}
}

// restartButtons are the confirmation's buttons: "When idle" first where
// the collector can schedule it, "Cancel schedule" while one is pending.
func (m *model) restartButtons() []buttonSpec {
	switch {
	case m.restartState.Pending:
		return []buttonSpec{
			{key: "x", label: "Cancel schedule", style: btnGo},
			{key: "y", label: "Restart now", style: btnDanger},
			{key: "n", label: "Close", style: btnPlain},
		}
	case m.restartState.CanRestart:
		return []buttonSpec{
			{key: "w", label: "When idle", style: btnGo},
			{key: "y", label: "Restart now", style: btnDanger},
			{key: "n", label: "Cancel", style: btnPlain},
		}
	}
	return []buttonSpec{
		{key: "y", label: "Restart", style: btnGo},
		{key: "n", label: "Cancel", style: btnPlain},
	}
}

// openRestartConfirm shows the restart confirmation, focus on its first
// button (Close while a restart is already scheduled). note is an
// optional first line ("Updated to vX…").
func (m *model) openRestartConfirm(note string) {
	m.restartNote = note
	m.restartConfirm = true
	m.restartShowResult = m.restartMark() != "" && !m.restartState.Pending
	if r := m.restartState.Result; m.restartShowResult && r != nil {
		m.restartSeen = r.At
	}
	m.modalFocus = 0
	if m.restartState.Pending {
		m.modalFocus = 2
	}
}

// handleKeyRestartConfirm: Restart quits with ErrRestart, When idle
// schedules, Cancel schedule drops it, Cancel / Close closes the window;
// arrows / hjkl move between the buttons (see resolveModalKeyOf).
func (m *model) handleKeyRestartConfirm(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	var keys []string
	for _, b := range m.restartButtons() {
		keys = append(keys, b.key)
	}
	action := m.resolveModalKeyOf(msg, keys)
	if action == "" {
		return m, nil
	}
	m.restartConfirm = false
	switch action {
	case "y":
		m.restartRequested = true
		return m, tea.Quit
	case "w":
		m.flash = "scheduling the restart…"
		return m, func() tea.Msg {
			st, err := m.store.ScheduleRestart(m.ctx, "tui", 0)
			note := "restart scheduled: ccdash restarts once no hosted session is busy (this TUI keeps its version until you relaunch it)"
			if err != nil {
				note = "schedule restart"
			}
			return restartStateMsg{st: st, err: err, note: note}
		}
	case "x":
		return m, func() tea.Msg {
			st, err := m.store.CancelRestart(m.ctx)
			note := "scheduled restart cancelled"
			if err != nil {
				note = "cancel restart"
			}
			return restartStateMsg{st: st, err: err, note: note}
		}
	}
	m.flash = "restart cancelled"
	if m.restartState.Pending {
		m.flash = ""
	}
	return m, nil
}

// restartResultShown is how long a finished restart stays in the header; one
// that lost a session stays until the Restart window was opened.
const restartResultShown = 10 * time.Minute

// restartMark is the header's small word on a scheduled restart (how many
// sessions it waits for) or on the last one (what did not come back); ""
// for neither. The Restart ccdash window has the list.
func (m *model) restartMark() string {
	rs := m.restartState
	if rs.Pending {
		return pendingStyle.Render(fmt.Sprintf("restart: %d waiting", len(rs.Waiting))) + "  "
	}
	r := rs.Result
	switch {
	case r == nil || !r.Done || r.At.Equal(m.restartSeen):
		return ""
	case len(r.Failed) > 0:
		return pendingStyle.Render(fmt.Sprintf("restarted: %d failed", len(r.Failed))) + "  "
	case len(r.Continued)+len(r.Asked) > 0 && time.Since(r.At) < restartResultShown:
		return subtitleStyle.Render("restarted") + "  "
	}
	return ""
}

// restartList draws sessions for the Restart window, at most five.
func restartList(rows []mdl.RestartBlocker, width int) []string {
	const maxShown = 5
	var out []string
	for i, b := range rows {
		if i == maxShown {
			out = append(out, subtitleStyle.Render(fmt.Sprintf("    …and %d more", len(rows)-maxShown)))
			break
		}
		ref := shortID(b.SessionID)
		if b.Num > 0 {
			ref = fmt.Sprintf("#%d", b.Num)
		}
		out = append(out, "    - "+runewidth.Truncate(ref+" "+i18n.Reason(b.Why)+"  "+b.Title, width, "…"))
	}
	return out
}

func restartKind(rows []mdl.RestartBlocker, kind string) []mdl.RestartBlocker {
	var out []mdl.RestartBlocker
	for _, b := range rows {
		if b.Kind == kind {
			out = append(out, b)
		}
	}
	return out
}

// restartBox renders the confirmation window and its clickable buttons
// (box-relative).
func (m *model) restartBox() (string, []modalButton) {
	w := min(max(m.width-8, 40), 80)
	inner := w - 4
	wrap := func(s string) []string {
		return strings.Split(ansi.Wordwrap(s, inner-2, ""), "\n")
	}
	bullet := func(s string) []string {
		ls := wrap(s)
		for i := range ls {
			if i == 0 {
				ls[i] = "• " + ls[i]
			} else {
				ls[i] = "  " + ls[i]
			}
		}
		return ls
	}

	var lines []string
	if m.restartNote != "" {
		lines = append(lines, statusActive.Render(m.restartNote), "")
	}
	if r := m.restartState.Result; m.restartShowResult && r != nil {
		lines = append(lines, wrap(fmt.Sprintf("The last restart (%s) resumed %d session(s), told %d to go on.", r.At.Local().Format("15:04"), r.Resumed, len(r.Continued)))...)
		if len(r.Failed) > 0 {
			lines = append(lines, pendingStyle.Render(fmt.Sprintf("%d did not come back:", len(r.Failed))))
			lines = append(lines, restartList(r.Failed, inner-6)...)
		}
		lines = append(lines, "")
	}
	if rs := m.restartState; rs.Pending {
		lines = append(lines, pendingStyle.Render(fmt.Sprintf("A restart is scheduled (since %s, gives up at %s).", rs.Since.Local().Format("15:04"), rs.Deadline.Local().Format("15:04"))))
		if len(rs.Waiting) == 0 {
			lines = append(lines, bullet("Nothing is busy — it restarts in a moment.")...)
		} else {
			lines = append(lines, bullet("Waiting for:")...)
			lines = append(lines, restartList(rs.Waiting, inner-6)...)
		}
		lines = append(lines, "")
	} else if m.restartState.CanRestart {
		lines = append(lines, wrap("When idle (recommended): waits until no hosted session is mid-work, then restarts the collector and resumes them, so nothing is cut off. It gives up after 2 h.")...)
		lines = append(lines, "")
		lines = append(lines, wrap("Restart now:")...)
	}
	if m.remote.Enabled {
		lines = append(lines, wrap("Relaunches this dashboard only. The remote collector keeps running — restart it on its host to pick up a new binary there.")...)
	} else {
		lines = append(lines, wrap("Stops the ccdash collector and relaunches ccdash, so a newly installed binary takes effect.")...)
		lines = append(lines, "", pendingStyle.Render("Before you restart:"))
		work, ask := restartKind(m.restartState.Busy, mdl.RestartKindWork), restartKind(m.restartState.Busy, mdl.RestartKindAsk)
		if n := len(m.liveSessionTitles()); n > 0 {
			lines = append(lines, bullet(fmt.Sprintf("%d live session(s) hosted by ccdash will be stopped and resumed automatically (claude --resume).", n))...)
		} else {
			lines = append(lines, bullet("No live sessions are hosted by ccdash right now.")...)
		}
		if len(work) > 0 {
			lines = append(lines, bullet(fmt.Sprintf("%d cut off mid-work; they are told to check where they were and go on:", len(work)))...)
			lines = append(lines, restartList(work, inner-6)...)
		}
		if len(ask) > 0 {
			lines = append(lines, bullet(fmt.Sprintf("%d lose the question they show you and are marked as needing you:", len(ask)))...)
			lines = append(lines, restartList(ask, inner-6)...)
		}
		if n := m.restartState.Archived; n > 0 {
			lines = append(lines, bullet(fmt.Sprintf("%d archived idle session(s) are not resumed; opening one resumes it.", n))...)
		}
		if n := m.pendingApprovalCount(); n > 0 {
			lines = append(lines, bullet(fmt.Sprintf("%d pending approval(s) held by ccdash will be released.", n))...)
		}
		lines = append(lines, bullet("Conversations are kept. A claude that hasn't got a session yet (no prompt sent) is not resumed.")...)
		lines = append(lines, bullet("Sessions started outside ccdash (your own terminal / tmux) are not affected.")...)
		lines = append(lines, bullet("Hook events sent during the few seconds of restart are lost.")...)
	}
	lines = append(lines, "")
	specs := m.restartButtons()
	row, spans := buttonRow(specs, m.modalFocus)
	btns := placeButtons(spans, len(lines))
	var keys []string
	for _, b := range specs {
		keys = append(keys, b.key)
	}
	lines = append(lines, row, "", subtitleStyle.Render("←/→ or h/l select · enter choose · "+strings.Join(keys, " / ")+" · esc cancel · or click"))

	style := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(lipgloss.Color("214")).
		Padding(0, 1).
		Width(w - 2)
	const title = " restart ccdash? "
	box := style.Render(strings.Join(lines, "\n"))
	bl := strings.SplitN(box, "\n", 2)
	if len(bl) == 2 && ansi.StringWidth(bl[0]) > len(title)+4 {
		bl[0] = ansi.Cut(bl[0], 0, 2) + pendingStyle.Render(title) + ansi.TruncateLeft(bl[0], 2+len(title), "")
		box = bl[0] + "\n" + bl[1]
	}
	return box, btns
}

// openReleaseNotes shows the notes for m.updateAvailable; y there installs.
// The notes view returns to whichever pane opened it.
func (m *model) openReleaseNotes() tea.Cmd {
	m.notesReturn = m.pane
	m.pane = paneReleaseNotes
	m.updateNotes = ""
	m.updateNotesErr = nil
	m.updateNotesScroll = 0
	return m.fetchReleaseNotesCmd(m.updateAvailable)
}

// startUpdateFromSettings is the "Update ccdash" action: show the notes
// for a release already known to be newer, otherwise check now.
func (m *model) startUpdateFromSettings() tea.Cmd {
	switch {
	case buildinfo.IsDev():
		m.flash = "dev build: update with git pull + go install, then Restart ccdash"
		return nil
	case m.updateRunning:
		m.flash = "update already in progress…"
		return nil
	case m.updateChecking:
		return nil
	case m.updateAvailable != "":
		return m.openReleaseNotes()
	}
	m.updateChecking = true
	m.flash = "checking for updates…"
	return m.checkUpdateCmd()
}

// manualUpdateChecked reports a settings-triggered check and, when a newer
// release exists, goes straight to its notes.
func (m *model) manualUpdateChecked(msg updateCheckMsg) tea.Cmd {
	m.updateChecking = false
	switch {
	case msg.err != nil:
		m.flash = "update check failed: " + msg.err.Error()
		return nil
	case !selfupdate.Newer(buildinfo.Version, msg.tag):
		m.flash = "ccdash " + buildinfo.Version + " is up to date"
		return nil
	}
	m.updateAvailable = msg.tag
	return m.openReleaseNotes()
}
