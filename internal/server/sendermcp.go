package server

// ccdash mcp --sender (docs/decisions/0014-mcp-as-sender.md): a front end
// (ChatGPT, Duet, Grok, ポコ…) that runs ccdash mcp under an MCP gateway
// has no claude session of its own, so it acts as a registered outside
// sender (0013) instead. Its token opens:
//
//   - the read routes ccdash mcp's viewing tools use (tokenOrSender): the
//     sender sees what the operator's ccdash mcp sees;
//   - five /ext routes for its own work: whoami, the PTY list, start a
//     session whose parent is the sender (sessions.parent "sender:<name>"),
//     message one of those children, and its my_sessions mark.
//
// Nothing else: no stop / resume / restart / settings / organizing, and a
// message carries the [ccdash 伝言] header — a front end's text is written
// by a model, so it is never the operator's input or an approval.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/auth"
	"github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/plaintext"
	"github.com/TakumaNakagame/ccdash/internal/redact"
	"github.com/TakumaNakagame/ccdash/internal/settings"
)

// senderReadRoutes are the GET routes a sender's token also opens (the
// loopback token still works on them). They are what ccdash mcp's viewing
// tools read; widening this list widens every sender — add a case to
// TestSenderReadRoutes.
var senderReadRoutes = []string{
	"GET /api/sessions",
	"GET /api/approvals",
	"GET /api/projects",
	"GET /api/views",
	"GET /api/start-info",
	"GET /api/restart",
	"GET /api/login",
	"GET /api/usage",
	"GET /api/sessions/{id}/brief",
	"GET /api/sessions/{id}/transcript",
	"GET /api/sessions/{id}/inputs",
}

// tokenOrSender admits the loopback token, or — for a GET — a registered
// sender's token.
func (s *Server) tokenOrSender(h http.HandlerFunc) http.HandlerFunc {
	loopback := s.requireToken(h)
	sender := s.senderAuth(func(w http.ResponseWriter, r *http.Request, _ model.Sender) { h(w, r) })
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(auth.HeaderName) == "" && r.Method == http.MethodGet &&
			strings.HasPrefix(r.Header.Get("Authorization"), "Bearer "+auth.SenderTokenPrefix) {
			sender(w, r)
			return
		}
		loopback(w, r)
	}
}

// handleExtWhoami tells ccdash mcp --sender who its token is and what it
// needs of this machine's settings (no other setting is shown).
// GET /ext/whoami → {name, label, color, children_seen_at, settings}
func (s *Server) handleExtWhoami(w http.ResponseWriter, r *http.Request, snd model.Sender) {
	cfg, err := settings.Load(r.Context(), s.db)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	attach := "false"
	if cfg.AttachEnabled {
		attach = "true"
	}
	out := map[string]any{
		"name": snd.Name, "label": snd.Label, "color": snd.Color,
		"settings": map[string]string{
			"attach_enabled": attach,
			"default_model":  cfg.DefaultModel,
			"default_effort": cfg.DefaultEffort,
		},
	}
	if !snd.ChildrenSeenAt.IsZero() {
		out["children_seen_at"] = snd.ChildrenSeenAt.UnixMilli()
	}
	writeOK(w, out)
}

// handleExtPTY is GET /pty/'s list for a sender (start_session waits on
// it, my_sessions shows children still starting).
func (s *Server) handleExtPTY(w http.ResponseWriter, r *http.Request, _ model.Sender) {
	s.handlePTYList(w, r)
}

// extStartReq is the body of POST /ext/start: what ccdash mcp's
// start_session sends, minus everything that only a person or a session
// may set (role, resume, parent, origin).
type extStartReq struct {
	Cwd            string `json:"cwd"`
	Prompt         string `json:"prompt"`
	Project        string `json:"project"`
	PermissionMode string `json:"permissionMode"`
	Model          string `json:"model"`
	Effort         string `json:"effort"`
	Plain          bool   `json:"plain"`
	Workdir        string `json:"workdir"`
	InPlace        string `json:"inPlace"`
	WorkdirRule    bool   `json:"workdirRule"`
}

// handleExtStart starts a session for a sender, like ccdash mcp's
// start_session (an orchestrated start: the operator's notes, the
// project's directory, the setup command), with the sender as its parent.
// The prompt is recorded as the sender's (ext_inputs, ref "start:<key>"),
// so the chats show the first message in the sender's colour.
// POST /ext/start → the reply of POST /pty/start
func (s *Server) handleExtStart(w http.ResponseWriter, r *http.Request, snd model.Sender) {
	ctx := r.Context()
	var body extStartReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&body); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if cfg, err := settings.Load(ctx, s.db); err == nil && !cfg.AttachEnabled {
		http.Error(w, "attach is OFF on this device", http.StatusForbidden)
		return
	}
	req := ptyStartReq{
		Cwd: body.Cwd, Prompt: body.Prompt, Project: body.Project, PermissionMode: body.PermissionMode,
		Model: body.Model, Effort: body.Effort, Plain: body.Plain, Orchestrated: true,
		Workdir: body.Workdir, InPlace: body.InPlace, WorkdirRule: body.WorkdirRule,
		Parent: model.SenderParent(snd.Name), sender: &snd,
	}
	var code int
	var err error
	if req, code, err = s.prepareStart(ctx, req); err != nil {
		http.Error(w, err.Error(), code)
		return
	}
	key, _, code, err := s.startPTY(ctx, req)
	if err != nil {
		http.Error(w, err.Error(), code)
		return
	}
	log.Printf("sender %s started %s", snd.Name, key)
	notes := req.notes
	if notes == nil {
		notes = []string{}
	}
	writeOK(w, map[string]any{"ptyKey": key, "orchestrated": true, "notes": notes, "cwd": req.Cwd, "base": req.base})
}

// handleExtChildrenSeen stamps the sender's my_sessions mark.
// POST /ext/children-seen {"at": unix ms}
func (s *Server) handleExtChildrenSeen(w http.ResponseWriter, r *http.Request, snd model.Sender) {
	var body struct {
		At int64 `json:"at"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&body); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	at := time.UnixMilli(body.At)
	if body.At <= 0 || at.After(time.Now().Add(time.Minute)) {
		at = time.Now()
	}
	if err := s.db.SetSenderChildrenSeen(r.Context(), snd.Name, at); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeOK(w, map[string]any{"ok": true})
}

// handleExtMessage is tell_session from a sender to one of its children:
// the same inbox and delivery as POST /api/sessions/{id}/message, under
// the sender's header (model.SenderMessageHeader).
// POST /ext/sessions/{id}/message {"text"} → {"state", "id", "note"}
func (s *Server) handleExtMessage(w http.ResponseWriter, r *http.Request, snd model.Sender) {
	ctx := r.Context()
	var body struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&body); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if cfg, err := settings.Load(ctx, s.db); err == nil && !cfg.AttachEnabled {
		http.Error(w, "attach is OFF on this device", http.StatusForbidden)
		return
	}
	text, err := plaintext.Check(body.Text)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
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
	if x.Parent != model.SenderParent(snd.Name) {
		http.Error(w, fmt.Sprintf("%s was not started by %s: a sender messages only the sessions it started", x.Ref(), snd.Name), http.StatusForbidden)
		return
	}
	s.tellFromSender(ctx, w, x.SessionID, snd, text)
}

// tellFromSender queues text for sid from snd and tries to deliver it.
func (s *Server) tellFromSender(ctx context.Context, w http.ResponseWriter, sid string, snd model.Sender, text string) {
	mid, err := s.db.InsertMessage(ctx, model.Message{
		SessionID: sid, FromSession: model.SenderParent(snd.Name), FromRef: snd.Label, Text: redact.String(text),
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	got, how, why := s.deliverNext(ctx, sid)
	out := map[string]any{"id": mid, "state": model.MessageQueued}
	switch {
	case got == mid:
		out["state"] = how
	case got != 0:
		out["note"] = "an earlier message to this session went first; this one follows once the session is idle again"
	default:
		out["note"] = why
	}
	writeOK(w, out)
}
