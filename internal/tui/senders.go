package tui

import (
	"time"

	tea "charm.land/bubbletea/v2"

	mdl "github.com/TakumaNakagame/ccdash/internal/model"
)

// Sessions an outside sender started (ccdash mcp --sender,
// docs/decisions/0014) have the parent "sender:<name>": the list marks
// them "↳<label>" like a parent on another row (the portal's
// senderParentChip). The labels come from Store.Senders, loaded when a
// row names a sender the TUI doesn't know yet (at most every
// sendersReload).

type sendersMsg map[string]string

const sendersReload = 30 * time.Second

// senderMark is the label of the sender that started s ("" when none).
func (m *model) senderMark(s mdl.Session) string {
	name := mdl.SenderOfParent(s.Parent)
	if name == "" {
		return ""
	}
	if l := m.senderLabels[name]; l != "" {
		return l
	}
	return name
}

// wantSenders loads the labels when a listed session names a sender that
// isn't known yet.
func (m *model) wantSenders() tea.Cmd {
	if m.store == nil || time.Since(m.sendersLoaded) < sendersReload {
		return nil
	}
	missing := false
	for _, s := range m.allSessions {
		if n := mdl.SenderOfParent(s.Parent); n != "" && m.senderLabels[n] == "" {
			missing = true
			break
		}
	}
	if !missing {
		return nil
	}
	m.sendersLoaded = time.Now()
	st, ctx := m.store, m.ctx
	return func() tea.Msg {
		list, err := st.Senders(ctx)
		if err != nil {
			return nil
		}
		out := sendersMsg{}
		for _, x := range list {
			out[x.Name] = x.Label
		}
		return out
	}
}
