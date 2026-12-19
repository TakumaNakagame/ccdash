package server

// Outside senders (docs/decisions/0013-external-senders.md).
//
// A sender is a program the operator registered on this machine
// (`ccdash sender add`) that relays what the operator wrote somewhere else
// — a Slack room, a decision card answered in Grok — after confirming,
// outside any model, that the operator wrote it. What it sends is typed
// into a hosted session AS THE OPERATOR'S INPUT: no header, nothing added
// to the transcript. That is the line against messages between sessions
// ([ccdash 伝言], message.go), which are never the operator's input.
//
// What keeps that safe:
//   - Only a person on this machine makes a sender (CLI; no route creates
//     one or shows a token). Its token opens only /ext/*, and /ext/* takes
//     nothing else: not the loopback token, not the hub tunnel.
//   - Text is plain words (plaintext.Check): never a slash command, a
//     shell line, a mode switch.
//   - It never lands on a prompt: not on an approval, a permission or
//     question dialog, mid-turn or while claude starts (inputBlocked, the
//     same checks as typeBlocked). The sender gets a reason and decides
//     whether to try again; nothing is queued, so a late answer can't
//     arrive out of context.
//
// ccdash records each input (ext_inputs: sender, its label and colour,
// the redacted text) and finds the transcript entry it became
// (linkExtInputs), so the portal, the app and the TUI can mark that
// message with the sender — the transcript itself stays as claude wrote it.

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/auth"
	"github.com/TakumaNakagame/ccdash/internal/db"
	"github.com/TakumaNakagame/ccdash/internal/hubcfg"
	"github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/plaintext"
	"github.com/TakumaNakagame/ccdash/internal/redact"
	"github.com/TakumaNakagame/ccdash/internal/settings"
	"github.com/TakumaNakagame/ccdash/internal/transcript"
)

// Why an input can't be typed now (the "code" of a 409). busy and
// starting pass by themselves; the others need the operator or a
// different session.
const (
	extNotHosted = "not_hosted" // not a claude ccdash runs (or it exited)
	extWait      = "wait"       // the declared wait is not one require_wait names
	extApproval  = "approval"   // an approval is pending
	extDialog    = "dialog"     // a permission / question / menu is on screen
	extBusy      = "busy"       // mid-turn, or something was typed a moment ago
	extStarting  = "starting"   // claude is still coming up
	extAttachOff = "attach_off" // attach_enabled is off on this machine
)

// extLinkWindow: how long after delivery ccdash keeps looking for the
// transcript entry an input became.
var extLinkWindow = time.Hour

// extLinkTail: how much of the transcript's end is searched.
const extLinkTail = 1 << 20

// senderAuth admits a request carrying a registered sender's token
// (Authorization: Bearer ccdx_…) and hands the handler that sender.
func (s *Server) senderAuth(h func(http.ResponseWriter, *http.Request, model.Sender)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		tok = strings.TrimSpace(tok)
		if !ok || !strings.HasPrefix(tok, auth.SenderTokenPrefix) {
			http.Error(w, "ccdash: a sender token is required (Authorization: Bearer ccdx_…)", http.StatusUnauthorized)
			return
		}
		snd, found, err := s.db.SenderByToken(r.Context(), auth.HashSenderToken(tok))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if !found {
			http.Error(w, "ccdash: unknown sender token", http.StatusUnauthorized)
			return
		}
		h(w, r, snd)
	}
}

// extSession is a row of GET /ext/sessions: what a sender needs to pick
// a session, and whether it would take input now.
type extSession struct {
	SessionID string `json:"session_id"`
	Num       int64  `json:"num"`
	Ref       string `json:"ref"`
	Title     string `json:"title"`
	Status    string `json:"status"`
	Wait      string `json:"wait,omitempty"`
	WaitNote  string `json:"wait_note,omitempty"`
	Hosted    bool   `json:"hosted"`
	Ready     bool   `json:"ready"`
	// Blocked / Why: when not ready, the code (ext* above) and the reason.
	Blocked string `json:"blocked,omitempty"`
	Why     string `json:"why,omitempty"`
}

// handleExtSessions lists this machine's unarchived sessions for a sender.
// GET /ext/sessions[?wait=answer,action] (only rows whose declared wait is
// one of those).
func (s *Server) handleExtSessions(w http.ResponseWriter, r *http.Request, _ model.Sender) {
	ctx := r.Context()
	ss, err := s.db.ListSessions(ctx, false)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	ss = hubcfg.WithLetter(ss)
	var waits []string
	if v := r.URL.Query().Get("wait"); v != "" {
		waits = strings.Split(v, ",")
	}
	attachOff := false
	if cfg, err := settings.Load(ctx, s.db); err == nil && !cfg.AttachEnabled {
		attachOff = true
	}
	now := time.Now()
	out := []extSession{}
	s.msgMu.Lock()
	defer s.msgMu.Unlock()
	for _, x := range ss {
		if len(waits) > 0 && !slices.Contains(waits, x.Wait) {
			continue
		}
		row := extSession{SessionID: x.SessionID, Num: x.Num, Ref: x.Ref(), Title: x.DisplayTitle(), Status: string(x.Status),
			Wait: x.Wait, WaitNote: x.WaitNote}
		e := s.lookupPTY(x.SessionID)
		row.Hosted = e != nil && e.sess.Alive()
		code, why := "", ""
		if attachOff {
			code, why = extAttachOff, "attach is OFF on this machine"
		} else {
			code, why = s.inputBlocked(x, e, now)
		}
		row.Ready = code == ""
		row.Blocked, row.Why = code, why
		out = append(out, row)
	}
	writeOK(w, out)
}

// extInputReq is the body of POST /ext/sessions/{id}/input.
type extInputReq struct {
	Text string `json:"text"`
	// RequireWait: type only while the session declared one of these waits
	// (set_status answer / action …). Empty = any idle prompt.
	RequireWait []string `json:"require_wait"`
	// Ref: the sender's own id for this text (a Slack message ts, a card
	// id). The same ref from the same sender is typed once; a retry gets
	// state "duplicate".
	Ref string `json:"ref"`
}

// handleExtInput types a sender's text into a hosted session as the
// operator's input. {id} is a session id or a ref of this machine ("B12",
// "#12", "12").
// POST /ext/sessions/{id}/input {"text","require_wait","ref"}
// → 200 {"state": "delivered" | "duplicate", "id", "session_id", "ref"}
// → 409 {"error", "code"} when it can't be typed now (codes above).
func (s *Server) handleExtInput(w http.ResponseWriter, r *http.Request, snd model.Sender) {
	ctx := r.Context()
	var req extInputReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	text, err := plaintext.Check(req.Text)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	req.Ref = strings.TrimSpace(req.Ref)
	if len(req.Ref) > 200 {
		http.Error(w, "ref is too long (max 200 bytes)", http.StatusBadRequest)
		return
	}
	x, ok, err := s.findExtTarget(ctx, r.PathValue("id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !ok {
		http.Error(w, "no such session on this machine", http.StatusNotFound)
		return
	}
	reply := func(state string, in model.ExtInput) {
		writeOK(w, map[string]any{"state": state, "id": in.ID, "session_id": x.SessionID, "ref": x.Ref()})
	}
	refuse := func(code, why string) {
		writeJSONStatus(w, http.StatusConflict, map[string]string{"error": why, "code": code})
	}
	s.msgMu.Lock()
	defer s.msgMu.Unlock()
	if prev, dup, err := s.db.ExtInputByRef(ctx, snd.Name, req.Ref); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	} else if dup {
		reply("duplicate", prev)
		return
	}
	if cfg, err := settings.Load(ctx, s.db); err == nil && !cfg.AttachEnabled {
		refuse(extAttachOff, "attach is OFF on this machine")
		return
	}
	if len(req.RequireWait) > 0 && !slices.Contains(req.RequireWait, x.Wait) {
		w := x.Wait
		if w == "" {
			w = "none"
		}
		refuse(extWait, "the session has not declared the wait asked for (it declared: "+w+")")
		return
	}
	e := s.lookupPTY(x.SessionID)
	now := time.Now()
	if code, why := s.inputBlocked(x, e, now); code != "" {
		refuse(code, why)
		return
	}
	if !e.typeInto("", text, false, true) {
		refuse(extNotHosted, "claude exited just now")
		return
	}
	s.msgLast[x.SessionID] = now
	in := model.ExtInput{SessionID: x.SessionID, Sender: snd.Name, Label: snd.Label, Color: snd.Color, Ref: req.Ref,
		Text: redact.String(text), DeliveredAt: now}
	if in.ID, err = s.db.InsertExtInput(ctx, in); err != nil {
		// Typed but not recorded: the text reached claude, only the mark
		// is lost. Say delivered — a retry would type it twice.
		log.Printf("ext input for %s from %s: record: %v", x.SessionID, snd.Name, err)
	}
	log.Printf("ext input %d from %s typed into %s", in.ID, snd.Name, x.SessionID)
	reply("delivered", in)
}

// findExtTarget resolves {id} to a session of this machine: its id, or a
// ref with this machine's letter.
func (s *Server) findExtTarget(ctx context.Context, q string) (model.Session, bool, error) {
	q = strings.TrimSpace(q)
	if x, ok, err := s.db.GetSession(ctx, q); err != nil || ok {
		return x, ok, err
	}
	ss, err := s.db.ListSessions(ctx, false)
	if err != nil {
		return model.Session{}, false, err
	}
	letter := hubcfg.Letter()
	for _, x := range ss {
		if model.MatchesRef(q, letter, x.Num) {
			return x, true, nil
		}
	}
	return model.Session{}, false, nil
}

// inputBlocked says why text can't be typed into x's hosted claude now
// ("" = it can), as a code and a reason. The approval / dialog / question
// checks are the rule that matters: an Enter must never answer a prompt.
// Caller holds msgMu.
func (s *Server) inputBlocked(x model.Session, e *ptyEntry, now time.Time) (code, why string) {
	switch {
	case e == nil || !e.sess.Alive():
		return extNotHosted, "the session is not a claude ccdash runs (stopped, or started in a terminal); answer it in ccdash"
	case x.PendingCount > 0:
		return extApproval, "the session waits for an approval; answer it in ccdash"
	}
	if r := screenReason(e); r != "" {
		return extDialog, "the session shows a dialog (" + r + "); answer it in ccdash"
	}
	if x.Attention == model.AttentionNeedsYou && !model.WaitNeedsYou(x.Wait) {
		return extDialog, "the session waits for the operator (" + x.AttentionReason + "); answer it in ccdash"
	}
	if x.Status == model.StatusActive {
		return extBusy, "the session is mid-turn"
	}
	if now.Sub(e.started) < messageBoot {
		return extStarting, "claude is still starting"
	}
	if promptUnsure(e) {
		return extDialog, codexNotReady + "; answer it in ccdash"
	}
	if last, ok := s.msgLast[x.SessionID]; ok && now.Sub(last) < messageGap {
		return extBusy, "something was typed into the session a moment ago"
	}
	return "", ""
}

// handleAPIInputs lists what outside senders typed into a session, each
// with the transcript entry it became when found.
// GET /api/sessions/{id}/inputs
func (s *Server) handleAPIInputs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	s.linkExtInputs(ctx, id)
	ins, err := s.db.SessionExtInputs(ctx, id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeOK(w, ins)
}

// handleAPISenders lists the registered senders (never a token).
// GET /api/senders
func (s *Server) handleAPISenders(w http.ResponseWriter, r *http.Request) {
	ss, err := s.db.ListSenders(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeOK(w, ss)
}

// handleAPISenderSet changes a sender's label and / or colour — the one
// edit a person may make from the portal. Adding a sender, its token and
// removing it are `ccdash sender` on this machine only.
// POST /api/senders/{name} {"label","color"}
func (s *Server) handleAPISenderSet(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Label string `json:"label"`
		Color string `json:"color"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	body.Label = strings.TrimSpace(body.Label)
	if body.Color != "" && !model.ValidColor(body.Color) {
		http.Error(w, "color must be #rrggbb", http.StatusBadRequest)
		return
	}
	if !model.ValidSenderLabel(body.Label) && body.Label != "" {
		http.Error(w, "label must be one line of at most 24 characters", http.StatusBadRequest)
		return
	}
	if body.Label == "" && body.Color == "" {
		http.Error(w, "label or color is required", http.StatusBadRequest)
		return
	}
	switch err := s.db.SetSenderLook(r.Context(), r.PathValue("name"), body.Label, body.Color); {
	case err == db.ErrNoSender:
		http.NotFound(w, r)
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	default:
		writeOK(w, nil)
	}
}

// linkExtInputs finds, for inputs not linked yet (of one session, or all
// when sid is ""), the transcript entry each became: the first typed
// prompt at or after its delivery whose redacted text is the recorded one
// and that no other input took.
func (s *Server) linkExtInputs(ctx context.Context, sid string) {
	ins, err := s.db.UnlinkedExtInputs(ctx, time.Now().Add(-extLinkWindow))
	if err != nil || len(ins) == 0 {
		return
	}
	bySession := map[string][]model.ExtInput{}
	for _, in := range ins {
		if sid == "" || in.SessionID == sid {
			bySession[in.SessionID] = append(bySession[in.SessionID], in)
		}
	}
	for id, list := range bySession {
		x, ok, err := s.db.GetSession(ctx, id)
		if err != nil || !ok || x.TranscriptPath == "" {
			continue
		}
		msgs, err := transcript.LoadTail(x.TranscriptPath, extLinkTail)
		if err != nil {
			continue
		}
		all, err := s.db.SessionExtInputs(ctx, id)
		if err != nil {
			continue
		}
		taken := map[string]bool{}
		for _, in := range all {
			if in.EntryUUID != "" {
				taken[in.EntryUUID] = true
			}
		}
		for _, in := range list {
			for _, m := range msgs {
				if m.Kind != transcript.KindUser || m.UUID == "" || taken[m.UUID] {
					continue
				}
				// The entry's time is claude's clock on this machine; allow a
				// little skew before the delivery.
				if m.Timestamp.Before(in.DeliveredAt.Add(-2 * time.Second)) {
					continue
				}
				if redact.String(strings.TrimSpace(m.Text)) != in.Text {
					continue
				}
				if err := s.db.LinkExtInput(ctx, in.ID, m.UUID); err == nil {
					taken[m.UUID] = true
				}
				break
			}
		}
	}
}
