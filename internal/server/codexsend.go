package server

import (
	"context"
	"log"
	"strings"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/codex"
	"github.com/TakumaNakagame/ccdash/internal/model"
)

// Codex takes a quick burst of keys followed by Enter for a paste and turns
// that Enter into a new line (Codex CLI 0.179; the bug of 2026-12-28: a
// prompt sent from the portal sat in the composer). So text goes to a Codex
// session as a bracketed paste, whose Enter always sends (typeInto), and the
// screen is checked afterwards: a composer still holding the text gets one
// more Enter, and if that doesn't send it either, the session is flagged
// needs_you "未送信: …" so the operator sees it rather than wait for a reply
// that never comes.
var (
	unsentCheck = 700 * time.Millisecond  // first look after the Enter
	unsentRetry = 1500 * time.Millisecond // second look, after the extra Enter
)

// confirmSent runs after a submit into a Codex session (typeInto).
func (e *ptyEntry) confirmSent(text string) {
	time.Sleep(unsentCheck)
	if !e.holds(text) {
		return
	}
	log.Printf("pty %s: codex kept the prompt in its composer; pressing Enter again", e.ptyKey)
	if f := e.sess.Pty(); f != nil && e.sess.Alive() {
		_, _ = f.Write([]byte("\r"))
	}
	time.Sleep(unsentRetry)
	if !e.holds(text) {
		return
	}
	log.Printf("pty %s: codex still holds the prompt; flagging the session", e.ptyKey)
	if e.unsent != nil {
		e.unsent(text)
	}
}

// holds: the composer still has text and no dialog is up (an Enter would
// answer a dialog, so none is sent onto one).
func (e *ptyEntry) holds(text string) bool {
	if !e.sess.Alive() {
		return false
	}
	rows := screenRows(e)
	return codex.Dialog(rows) == "" && codex.ComposerHolds(rows, text)
}

// flagUnsent marks the sessions a PTY holds needs_you with UnsentReason.
func (s *Server) flagUnsent(e *ptyEntry, text string) {
	s.ptyMu.Lock()
	var ids []string
	for k, v := range s.ptyMap {
		if v == e && !strings.HasPrefix(k, "pid-") {
			ids = append(ids, k)
		}
	}
	s.ptyMu.Unlock()
	reason := model.UnsentReason + ": " + clip(strings.TrimSpace(firstLine(strings.TrimSpace(text))), 60)
	for _, id := range ids {
		_ = s.db.SetAttention(context.Background(), id, model.AttentionNeedsYou, reason)
	}
}
