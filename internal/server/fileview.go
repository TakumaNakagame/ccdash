package server

import (
	"errors"
	"fmt"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/fileview"
	"github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/sessfiles"
	"github.com/TakumaNakagame/ccdash/internal/settings"
	"github.com/TakumaNakagame/ccdash/internal/tunnel"
)

// The file pane (docs/decisions/0012-file-viewer.md). Every rule is applied
// here, on the machine that holds the files: the root is the session's cwd
// from this collector's DB, a request names only a path relative to it,
// and internal/fileview refuses what leaves it or may hold secrets. The hub
// only relays.
//
//	GET  /hub/fs/list?session=&dir=     tunnel only (portal)
//	GET  /hub/fs/read?session=&path=    tunnel only (portal)
//	POST /hub/fs/resolve                tunnel only (portal)
//	GET  /hub/fs/session?session=       tunnel only (portal)
//	GET  /api/sessions/{id}/files       loopback only (the TUI in remote mode)
//	POST /api/sessions/{id}/view        loopback only (ccdash mcp open_file)

// fileGate says whether a tunnel request may use the file pane, and how
// far: tree = the session's whole tree, else only the file open_file last
// showed from it.
func fileGate(r *http.Request, cfg settings.Settings, local bool) (tree bool, why string) {
	if r.Header.Get(tunnel.HeaderPeerID) != "" {
		return false, "not available to another device: only the operator's portal shows files"
	}
	switch cfg.FileView {
	case "off":
		return false, "the file viewer is OFF on this device"
	case "local":
		return local, ""
	}
	return true, ""
}

// fileIndex opens a session's files: its cwd, and what else of its own may
// be shown (internal/sessfiles).
func (s *Server) fileIndex(r *http.Request, sid string) (model.Session, *sessfiles.Index, int, error) {
	sess, ok, err := s.db.GetSession(r.Context(), sid)
	if err != nil || !ok || sid == "" {
		return model.Session{}, nil, http.StatusNotFound, errors.New("no such session")
	}
	x, err := sessfiles.ForSession(r.Context(), sess)
	if err != nil {
		return sess, nil, http.StatusNotFound, err
	}
	return sess, x, 0, nil
}

// treeGate is fileGate for what needs the whole tree; false = answered.
func treeGate(w http.ResponseWriter, r *http.Request, cfg settings.Settings, local bool) bool {
	tree, why := fileGate(r, cfg, local)
	if why == "" && !tree {
		why = "browsing files through the hub is OFF on this device (file_view = local)"
	}
	if why != "" {
		http.Error(w, why, http.StatusForbidden)
		return false
	}
	return true
}

// maxRefs caps the references one resolve request may carry.
const maxRefs = 300

// handleHubFSResolve says which of the paths in a session's replies are
// files or directories the pane can open, and where.
// POST /hub/fs/resolve {"session","refs":[…]} → {"refs":[sessfiles.Ref…]};
// one that names nothing is left out.
func (s *Server) handleHubFSResolve(w http.ResponseWriter, r *http.Request, cfg settings.Settings, local bool) {
	if !treeGate(w, r, cfg, local) {
		return
	}
	var body struct {
		Session string   `json:"session"`
		Refs    []string `json:"refs"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if len(body.Refs) > maxRefs {
		http.Error(w, "too many refs", http.StatusBadRequest)
		return
	}
	_, x, code, err := s.fileIndex(r, body.Session)
	if err != nil {
		http.Error(w, err.Error(), code)
		return
	}
	out := []sessfiles.Ref{}
	for _, ref := range body.Refs {
		if f, ok := x.Resolve(ref); ok {
			out = append(out, f)
		}
	}
	noStore(w)
	writeOK(w, map[string]any{"refs": out})
}

// handleAPISessionFiles is the file pane for a terminal: the TUI in remote
// mode (loopback token; never on the hub allowlist, which has /hub/fs/*).
// GET /api/sessions/{id}/files → {"files"}; with ?path= → {"text"}.
func (s *Server) handleAPISessionFiles(w http.ResponseWriter, r *http.Request) {
	if cfg, err := settings.Load(r.Context(), s.db); err == nil && cfg.FileView == "off" {
		writeErr(w, http.StatusForbidden, fileview.ErrOff)
		return
	}
	_, x, code, err := s.fileIndex(r, r.PathValue("id"))
	if err != nil {
		writeErr(w, code, err)
		return
	}
	noStore(w)
	p := r.URL.Query().Get("path")
	if p == "" {
		writeOK(w, map[string]any{"files": x.Files()})
		return
	}
	text, err := x.Text(p)
	if err != nil {
		writeErr(w, fileStatus(err), err)
		return
	}
	writeOK(w, map[string]any{"text": text})
}

// handleHubFSSession lists the files the session made or changed.
// GET /hub/fs/session?session= → {"cwd","files":[sessfiles.File…]}.
func (s *Server) handleHubFSSession(w http.ResponseWriter, r *http.Request, cfg settings.Settings, local bool) {
	if !treeGate(w, r, cfg, local) {
		return
	}
	sess, x, code, err := s.fileIndex(r, r.URL.Query().Get("session"))
	if err != nil {
		http.Error(w, err.Error(), code)
		return
	}
	noStore(w)
	writeOK(w, map[string]any{"cwd": sess.Cwd, "files": x.Files()})
}

// fileStatus maps fileview's errors to a status code.
func fileStatus(err error) int {
	switch {
	case errors.Is(err, fileview.ErrNotFound), errors.Is(err, fileview.ErrNoRoot):
		return http.StatusNotFound
	case errors.Is(err, fileview.ErrTooBig):
		return http.StatusRequestEntityTooLarge
	case errors.Is(err, fileview.ErrNotFile), errors.Is(err, sessfiles.ErrNotText), errors.Is(err, fileview.ErrTarget), errors.Is(err, fileview.ErrNoParent):
		return http.StatusBadRequest
	}
	return http.StatusForbidden
}

func noStore(w http.ResponseWriter) {
	h := w.Header()
	// Never kept: not by the browser, not by anything between it and us.
	h.Set("Cache-Control", "private, no-store")
	h.Set("X-Content-Type-Options", "nosniff")
}

func (s *Server) handleHubFSList(w http.ResponseWriter, r *http.Request, cfg settings.Settings, local bool) {
	if !treeGate(w, r, cfg, local) {
		return
	}
	sess, x, code, err := s.fileIndex(r, r.URL.Query().Get("session"))
	if err != nil {
		http.Error(w, err.Error(), code)
		return
	}
	at, err := x.Place(r.URL.Query().Get("dir"))
	if err != nil {
		http.Error(w, err.Error(), fileStatus(err))
		return
	}
	ents, more, err := at.Root.List(at.Rel)
	if err != nil {
		http.Error(w, err.Error(), fileStatus(err))
		return
	}
	for i := range ents {
		ents[i].Path = at.Name(ents[i].Path)
	}
	noStore(w)
	writeOK(w, map[string]any{
		"cwd":     sess.Cwd,
		"dir":     at.Path,
		"entries": ents,
		"more":    more,
	})
}

func (s *Server) handleHubFSRead(w http.ResponseWriter, r *http.Request, cfg settings.Settings, local bool) {
	tree, why := fileGate(r, cfg, local)
	if why != "" {
		http.Error(w, why, http.StatusForbidden)
		return
	}
	sess, x, code, err := s.fileIndex(r, r.URL.Query().Get("session"))
	if err != nil {
		http.Error(w, err.Error(), code)
		return
	}
	at, err := x.Place(r.URL.Query().Get("path"))
	if err != nil {
		http.Error(w, err.Error(), fileStatus(err))
		return
	}
	// The file open_file showed from this session may be read even where
	// the tree may not (file_view = local through the hub, a home-directory
	// cwd).
	shown := sess.View != nil && sess.View.Path == at.Path
	if !tree && !shown {
		http.Error(w, "through the hub this device shows only the files ccdash mcp's open_file opened (file_view = local)", http.StatusForbidden)
		return
	}
	f, err := at.Root.Read(at.Rel, shown || at.One)
	if err != nil {
		http.Error(w, err.Error(), fileStatus(err))
		return
	}
	noStore(w)
	h := w.Header()
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	h.Set("X-File-Kind", f.Kind)
	h.Set("X-File-Path", headerSafe(f.Path))
	h.Set("Last-Modified", f.ModTime.Format(http.TimeFormat))
	if ims, err := http.ParseTime(r.Header.Get("If-Modified-Since")); err == nil && !f.ModTime.Truncate(time.Second).After(ims) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	name := path.Base(f.Path)
	switch {
	case r.URL.Query().Get("download") == "1" || f.Kind == fileview.KindBinary:
		h.Set("Content-Type", "application/octet-stream")
		h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	case f.Kind == fileview.KindImage:
		h.Set("Content-Type", f.Media)
		h.Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": name}))
	default:
		// Markdown, HTML and code all go out as text: the portal draws
		// them (HTML in a sandboxed frame), the hub's origin never runs them.
		h.Set("Content-Type", "text/plain; charset=utf-8")
	}
	h.Set("Content-Length", strconv.Itoa(len(f.Data)))
	_, _ = w.Write(f.Data)
}

// headerSafe keeps a header value to printable ASCII (a path may hold
// anything); the portal only shows it.
func headerSafe(s string) string {
	var b strings.Builder
	for _, c := range s {
		if c >= 0x20 && c < 0x7f {
			b.WriteRune(c)
		} else {
			b.WriteByte('?')
		}
	}
	return b.String()
}

// handleAPIView records an open_file call (ccdash mcp, loopback with the
// token — not on the hub allowlist): the file must pass the same checks
// the pane's read does, so the agent hears at once why one can't be shown.
// POST /api/sessions/{id}/view {"path","line","heading","target"}.
func (s *Server) handleAPIView(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path    string `json:"path"`
		Line    int    `json:"line"`
		Heading string `json:"heading"`
		Target  string `json:"target"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	sess, ok, err := s.db.GetSession(r.Context(), r.PathValue("id"))
	if err != nil || !ok {
		writeErr(w, http.StatusNotFound, fmt.Errorf("no session %q", r.PathValue("id")))
		return
	}
	cfg, err := settings.Load(r.Context(), s.db)
	if err != nil {
		cfg = settings.Defaults()
	}
	v, f, err := fileview.CheckView(sess.Cwd, sess.Parent, cfg.FileView, body.Path, body.Line, body.Heading, body.Target)
	if err != nil {
		writeErr(w, fileStatus(err), err)
		return
	}
	v.At = time.Now().UTC()
	if err := s.db.SetView(r.Context(), sess.SessionID, v); err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	writeOK(w, map[string]any{"view": v, "kind": f.Kind, "size": f.Size, "mtime": f.ModTime})
}
