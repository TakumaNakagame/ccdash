package server

// Restarting things without losing the hosted claude sessions:
//
//   - POST /pty/{key}/restart kills one hosted claude and starts
//     `claude --resume <session>` in its place (same key, cwd and size).
//   - POST /api/restart saves the hosted sessions to resume-on-start.json and
//     stops the server with ErrRestart, on which `ccdash server` or
//     `ccdash web` (the ones that set CanRestart) re-execs itself — the
//     TUI's "Restart ccdash" uses it. `ccdash web stop --resume`, and the
//     TUI against a collector without /api/restart, do the same save via
//     POST /shutdown?resume=1, which stops the collector for good (and with
//     it a `ccdash web` that runs it) — the next start resumes.
//   - Whichever way the server stops, its hosted claudes are closed
//     (ListenAndServe), so a resumed claude never runs next to the old one.
//   - On start, resumeSaved brings back what a recent save lists. The file
//     is consumed once and ignored when stale, so a reboot days later does
//     not suddenly launch claude everywhere.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/paths"
	"github.com/TakumaNakagame/ccdash/internal/tracing"
	"github.com/TakumaNakagame/ccdash/internal/tunnel"
)

// ErrRestart is what ListenAndServe returns after POST /api/restart: the
// caller re-execs the collector.
var ErrRestart = errors.New("ccdash: collector restart requested")

// resumeMaxAge bounds how old a resume-on-start.json may be to be honored.
const resumeMaxAge = 10 * time.Minute

// resumeEntry is one hosted session to bring back after a restart.
type resumeEntry struct {
	SessionID string `json:"sessionId"`
	Cwd       string `json:"cwd"`
	Cols      int    `json:"cols"`
	Rows      int    `json:"rows"`
	// Cut is what the restart did to it: model.RestartKindWork,
	// RestartKindAsk or "" (it was idle). Num / Title / Why are for the
	// report (model.RestartResult).
	Cut   string `json:"cut,omitempty"`
	Num   int64  `json:"num,omitempty"`
	Title string `json:"title,omitempty"`
	Why   string `json:"why,omitempty"`
}

func (e resumeEntry) blocker(why string) model.RestartBlocker {
	return model.RestartBlocker{SessionID: e.SessionID, Num: e.Num, Title: e.Title, Why: why, Kind: e.Cut}
}

func resumeFilePath() (string, error) {
	dir, err := paths.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "resume-on-start.json"), nil
}

// sessionKeyOf returns the session-ID key of the PTY known as key (key
// itself unless it is a pid-<N> key), or "" while it has no alias yet.
// Caller holds ptyMu.
func (s *Server) sessionKeyOf(key string) (string, *ptyEntry) {
	e, ok := s.ptyMap[key]
	if !ok {
		return "", nil
	}
	if !strings.HasPrefix(key, "pid-") {
		return key, e
	}
	for k, o := range s.ptyMap {
		if o == e && !strings.HasPrefix(k, "pid-") {
			return k, e
		}
	}
	return "", e
}

// saveResumeList writes the hosted sessions for the next start to resume.
func (s *Server) saveResumeList(ctx context.Context) (int, error) {
	list := s.planRestart(ctx).resume
	return len(list), writeResumeList(list)
}

func writeResumeList(list []resumeEntry) error {
	p, err := resumeFilePath()
	if err != nil {
		return err
	}
	if len(list) == 0 {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	b, _ := json.Marshal(list)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// Variables so tests can shrink them.
var (
	resumeGap   = 2 * time.Second  // between two resumes: every claude spins up its MCP servers
	resumeWatch = 20 * time.Second // a resumed claude that exits this soon did not come back
)

// resumeSaved starts `claude --resume` for each session in a fresh
// resume-on-start.json. One whose work the restart cut off is told to go
// on (model.RestartNudge) in the same start; one that was showing a
// question is left to the operator. Each session leaves the file BEFORE it
// is started, so a collector that dies halfway resumes only the rest next
// time and no session is ever told twice.
func (s *Server) resumeSaved() {
	p, err := resumeFilePath()
	if err != nil {
		return
	}
	fi, err := os.Stat(p)
	if err != nil {
		return
	}
	b, err := os.ReadFile(p)
	var list []resumeEntry
	if err != nil || time.Since(fi.ModTime()) > resumeMaxAge || json.Unmarshal(b, &list) != nil || len(list) == 0 {
		_ = os.Remove(p)
		return
	}
	ctx, end := tracing.Span(context.Background(), "collector.resume_saved",
		attribute.Int("ccdash.sessions", len(list)))
	defer end(nil)
	s.restartMu.Lock()
	s.restartResult = &model.RestartResult{At: time.Now()}
	s.restartMu.Unlock()
	note := func(f func(r *model.RestartResult)) {
		s.restartMu.Lock()
		f(s.restartResult)
		s.restartMu.Unlock()
	}
	fail := func(e resumeEntry, why string) {
		log.Printf("resume %s: %s", e.SessionID, why)
		_ = s.db.SetAttention(ctx, e.SessionID, model.AttentionNeedsYou, model.RestartFailedReason+": "+why)
		note(func(r *model.RestartResult) { r.Failed = append(r.Failed, e.blocker(why)) })
	}
	type started struct {
		e  resumeEntry
		pe *ptyEntry
	}
	var up []started
	for i, e := range list {
		if i > 0 {
			time.Sleep(resumeGap)
		}
		if err := writeResumeList(list[i+1:]); err != nil {
			// Not knowing who was already told, tell nobody.
			log.Printf("resume: %v; stopping here", err)
			return
		}
		if di, err := os.Stat(e.Cwd); err != nil || !di.IsDir() {
			fail(e, "フォルダがありません")
			continue
		}
		req := ptyStartReq{SessionID: e.SessionID, ResumeID: e.SessionID, Cwd: e.Cwd, Cols: e.Cols, Rows: e.Rows}
		if e.Cut == model.RestartKindWork {
			req.Prompt = model.RestartNudge
		}
		if _, _, _, err := s.startPTY(ctx, req); err != nil {
			fail(e, err.Error())
			continue
		}
		if pe := s.lookupPTY(e.SessionID); pe != nil {
			up = append(up, started{e, pe})
		}
		if e.Cut == model.RestartKindAsk {
			_ = s.db.SetAttention(ctx, e.SessionID, model.AttentionNeedsYou, model.RestartAskReason)
		}
		note(func(r *model.RestartResult) {
			switch r.Resumed++; e.Cut {
			case model.RestartKindWork:
				r.Continued = append(r.Continued, e.blocker(e.Why))
			case model.RestartKindAsk:
				r.Asked = append(r.Asked, e.blocker(e.Why))
			}
		})
		log.Printf("resumed %s after restart (%s)", e.SessionID, cmp.Or(e.Cut, "idle"))
	}
	// A claude that exits before its first hook did not come back (its
	// transcript is gone, the login is broken …): nobody would notice.
	for until := time.Now().Add(resumeWatch); len(up) > 0 && time.Now().Before(until); time.Sleep(200 * time.Millisecond) {
		up = slices.DeleteFunc(up, func(x started) bool {
			if x.pe.hooked.Load() {
				return true
			}
			if x.pe.sess.Alive() {
				return false
			}
			note(func(r *model.RestartResult) {
				same := func(b model.RestartBlocker) bool { return b.SessionID == x.e.SessionID }
				r.Resumed--
				r.Continued, r.Asked = slices.DeleteFunc(r.Continued, same), slices.DeleteFunc(r.Asked, same)
			})
			fail(x.e, "claude が起動してすぐ終了しました")
			return true
		})
	}
	note(func(r *model.RestartResult) { r.Done = true })
}

// closeAllPTYs ends every hosted claude (when the server stops).
func (s *Server) closeAllPTYs() {
	s.ptyMu.Lock()
	seen := map[*ptyEntry]bool{}
	for _, e := range s.ptyMap {
		seen[e] = true
	}
	s.ptyMap = map[string]*ptyEntry{}
	s.ptyMu.Unlock()
	for e := range seen {
		_ = e.sess.Close()
	}
}

// handlePTYRestart: kill the claude in PTY id and resume its session in a
// new PTY under the same session key. 409 while the PTY has no session yet
// (a fresh spawn before its first prompt — nothing to resume).
func (s *Server) handlePTYRestart(w http.ResponseWriter, r *http.Request, id string) {
	s.ptyMu.Lock()
	sid, entry := s.sessionKeyOf(id)
	s.ptyMu.Unlock()
	if entry == nil {
		http.Error(w, "pty not found", http.StatusNotFound)
		return
	}
	if sid == "" {
		http.Error(w, "this claude has no session yet — nothing to resume", http.StatusConflict)
		return
	}
	sess, ok, err := s.db.GetSession(r.Context(), sid)
	if err != nil || !ok || sess.Cwd == "" {
		http.Error(w, "session cwd unknown", http.StatusConflict)
		return
	}
	cols, rows := entry.size()
	s.ptyMu.Lock()
	for k, e := range s.ptyMap {
		if e == entry {
			delete(s.ptyMap, k)
		}
	}
	s.ptyMu.Unlock()
	_ = entry.sess.Close()
	select {
	case <-entry.sess.ChildExit():
	case <-time.After(5 * time.Second):
	}
	key, _, code, err := s.startPTY(r.Context(), ptyStartReq{SessionID: sid, ResumeID: sid, Cwd: sess.Cwd, Cols: cols, Rows: rows})
	if err != nil {
		http.Error(w, err.Error(), code)
		return
	}
	writeOK(w, map[string]string{"ptyKey": key})
}

// handleRestart: POST /api/restart — save the hosted sessions and re-exec the
// collector, which resumes them on start. With {"when":"idle"} it only
// schedules that for when no hosted claude is busy (restartwait.go). 501
// where the process can't re-exec itself (CanRestart unset).
func (s *Server) handleRestart(w http.ResponseWriter, r *http.Request) {
	if !s.CanRestart || s.cancelFn == nil {
		writeErr(w, http.StatusNotImplemented, errors.New("this collector cannot restart itself; restart it from where it runs"))
		return
	}
	var req restartReq
	if r.ContentLength != 0 {
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("bad body: %w", err))
			return
		}
	}
	switch req.When {
	case "", model.RestartNow:
	case model.RestartWhenIdle:
		writeOK(w, s.scheduleRestart(req))
		return
	default:
		writeErr(w, http.StatusBadRequest, fmt.Errorf(`when must be "now" or "idle"`))
		return
	}
	// Cutting sessions off mid-work is a person's decision, made where they
	// see which ones: never another machine's (ccdash mcp only schedules).
	if r.Header.Get(tunnel.HeaderPeerID) != "" {
		writeErr(w, http.StatusForbidden, errors.New(`another device can only schedule a restart ({"when":"idle"}): restarting now cuts sessions off, which only the operator does`))
		return
	}
	s.cancelScheduledRestart("") // an immediate restart supersedes it
	n, err := s.restartNow(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeOK(w, map[string]int{"resuming": n})
}

// restartNow saves the hosted sessions and stops the server with
// ErrRestart a moment later (so a reply, and the hub's relay of it, goes
// out first).
func (s *Server) restartNow(ctx context.Context) (n int, err error) {
	ctx, end := tracing.Span(ctx, "collector.restart")
	defer func() { end(err) }()
	n, err = s.saveResumeList(ctx)
	if err != nil {
		return 0, fmt.Errorf("save resume list: %w", err)
	}
	log.Printf("restart requested; %d hosted sessions will be resumed", n)
	go func() {
		time.Sleep(300 * time.Millisecond)
		s.restartAsked.Store(true)
		s.cancelFn()
	}()
	return n, nil
}
