package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/codex"
	"github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/redact"
	"github.com/TakumaNakagame/ccdash/internal/screenprompt"
)

// Attention: what a session wants from the operator, kept on the session
// row (model.Session.Attention) so the TUI, the hub's board and its push
// notifications all read the same thing.
//
//   - needs_you — a question or plan approval (PreToolUse of AskUserQuestion
//     / ExitPlanMode, cleared by the matching PostToolUse), a permission
//     prompt (Notification hook; pending approvals also count, computed in
//     db), or a dialog on a ccdash-hosted claude's screen (attentionLoop).
//   - done — the turn finished (Stop hook) and nobody has looked yet; the
//     TUI selecting the session or the portal opening it marks it seen.
//   - a turn that ends after the session declared "answer" / "action"
//     (ccdash mcp set_status → sessions.wait) is needs_you instead of done,
//     with the declared note as the reason ("回答待ち: …"); it stays until
//     the next prompt, being looked at doesn't clear it.
//   - a new prompt clears whatever was there.

// attentionTools are tool calls that wait on the operator.
var attentionTools = map[string]string{
	"AskUserQuestion": "質問",
	"ExitPlanMode":    "プランの承認",
}

func (s *Server) attentionFromPreTool(ctx context.Context, p *hookPayload) {
	label, ok := attentionTools[p.ToolName]
	if !ok {
		return
	}
	reason := label
	if p.ToolName == "AskUserQuestion" {
		var in struct {
			Questions []struct {
				Question string `json:"question"`
			} `json:"questions"`
		}
		if json.Unmarshal(p.ToolInput, &in) == nil && len(in.Questions) > 0 && in.Questions[0].Question != "" {
			reason = label + ": " + truncate(in.Questions[0].Question, 120)
		}
	}
	if err := s.db.SetAttention(ctx, p.SessionID, model.AttentionNeedsYou, reason); err != nil {
		log.Printf("attention: %v", err)
	}
}

// stopAttention is the attention a finished turn leaves: what the session
// declared (answer / action wait on the operator), else an unread done.
func stopAttention(wait, note string) (kind, reason string) {
	if !model.WaitNeedsYou(wait) {
		return model.AttentionDone, ""
	}
	reason = model.WaitLabel(wait)
	if note != "" {
		reason += ": " + truncate(note, 120)
	}
	return model.AttentionNeedsYou, reason
}

// handleAPIWait records what a session says it waits for (MCP set_status
// through store.Remote; the local store writes the DB itself).
// POST /api/sessions/{id}/wait {"wait","note"}
func (s *Server) handleAPIWait(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Wait string `json:"wait"`
		Note string `json:"note"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if body.Wait != "" && model.WaitLabel(body.Wait) == "" {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("unknown wait %q", body.Wait))
		return
	}
	if err := s.db.SetWait(r.Context(), r.PathValue("id"), body.Wait, redact.String(truncate(body.Note, 300))); err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	writeOK(w, nil)
}

func (s *Server) attentionFromPostTool(ctx context.Context, p *hookPayload) {
	if _, ok := attentionTools[p.ToolName]; ok {
		_ = s.db.ClearAttention(ctx, p.SessionID, model.AttentionNeedsYou)
	}
}

// attentionFromNotification marks permission prompts. Claude Code's other
// notification ("waiting for your input" after a minute idle) is just a
// finished turn, which Stop already covers.
func (s *Server) attentionFromNotification(ctx context.Context, p *hookPayload) {
	msg := strings.TrimSpace(p.Message)
	if msg == "" || !strings.Contains(strings.ToLower(msg), "permission") {
		return
	}
	_ = s.db.SetAttention(ctx, p.SessionID, model.AttentionNeedsYou, truncate(msg, 120))
}

// attentionLoop watches the screens of ccdash-hosted claudes for dialogs
// that have no hook (a permission prompt with approvals off, the folder
// trust question, a menu) and mirrors them into the session's attention.
func (s *Server) attentionLoop(ctx context.Context) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	shown := map[string]string{} // session id → reason we set from the screen
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.ptyMu.Lock()
		entries := map[string]*ptyEntry{}
		named := map[*ptyEntry]bool{}
		for k, e := range s.ptyMap {
			if !strings.HasPrefix(k, "pid-") && !e.exited.Load() {
				entries[k] = e
				named[e] = true
			}
		}
		// Spawns with no session yet (no row to flag): keep what they wait
		// on on the entry, for GET /pty — e.g. the folder-trust question
		// claude asks before it registers anything.
		var spawns []*ptyEntry
		for k, e := range s.ptyMap {
			if strings.HasPrefix(k, "pid-") && !named[e] && !e.exited.Load() {
				spawns = append(spawns, e)
			} else if named[e] {
				e.prompt = ""
			}
		}
		s.ptyMu.Unlock()
		for _, e := range spawns {
			p := screenReason(e)
			s.ptyMu.Lock()
			e.prompt = p
			s.ptyMu.Unlock()
		}
		for sid, e := range entries {
			reason := screenReason(e)
			switch {
			case reason != "":
				if shown[sid] != reason {
					shown[sid] = reason
					_ = s.db.SetAttention(ctx, sid, model.AttentionNeedsYou, reason)
				}
			case shown[sid] != "":
				delete(shown, sid)
				_ = s.db.ClearAttention(ctx, sid, model.AttentionNeedsYou)
			}
		}
		for sid := range shown {
			if _, ok := entries[sid]; !ok {
				delete(shown, sid)
			}
		}
	}
}

// screenReason is the needs-you reason for the dialog on e's screen, or ""
// ("確認: <question>" / "質問: <question>").
func screenReason(e *ptyEntry) string {
	rows := screenRows(e)
	if e.agent == model.AgentCodex {
		if q := codex.Dialog(rows); q != "" {
			return "確認: " + truncate(q, 120)
		}
		return ""
	}
	kind, text := screenprompt.Kind(rows)
	if kind == "" {
		return ""
	}
	reason := "確認"
	if kind == "question" {
		reason = "質問"
	}
	if text != "" {
		reason += ": " + truncate(text, 120)
	}
	return reason
}

// handleAPISeen marks a session as looked at (an unread "done" becomes read).
// POST /api/sessions/{id}/seen
func (s *Server) handleAPISeen(w http.ResponseWriter, r *http.Request) {
	if err := s.db.MarkSeen(r.Context(), r.PathValue("id")); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeOK(w, nil)
}
