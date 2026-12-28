package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/charmbracelet/x/ansi"
	"go.opentelemetry.io/otel/attribute"

	"github.com/TakumaNakagame/ccdash/internal/attach"
	"github.com/TakumaNakagame/ccdash/internal/claudecfg"
	"github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/procmap"
	"github.com/TakumaNakagame/ccdash/internal/redact"
	"github.com/TakumaNakagame/ccdash/internal/settings"
	"github.com/TakumaNakagame/ccdash/internal/tracing"
)

// handlePTY is the single mux entry for all /pty/* routes. It dispatches on
// method and path suffix so we can share the requireToken middleware wrapper.
func (s *Server) handlePTY(w http.ResponseWriter, r *http.Request) {
	// Path patterns under /pty/:
	//   GET    /pty/                 → handlePTYList
	//   POST   /pty/start            → handlePTYStart
	//   GET    /pty/{id}/stream      → handlePTYStream  (raw relay, fullscreen attach)
	//   GET    /pty/{id}/screen      → handlePTYScreen  (emulated frames, right pane)
	//   POST   /pty/{id}/resize      → handlePTYResize
	//   POST   /pty/{id}/register    → handlePTYRegister
	//   POST   /pty/{id}/input       → handlePTYInput   (text / keys, no exclusive attach)
	//   GET    /pty/{id}/text        → handlePTYText    (plain-text screen snapshot)
	//   POST   /pty/{id}/restart     → handlePTYRestart (kill + claude --resume, restart.go)
	//   DELETE /pty/{id}             → handlePTYClose
	path := strings.TrimPrefix(r.URL.Path, "/pty/")
	path = strings.TrimSuffix(path, "/")

	if path == "" && r.Method == http.MethodGet {
		s.handlePTYList(w, r)
		return
	}
	if path == "start" && r.Method == http.MethodPost {
		s.handlePTYStart(w, r)
		return
	}

	// Remaining paths are /pty/{id}/{action} or /pty/{id}.
	parts := strings.SplitN(path, "/", 2)
	if len(parts) == 0 || parts[0] == "" {
		http.Error(w, "bad pty path", http.StatusBadRequest)
		return
	}
	id := parts[0]
	action := ""
	if len(parts) == 2 {
		action = parts[1]
	}

	switch {
	case action == "stream" && r.Method == http.MethodGet:
		s.handlePTYStream(w, r, id)
	case action == "screen" && r.Method == http.MethodGet:
		s.handlePTYScreen(w, r, id)
	case action == "resize" && r.Method == http.MethodPost:
		s.handlePTYResize(w, r, id)
	case action == "register" && r.Method == http.MethodPost:
		s.handlePTYRegister(w, r, id)
	case action == "input" && r.Method == http.MethodPost:
		s.handlePTYInput(w, r, id)
	case action == "text" && r.Method == http.MethodGet:
		s.handlePTYText(w, r, id)
	case action == "restart" && r.Method == http.MethodPost:
		s.handlePTYRestart(w, r, id)
	case action == "" && r.Method == http.MethodDelete:
		s.handlePTYClose(w, r, id)
	default:
		http.Error(w, "not found", http.StatusNotFound)
	}
}

// ptyStartReq is the body of POST /pty/start (and what startPTY takes).
type ptyStartReq struct {
	SessionID string `json:"sessionId"`
	ResumeID  string `json:"resumeId"`
	Cwd       string `json:"cwd"`
	Prompt    string `json:"prompt"`
	Cols      int    `json:"cols"`
	Rows      int    `json:"rows"`
	// PermissionMode is passed as --permission-mode. bypassPermissions
	// / dontAsk are not offered: they'd let a remote start skip every
	// safety prompt.
	PermissionMode string `json:"permissionMode"`
	// Project puts the new session into this project once its session ID
	// is known (applyPTYProjects).
	Project string `json:"project"`
	// Origin marks who started it for whom (e.g. "grok" = ccdash handoff-mcp for Grok),
	// stored with the session the same way (model.Session.Origin).
	Origin string `json:"origin"`
	// Parent is the session that asked for this one (ccdash mcp's
	// start_session passes its caller); ParentHost says where that session
	// lives when it is another machine. Both land on the new session's row
	// like the origin (model.Session.Parent).
	Parent     string `json:"parent"`
	ParentHost string `json:"parentHost"`
	// Model / Effort are passed as --model / --effort. Empty: a new
	// session takes the default_model / default_effort settings, a resume
	// passes nothing (modelArgs).
	Model  string `json:"model"`
	Effort string `json:"effort"`
	// Agent is the coding agent to start: "" / "claude", or "codex"
	// (codex.go). A resume ignores it: the session's row decides.
	Agent string `json:"agent"`
	// Orchestrated marks a start by ccdash mcp's start_session (setup.go):
	// cwd may come from the project's directory, the operator's notes are
	// appended to the prompt (unless Plain) and the session_setup_command
	// setting runs first. Nothing else sets it; a resume ignores it.
	Orchestrated bool `json:"orchestrated"`
	Plain        bool `json:"plain"`
	// Workdir names the job: a folder of its own is made for it under Cwd
	// and claude starts there (workdir.go; orchestrated starts only).
	// InPlace is the caller's reason to start in Cwd itself; WorkdirRule
	// says the caller knows it must pass one of the two — an MCP server
	// started before the rule existed doesn't.
	Workdir     string `json:"workdir"`
	InPlace     string `json:"inPlace"`
	WorkdirRule bool   `json:"workdirRule"`
	// Role starts the new session as an orchestrator (model.RoleOrchestrator
	// / RoleProjectOrchestrator, the latter for Project); role.go. Only a
	// person's start may carry it — handlePTYStart refuses it on an
	// orchestrated start and from a peer. A resume ignores it: the
	// session's row decides.
	Role string `json:"role"`

	// notes / own: what prepareStart appended to the prompt and the
	// caller's own part of it, for the kept brief.
	notes []string
	own   string
	// base: the directory a work folder was made for (never from JSON).
	base string
	// sender: the outside sender that asked for this start (POST
	// /ext/start, sendermcp.go); never from JSON. Only with it may Parent
	// be model.SenderParent(sender.Name).
	sender *model.Sender
}

// modelArgs is the --model / --effort part of claude's command line: what
// the request names wins; otherwise a NEW session takes the settings'
// defaults, and a resume gets nothing — it keeps whatever claude gives a
// resumed session rather than being moved to today's default. The values
// become command-line arguments, so anything that isn't a plain model name
// or a known effort level is refused.
func modelArgs(req ptyStartReq, cfg settings.Settings) ([]string, error) {
	if req.Model != "" && !settings.ValidModel(req.Model) {
		return nil, fmt.Errorf("model must be an alias or a model id (letters, digits and . _ - : [ ], at most 64, starting with a letter or digit)")
	}
	if !settings.ValidEffort(req.Effort) {
		return nil, fmt.Errorf("effort must be one of %s", strings.Join(settings.Efforts, ", "))
	}
	model, effort := req.Model, req.Effort
	if req.ResumeID == "" {
		if model == "" {
			model = cfg.DefaultModel
		}
		if effort == "" {
			effort = cfg.DefaultEffort
		}
	}
	var args []string
	// The settings are validated on the way in, but the table can be
	// edited by hand: a bad default is dropped, never passed on.
	if model != "" && settings.ValidModel(model) {
		args = append(args, "--model", model)
	}
	if effort != "" && settings.ValidEffort(effort) {
		args = append(args, "--effort", effort)
	}
	return args, nil
}

// startDefaults loads the settings modelArgs draws its defaults from; the
// zero value (no defaults) when they can't be read.
func (s *Server) startDefaults() settings.Settings {
	if s.db == nil {
		return settings.Settings{}
	}
	cfg, err := settings.Load(context.Background(), s.db)
	if err != nil {
		return settings.Settings{}
	}
	return cfg
}

// handlePTYStart creates a new PTY session or returns an existing alive one.
// Body: {"sessionId":"...", "cwd":"...", "resumeId":"...", "prompt":"...", "cols":N, "rows":N}
// If resumeId is empty a bare `claude` is spawned (new session); a
// non-empty prompt becomes its first message (`claude "<prompt>"`), which
// is how the TUI's skill picker launches `/<skill>` in a fresh session. cols/rows
// size the PTY + emulator up front so the child's first render already fits
// the viewer; zero falls back to 80x24.
// Returns: {"ptyKey":"..."} — the key the TUI uses for subsequent calls.
func (s *Server) handlePTYStart(w http.ResponseWriter, r *http.Request) {
	var req ptyStartReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if code, err := s.checkStartRole(r, &req); err != nil {
		http.Error(w, err.Error(), code)
		return
	}
	orchestrated := req.Orchestrated && req.ResumeID == ""
	if orchestrated {
		var code int
		var err error
		if req, code, err = s.prepareStart(r.Context(), req); err != nil {
			http.Error(w, err.Error(), code)
			return
		}
	}
	key, tag, code, err := s.startPTY(r.Context(), req)
	if err != nil {
		http.Error(w, err.Error(), code)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if tag == 0 { // an existing alive entry
		_ = json.NewEncoder(w).Encode(map[string]string{"ptyKey": key})
		return
	}
	out := map[string]any{"ptyKey": key, "tag": tag}
	if req.Agent != "" {
		out["agent"] = req.Agent
	}
	if orchestrated {
		// "orchestrated" tells the caller this collector knows the notes
		// (an older one answers without it and appended nothing); notes
		// is what went after the prompt, cwd where claude started.
		notes := req.notes
		if notes == nil {
			notes = []string{}
		}
		out["orchestrated"], out["notes"], out["cwd"] = true, notes, req.Cwd
		if req.base != "" {
			out["base"] = req.base
		}
	}
	if isHome(req.Cwd) {
		out["home"] = true
	}
	_ = json.NewEncoder(w).Encode(out)
}

// startPTY spawns claude in a new PTY (see handlePTYStart). It returns the
// PTY key and hook tag — tag 0 when an alive entry for req.SessionID
// already existed — or an HTTP status and error.
func (s *Server) startPTY(ctx context.Context, req ptyStartReq) (string, int, int, error) {
	_, end := tracing.Span(ctx, "pty.start",
		attribute.Bool("ccdash.resume", req.ResumeID != ""),
		attribute.String("ccdash.permission_mode", req.PermissionMode),
		attribute.Bool("ccdash.project", req.Project != ""))
	key, tag, code, err := s.spawnPTY(req)
	end(err)
	return key, tag, code, err
}

func (s *Server) spawnPTY(req ptyStartReq) (string, int, int, error) {
	switch req.PermissionMode {
	case "", "manual", "acceptEdits", "auto", "plan":
	default:
		return "", 0, http.StatusBadRequest, fmt.Errorf("permissionMode must be manual, acceptEdits, auto or plan")
	}
	if !validOrigin(req.Origin) {
		return "", 0, http.StatusBadRequest, fmt.Errorf("origin must be 1-32 of a-z, 0-9 and -")
	}
	senderParent := req.sender != nil && req.Parent == model.SenderParent(req.sender.Name) && req.ParentHost == ""
	if !senderParent && !validParent(req.Parent) || !validParent(req.ParentHost) {
		return "", 0, http.StatusBadRequest, fmt.Errorf("parent / parentHost must be at most 128 of a-z, A-Z, 0-9, - and _")
	}
	// An orchestrator starts — and resumes — with what its role says:
	// tools taken away, its own model and effort, and CCDASH_ROLE for its
	// ccdash mcp (role.go). Everything else keeps modelArgs' rule.
	cfg := s.startDefaults()
	rs := s.roleFor(req)
	var margs []string
	agent, err := s.agentFor(req)
	if err != nil {
		return "", 0, http.StatusBadRequest, err
	}
	if agent == model.AgentCodex {
		margs, err = codexStartArgs(req, cfg)
	} else if rs.role != "" {
		margs, err = roleArgs(req, cfg, rs)
	} else {
		margs, err = modelArgs(req, cfg)
	}
	if err != nil {
		return "", 0, http.StatusBadRequest, err
	}

	// If we already have an alive entry for this sessionID, reuse it.
	if req.SessionID != "" {
		s.ptyMu.Lock()
		entry, ok := s.ptyMap[req.SessionID]
		s.ptyMu.Unlock()
		if ok && entry.sess.Alive() {
			return entry.ptyKey, 0, 0, nil
		}
	}

	// Build the claude command.
	var args []string
	if req.ResumeID != "" {
		args = append(args, "--resume", req.ResumeID)
	}
	if req.PermissionMode != "" {
		args = append(args, "--permission-mode", req.PermissionMode)
	}
	args = append(args, margs...)
	base := s.baseFor(req)
	args = append(args, workArgs(context.Background(), base, req.Cwd)...)
	if strings.HasPrefix(req.Prompt, "-") {
		// claude would parse it as a flag, not a message.
		return "", 0, http.StatusBadRequest, fmt.Errorf("prompt must not start with '-'")
	}
	if req.Prompt != "" {
		args = append(args, req.Prompt)
	}
	var c *exec.Cmd
	if agent == model.AgentCodex {
		c = newCodexCommand(margs...)
	} else {
		c = newPTYCommand(args...)
	}
	if req.Cwd != "" {
		c.Dir = req.Cwd
		if agent == "" {
			s.pretrust(req.Cwd)
		}
	}
	s.ptyMu.Lock()
	s.ptyTagSeq++
	tag := ptyTagBase + s.ptyTagSeq
	s.ptyMu.Unlock()
	// The installed hooks forward $CCDASH_WRAPPER_PID as a header, so the
	// child's first hook tells us which session this PTY holds. (A later
	// duplicate wins in exec's env dedup, overriding any inherited value.)
	c.Env = append(attach.SafeEnv(), fmt.Sprintf("CCDASH_WRAPPER_PID=%d", tag))
	c.Env = append(c.Env, rs.env()...)

	sess := attach.New(c)
	// The key is finalized after Start (we need the PID), but the entry
	// must exist before Start so the sink is wired for the first bytes.
	entry := newPTYEntry(sess, "", req.Cols, req.Rows)
	entry.tag = tag
	entry.agent = agent
	if agent == model.AgentCodex {
		entry.unsent = func(text string) { s.flagUnsent(entry, text) }
	}
	entry.project = strings.TrimSpace(req.Project)
	entry.origin = req.Origin
	entry.parent, entry.parentHost = req.Parent, req.ParentHost
	if req.Parent == "" {
		entry.parentHost = ""
	}
	entry.cwd = req.Cwd
	entry.base = req.base
	if req.ResumeID == "" {
		entry.role = rs.role
	}
	if senderParent && req.Prompt != "" && req.ResumeID == "" {
		// The chats mark the first message as the sender's
		// (ext_inputs); recorded once the session id is known.
		entry.extStart = &model.ExtInput{Sender: req.sender.Name, Label: req.sender.Label, Color: req.sender.Color,
			Text: redact.String(strings.TrimSpace(req.Prompt)), DeliveredAt: time.Now()}
	}
	if err := sess.Start(); err != nil {
		return "", 0, http.StatusInternalServerError, fmt.Errorf("pty start: %v", err)
	}
	entry.startPumps()

	// Use PID as the initial ptyKey (unique, known immediately).
	ptyKey := fmt.Sprintf("pid-%d", sess.PID())
	if req.SessionID != "" {
		ptyKey = req.SessionID
	}
	entry.ptyKey = ptyKey
	// Keep what the new session was asked to do (not a resume's message:
	// that session already has its brief). The session id comes later
	// (applyPTYProjects), except when the caller already named it.
	if req.Prompt != "" && req.ResumeID == "" && s.db != nil {
		// With notes appended the two parts are redacted apart, so OwnLen
		// still marks where the caller's text ends.
		b := model.Brief{
			SessionID: req.SessionID, PtyKey: ptyKey, Parent: req.Parent, Project: entry.project,
			Cwd: req.Cwd, Text: redact.String(req.Prompt),
		}
		if len(req.notes) > 0 && strings.HasPrefix(req.Prompt, req.own) {
			own := redact.String(req.own)
			b.Text, b.OwnLen, b.Notes = own+redact.String(req.Prompt[len(req.own):]), len(own), req.notes
		}
		id, err := s.db.InsertBrief(context.Background(), b)
		if err != nil {
			log.Printf("pty brief %s: %v", ptyKey, err)
		} else if req.SessionID == "" {
			entry.briefID = id
		}
	}

	s.ptyMu.Lock()
	s.ptyMap[ptyKey] = entry
	s.ptyMu.Unlock()

	// Auto-remove when the child exits.
	go func() {
		<-sess.ChildExit()
		s.ptyMu.Lock()
		// Drop every alias that points at this entry (pid key + sessionID
		// alias) so GET /pty stops advertising it.
		for k, e := range s.ptyMap {
			if e == entry {
				delete(s.ptyMap, k)
			}
		}
		s.ptyMu.Unlock()
		log.Printf("pty: session %s exited", ptyKey)
	}()
	return ptyKey, tag, 0, nil
}

// handlePTYStream upgrades the HTTP connection to a raw bidirectional PTY
// relay (fullscreen attach). Only one client can stream per entry at a
// time (409 if already taken). Screen viewers keep receiving frames while
// a raw client is attached; the emulator just stops answering queries.
func (s *Server) handlePTYStream(w http.ResponseWriter, r *http.Request, id string) {
	entry := s.lookupPTY(id)
	if entry == nil {
		http.Error(w, "pty not found", http.StatusNotFound)
		return
	}
	if !entry.sess.Alive() {
		http.Error(w, "pty session exited", http.StatusGone)
		return
	}
	if !entry.connected.CompareAndSwap(false, true) {
		http.Error(w, "pty already connected", http.StatusConflict)
		return
	}
	defer entry.connected.Store(false)

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijack not supported", http.StatusInternalServerError)
		return
	}
	conn, brw, err := hj.Hijack()
	if err != nil {
		http.Error(w, fmt.Sprintf("hijack: %v", err), http.StatusInternalServerError)
		return
	}
	defer conn.Close()

	// Send 101 Switching Protocols.
	_, _ = fmt.Fprintf(brw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: pty-raw\r\nConnection: Upgrade\r\n\r\n")
	_ = brw.Flush()

	// Route PTY output to the client connection BEFORE resizing.
	// Setsize triggers SIGWINCH → claude full redraw; the sink must already
	// point at conn or the redraw bytes never reach the operator.
	entry.setRaw(conn)
	defer entry.setRaw(nil)

	// Read JSON handshake: {"rows":N,"cols":N}
	var hs struct {
		Rows uint16 `json:"rows"`
		Cols uint16 `json:"cols"`
	}
	// One line only, from the buffered reader: a json.Decoder would read
	// ahead past the newline and drop whatever the client typed right
	// after the handshake (the copy below reads from the same buffer).
	if line, err := brw.Reader.ReadBytes('\n'); err == nil && json.Unmarshal(line, &hs) == nil && hs.Rows > 0 && hs.Cols > 0 {
		entry.resize(int(hs.Cols), int(hs.Rows))
	}
	// Explicit SIGWINCH: Setsize may not always deliver SIGWINCH (e.g. when
	// the size hasn't changed). Sending it directly guarantees a full redraw.
	if p := entry.sess.Process(); p != nil {
		_ = p.Signal(syscall.SIGWINCH)
	}
	// The emulator already holds the current screen but the operator's
	// terminal is blank — ask the child to repaint (Ctrl+L) so they don't
	// stare at nothing until the next output.
	if f := entry.sess.Pty(); f != nil {
		_, _ = f.Write([]byte{0x0c})
	}

	// client → PTY: copy until conn closes or PTY dies.
	copyDone := make(chan struct{})
	go func() {
		defer close(copyDone)
		// brw.Reader first: it may already hold bytes sent with the handshake.
		_, _ = io.Copy(touchWriter{entry, entry.sess.Pty()}, brw.Reader)
	}()

	select {
	case <-entry.sess.ChildExit():
	case <-copyDone:
	}
}

// handlePTYInput writes to the PTY without taking the exclusive raw stream,
// so the portal's chat view can type while a terminal (TUI live pane, a
// fullscreen attach) is also watching. Body: {"text":"...","submit":bool,
// "keys":"..."}. text is delivered as a bracketed paste when it spans lines
// (Claude Code keeps it as one message instead of submitting at the first
// newline); submit presses Enter after it; keys are raw bytes (Esc, arrows,
// digits for a menu) written as-is.
func (s *Server) handlePTYInput(w http.ResponseWriter, r *http.Request, id string) {
	entry := s.lookupPTY(id)
	if entry == nil {
		http.Error(w, "pty not found", http.StatusNotFound)
		return
	}
	var req struct {
		Text   string `json:"text"`
		Submit bool   `json:"submit"`
		Keys   string `json:"keys"`
		Paste  bool   `json:"paste"` // force bracketed paste (e.g. an image path to attach)
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	entry.touch()
	if !entry.typeInto(req.Keys, req.Text, req.Paste, req.Submit) {
		http.Error(w, "pty session exited", http.StatusGone)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// typeInto writes to the child the way a person at the keyboard would:
// keys raw, then text (a bracketed paste when it spans lines or paste is
// set), then Enter when submit. False when the child is gone. The one
// input path: POST /pty/{key}/input and the message inbox (message.go).
// Codex always gets the text as a paste, and its screen is checked after
// the Enter (codexsend.go).
func (e *ptyEntry) typeInto(keys, text string, paste, submit bool) bool {
	f := e.sess.Pty()
	if f == nil || !e.sess.Alive() {
		return false
	}
	codexSend := e.agent == model.AgentCodex && text != ""
	typed := text // as given; text becomes the bytes written
	if codexSend {
		paste = true
	}
	if keys != "" {
		_, _ = f.Write([]byte(keys))
	}
	if text != "" {
		text = strings.ReplaceAll(text, "\r\n", "\n")
		if paste || strings.Contains(text, "\n") {
			text = "\x1b[200~" + text + "\x1b[201~"
		}
		_, _ = f.Write([]byte(text))
	}
	if submit {
		if text != "" {
			// Let the TUI finish ingesting the text first; an Enter that
			// lands mid-paste is swallowed as a literal newline.
			time.Sleep(120 * time.Millisecond)
		}
		_, _ = f.Write([]byte("\r"))
		if codexSend {
			go e.confirmSent(typed)
		}
	}
	return true
}

// handlePTYText returns the emulated screen as plain text rows (styles
// stripped) plus the cursor, for the portal to show a TUI prompt (a
// permission dialog, a menu) that has no transcript representation.
func (s *Server) handlePTYText(w http.ResponseWriter, r *http.Request, id string) {
	entry := s.lookupPTY(id)
	if entry == nil {
		http.Error(w, "pty not found", http.StatusNotFound)
		return
	}
	rows, cols, height, cur := entry.snapshot()
	for i, row := range rows {
		rows[i] = strings.TrimRight(ansi.Strip(row), " ")
	}
	writeOK(w, map[string]any{"rows": rows, "cols": cols, "height": height, "cursorX": cur.X, "cursorY": cur.Y, "alive": entry.sess.Alive()})
}

// handlePTYResize updates the PTY + emulator window size.
// Body: {"rows":N,"cols":N}
func (s *Server) handlePTYResize(w http.ResponseWriter, r *http.Request, id string) {
	entry := s.lookupPTY(id)
	if entry == nil {
		http.Error(w, "pty not found", http.StatusNotFound)
		return
	}
	var req struct {
		Rows uint16 `json:"rows"`
		Cols uint16 `json:"cols"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	entry.resize(int(req.Cols), int(req.Rows))
	w.WriteHeader(http.StatusNoContent)
}

// handlePTYRegister aliases a ptyKey (PID-based) to the real sessionID so
// subsequent TUI calls can look up the entry by sessionID. Called by TUI
// once discovery resolves the new session's id.
// Body: {"sessionId":"..."}
func (s *Server) handlePTYRegister(w http.ResponseWriter, r *http.Request, id string) {
	var req struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.SessionID == "" {
		http.Error(w, "bad json or missing sessionId", http.StatusBadRequest)
		return
	}

	s.ptyMu.Lock()
	entry, ok := s.ptyMap[id]
	if ok {
		s.ptyMap[req.SessionID] = entry
	}
	s.ptyMu.Unlock()

	if !ok {
		http.Error(w, "pty not found", http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ptyTagBase is where the per-PTY hook tags start. They travel in the
// X-Ccdash-Wrapper-Pid slot (the only integer the installed hooks already
// forward), so they sit far above any real PID to stay distinguishable.
const ptyTagBase = 1 << 30

// aliasPTYByTag registers sessionID as a key for the PTY spawned with tag.
// No-op when the tag is unknown (e.g. the PTY already exited), or when the
// PTY runs another agent: a codex started by hand inside a hosted claude
// inherits that claude's tag.
func (s *Server) aliasPTYByTag(tag int, sessionID, agent string) {
	if sessionID == "" {
		return
	}
	s.ptyMu.Lock()
	defer s.ptyMu.Unlock()
	for _, e := range s.ptyMap {
		if e.tag == tag && e.agent == agent {
			e.hooked.Store(true)
			if _, ok := s.ptyMap[sessionID]; !ok {
				s.ptyMap[sessionID] = e
			}
			return
		}
	}
}

// aliasPTYsByParent keys still-unaliased `n` spawns (pid-<shell pid>) by
// their session ID, found by matching a running claude's parent PID to
// the PTY's shell. This is the hook-less path: without ccdash's hooks
// installed, the tag in aliasPTYByTag never arrives, but claude still
// writes ~/.claude/sessions/<pid>.json (procs) right at startup — well
// before its first prompt creates the transcript discovery lists. When the
// shell execs claude (`$SHELL -c 'claude …'` with a single command), claude
// keeps the shell's PID, so a claude whose own PID is the PTY's matches too.
func (s *Server) aliasPTYsByParent(ctx context.Context, procs map[string]procmap.Entry) {
	s.ptyMu.Lock()
	pending := map[int]*ptyEntry{} // shell pid → entry, only if no alias yet
	for k, e := range s.ptyMap {
		if strings.HasPrefix(k, "pid-") && e.agent == "" && !e.exited.Load() {
			pending[e.sess.PID()] = e
		}
	}
	for k, e := range s.ptyMap {
		if !strings.HasPrefix(k, "pid-") {
			delete(pending, e.sess.PID())
		}
	}
	s.ptyMu.Unlock()
	if len(pending) == 0 || len(procs) == 0 {
		return
	}
	parents := parentPIDs(ctx)
	s.ptyMu.Lock()
	defer s.ptyMu.Unlock()
	for sid, pe := range procs {
		if _, ok := s.ptyMap[sid]; ok || sid == "" {
			continue
		}
		if e, ok := pending[pe.PID]; ok {
			s.ptyMap[sid] = e
		} else if e, ok := pending[parents[pe.PID]]; ok {
			s.ptyMap[sid] = e
		}
	}
}

// applyPTYProjects puts a spawned session into the project it was started
// for (ptyStartReq.Project), records its origin (ptyStartReq.Origin), its
// parent (ptyStartReq.Parent) and its role (ptyStartReq.Role), and ties its
// brief to it, once the PTY has a
// session-ID alias and the session has a row. Runs on the discovery tick
// and right after a spawn's hook made its row; each PTY is handled once,
// and a session that already has a project / origin / parent keeps it.
func (s *Server) applyPTYProjects(ctx context.Context) {
	type job struct {
		e          *ptyEntry
		sid        string
		project    string
		origin     string
		parent     string
		parentHost string
		briefID    int64
		role       string
		extStart   *model.ExtInput
		base       string
	}
	var jobs []job
	s.ptyMu.Lock()
	for k, e := range s.ptyMap {
		if (e.project != "" || e.origin != "" || e.parent != "" || e.briefID != 0 || e.role != "" || e.extStart != nil || e.base != "") && !e.projectDone && !strings.HasPrefix(k, "pid-") {
			jobs = append(jobs, job{e, k, e.project, e.origin, e.parent, e.parentHost, e.briefID, e.role, e.extStart, e.base})
		}
	}
	s.ptyMu.Unlock()
	for _, j := range jobs {
		sess, ok, err := s.db.GetSession(ctx, j.sid)
		if err != nil || !ok {
			continue // no row yet: next tick
		}
		if j.origin != "" {
			if err := s.db.SetOrigin(ctx, j.sid, j.origin); err != nil {
				log.Printf("pty origin %s: %v", j.sid, err)
				continue
			}
		}
		if j.base != "" {
			if err := s.db.SetBaseDir(ctx, j.sid, j.base); err != nil {
				log.Printf("pty base %s: %v", j.sid, err)
				continue
			}
		}
		if j.parent != "" && j.parent != j.sid {
			if err := s.db.SetParent(ctx, j.sid, j.parent, j.parentHost); err != nil {
				log.Printf("pty parent %s: %v", j.sid, err)
				continue
			}
		}
		if j.briefID != 0 {
			if err := s.db.LinkBrief(ctx, j.briefID, j.sid); err != nil {
				log.Printf("pty brief %s: %v", j.sid, err)
				continue
			}
		}
		if j.extStart != nil {
			in := *j.extStart
			in.SessionID, in.Ref = j.sid, model.ExtStartRef+j.sid
			if _, dup, err := s.db.ExtInputByRef(ctx, in.Sender, in.Ref); err != nil {
				log.Printf("pty start input %s: %v", j.sid, err)
				continue
			} else if !dup {
				if _, err := s.db.InsertExtInput(ctx, in); err != nil {
					log.Printf("pty start input %s: %v", j.sid, err)
					continue
				}
			}
		}
		if j.project != "" && sess.Project == "" {
			if err := s.db.SetProject(ctx, j.sid, j.project); err != nil {
				log.Printf("pty project %s: %v", j.sid, err)
				continue
			}
		}
		if j.role != "" && sess.Role == "" {
			// After the project: a project's orchestrator watches the one
			// it is in. A role that can't be given (no project after all)
			// is logged and dropped rather than retried forever.
			if _, err := s.db.SetRole(ctx, j.sid, j.role, ""); err != nil {
				log.Printf("pty role %s: %v", j.sid, err)
			}
		}
		s.ptyMu.Lock()
		j.e.projectDone = true
		s.ptyMu.Unlock()
	}
}

// validParent: "" or something shaped like a session / device id (also a
// host letter).
func validParent(p string) bool {
	if len(p) > 128 {
		return false
	}
	for _, c := range p {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// validOrigin: "" or a short lowercase name.
func validOrigin(o string) bool {
	if len(o) > 32 {
		return false
	}
	for _, c := range o {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// parentPIDs returns pid → ppid for every process, via one `ps` call
// (portable across darwin and linux). Empty on failure.
func parentPIDs(ctx context.Context) map[int]int {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-A", "-o", "pid=,ppid=").Output()
	m := map[int]int{}
	if err != nil {
		return m
	}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		ppid, err2 := strconv.Atoi(f[1])
		if err1 == nil && err2 == nil {
			m[pid] = ppid
		}
	}
	return m
}

// handlePTYClose terminates the PTY session and removes it from the map.
func (s *Server) handlePTYClose(w http.ResponseWriter, r *http.Request, id string) {
	s.ptyMu.Lock()
	entry, ok := s.ptyMap[id]
	if ok {
		for k, e := range s.ptyMap {
			if e == entry {
				delete(s.ptyMap, k)
			}
		}
	}
	s.ptyMu.Unlock()

	if !ok {
		http.Error(w, "pty not found", http.StatusNotFound)
		return
	}
	_ = entry.sess.Close()
	w.WriteHeader(http.StatusNoContent)
}

// handleShutdown triggers a graceful server shutdown. With ?resume=1 the
// hosted sessions are saved first, for the next collector to resume (`ccdash
// web stop --resume`, and the TUI's "Restart ccdash" against a collector
// that can't restart itself; see restart.go).
func (s *Server) handleShutdown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	if r.URL.Query().Get("resume") == "1" {
		if n, err := s.saveResumeList(r.Context()); err != nil {
			log.Printf("shutdown: save resume list: %v", err)
		} else {
			log.Printf("shutdown: %d hosted sessions saved for resume", n)
		}
	}
	w.WriteHeader(http.StatusNoContent)
	if s.cancelFn != nil {
		go s.cancelFn()
	}
}

// lookupPTY finds an entry by id, holding the lock only for the map read.
func (s *Server) lookupPTY(id string) *ptyEntry {
	s.ptyMu.Lock()
	e := s.ptyMap[id]
	s.ptyMu.Unlock()
	return e
}

// Ensure brw (bufio.ReadWriter from Hijack) satisfies io.Reader for JSON decode.
var _ io.Reader = (*bufio.ReadWriter)(nil)

// pretrust marks cwd trusted in Claude Code's config when it lies under one
// of the operator's trusted_dirs, so a new folder doesn't stop at the
// folder-trust question before claude even registers a session.
func (s *Server) pretrust(cwd string) {
	if s.db == nil {
		return
	}
	cfg, err := settings.Load(context.Background(), s.db)
	if err != nil || !claudecfg.Under(cwd, cfg.TrustedDirs) {
		return
	}
	path, err := claudecfg.Path()
	if err != nil {
		return
	}
	if changed, err := claudecfg.Trust(path, cwd); err != nil {
		log.Printf("pty: trust %s: %v", cwd, err)
	} else if changed {
		log.Printf("pty: marked %s trusted (trusted_dirs)", cwd)
	}
}
