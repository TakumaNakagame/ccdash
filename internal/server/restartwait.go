package server

// Scheduled restarts: POST /api/restart {"when":"idle"} doesn't stop
// anything yet. The collector checks every restartCheckEvery whether any
// hosted claude is busy (restartBusy) — working, holding an approval or a
// question, or declared waiting on something in the background — and once
// none has been for restartQuiet it restarts the way POST /api/restart
// always has (save, re-exec, resume each session). Nobody's turn is cut
// off; people get a warning meanwhile (GET /api/restart, carried by the
// hub to the portal and the app). A schedule that waits past its deadline
// gives up instead of forcing it. DELETE /api/restart cancels it.

import (
	"context"
	"log"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/discovery"
	"github.com/TakumaNakagame/ccdash/internal/model"
)

// Vars so tests can run the wait fast.
var (
	restartCheckEvery = 2 * time.Second
	restartQuiet      = 4 * time.Second // idle this long in a row: two clear looks
)

const (
	restartDefaultTimeout = 2 * time.Hour
	restartMaxTimeout     = 24 * time.Hour
	restartLastKeep       = 30 * time.Minute // how long "cancelled" / "expired" is reported
	restartResultKeep     = 24 * time.Hour   // how long what a restart did is reported
)

// restartReq is the body of POST /api/restart.
type restartReq struct {
	When       string `json:"when"`
	TimeoutMin int    `json:"timeout_min"`
	By         string `json:"by"`
}

// restartSchedule is the pending scheduled restart (Server.restartSched).
type restartSchedule struct {
	since, deadline time.Time
	by              string
	stop            context.CancelFunc
}

// scheduleRestart starts (or keeps) a scheduled restart and returns the
// state. Asking again while one is pending keeps the first, with the later
// deadline.
func (s *Server) scheduleRestart(req restartReq) model.RestartState {
	timeout := time.Duration(req.TimeoutMin) * time.Minute
	if timeout <= 0 {
		timeout = restartDefaultTimeout
	}
	timeout = min(timeout, restartMaxTimeout)
	by := strings.TrimSpace(req.By)
	if len(by) > 32 {
		by = by[:32]
	}
	now := time.Now()
	s.restartMu.Lock()
	if p := s.restartSched; p != nil {
		if d := now.Add(timeout); d.After(p.deadline) {
			p.deadline = d
		}
		s.restartMu.Unlock()
		return s.restartState(context.Background())
	}
	parent := s.ctx
	if parent == nil {
		parent = context.Background()
	}
	ctx, stop := context.WithCancel(parent)
	s.restartSched = &restartSchedule{since: now, deadline: now.Add(timeout), by: by, stop: stop}
	s.restartLast, s.restartLastAt = "", time.Time{}
	s.restartMu.Unlock()
	log.Printf("restart scheduled for when the hosted sessions are idle (by %q, gives up after %s)", by, timeout)
	go s.restartWaitLoop(ctx)
	return s.restartState(context.Background())
}

// cancelScheduledRestart drops the pending schedule; why ("cancelled",
// "expired", or "" when a restart supersedes it) is reported for a while.
func (s *Server) cancelScheduledRestart(why string) bool {
	s.restartMu.Lock()
	defer s.restartMu.Unlock()
	p := s.restartSched
	if p == nil {
		return false
	}
	p.stop()
	s.restartSched = nil
	if why != "" {
		s.restartLast, s.restartLastAt = why, time.Now()
		log.Printf("scheduled restart %s", why)
	}
	return true
}

// restartWaitLoop restarts once nothing has been busy for restartQuiet.
func (s *Server) restartWaitLoop(ctx context.Context) {
	t := time.NewTicker(restartCheckEvery)
	defer t.Stop()
	var clearSince time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.restartMu.Lock()
		p := s.restartSched
		var deadline time.Time
		if p != nil {
			deadline = p.deadline
		}
		s.restartMu.Unlock()
		if p == nil {
			return
		}
		if time.Now().After(deadline) {
			s.cancelScheduledRestart("expired")
			return
		}
		if len(s.planRestart(ctx).busy) > 0 {
			clearSince = time.Time{}
			continue
		}
		if clearSince.IsZero() {
			clearSince = time.Now()
		}
		if time.Since(clearSince) < restartQuiet {
			continue
		}
		s.restartMu.Lock()
		if s.restartSched != p { // cancelled meanwhile
			s.restartMu.Unlock()
			return
		}
		s.restartSched = nil
		s.restartMu.Unlock()
		log.Printf("scheduled restart: the hosted sessions are idle; restarting")
		if _, err := s.restartNow(ctx); err != nil {
			log.Printf("scheduled restart: %v", err)
			s.restartMu.Lock()
			s.restartLast, s.restartLastAt = "failed", time.Now()
			s.restartMu.Unlock()
		}
		return
	}
}

// hostedRow is one hosted claude and the session it holds.
type hostedRow struct {
	e *ptyEntry
	x model.Session
}

// hostedRows lists the live PTYs that hold a known session, one session
// each: a PTY can have been keyed by more than one id (/clear starts a new
// one), and only the one used last is what runs in it.
func (s *Server) hostedRows(ctx context.Context) (rows []hostedRow, unregistered int) {
	s.ptyMu.Lock()
	ids := map[*ptyEntry][]string{}
	for k, e := range s.ptyMap {
		if !e.sess.Alive() {
			continue
		}
		if strings.HasPrefix(k, "pid-") {
			if _, ok := ids[e]; !ok {
				ids[e] = nil
			}
		} else {
			ids[e] = append(ids[e], k)
		}
	}
	s.ptyMu.Unlock()
	for e, sids := range ids {
		if len(sids) == 0 {
			unregistered++
			continue
		}
		best := hostedRow{e: e}
		for _, sid := range sids {
			x, ok, err := s.db.GetSession(ctx, sid)
			if err == nil && ok && (best.x.SessionID == "" || x.LastActivity.After(best.x.LastActivity)) {
				best.x = x
			}
		}
		if best.x.SessionID != "" {
			rows = append(rows, best)
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].x.Num < rows[j].x.Num })
	return rows, unregistered
}

// restartBusy says what a restart would do to a hosted session: kind work
// (its turn, or what it waits for in the background, is cut off), ask (it
// shows the operator a question --resume won't bring back), or "" — idle,
// waiting for the operator's next prompt, stopped by them (Esc), or not
// even up yet: a claude that has not got past its start (the folder-trust
// question) since ccdash launched it has no work to lose.
func restartBusy(e *ptyEntry, x model.Session) (kind, why string) {
	screen := screenReason(e)
	if !e.hooked.Load() && x.Status != model.StatusActive && !x.LastActivity.After(e.started) && (screen != "" || promptUnsure(e)) {
		return "", ""
	}
	switch {
	case x.PendingCount > 0:
		return model.RestartKindAsk, "承認待ち"
	case screen != "":
		return model.RestartKindAsk, screen
	case x.Attention == model.AttentionNeedsYou && x.Status == model.StatusActive:
		return model.RestartKindAsk, x.AttentionReason
	case x.Status == model.StatusActive:
		if discovery.Interrupted(x.TranscriptPath) {
			return "", "" // Esc fires no Stop hook
		}
		return model.RestartKindWork, "作業中"
	case x.Wait == model.WaitBackground:
		why = model.WaitLabel(x.Wait)
		if x.WaitNote != "" {
			why += ": " + x.WaitNote
		}
		return model.RestartKindWork, why
	case promptUnsure(e):
		return model.RestartKindAsk, "入力待ちの画面か確かめられない"
	}
	return "", ""
}

// restartPlan is what a restart now would do: the sessions to resume (with
// what it cuts off), how many archived ones it lets end, and how many
// claudes have no session to resume.
type restartPlan struct {
	resume       []resumeEntry
	busy         []model.RestartBlocker
	archived     int
	unregistered int
}

func (s *Server) planRestart(ctx context.Context) restartPlan {
	rows, unreg := s.hostedRows(ctx)
	p := restartPlan{unregistered: unreg}
	for _, r := range rows {
		kind, why := restartBusy(r.e, r.x)
		if r.x.Archived && kind == "" {
			p.archived++ // put away and idle: opening it resumes it
			continue
		}
		if kind != "" {
			p.busy = append(p.busy, model.RestartBlocker{SessionID: r.x.SessionID, Num: r.x.Num, Title: r.x.DisplayTitle(), Why: why, Kind: kind})
		}
		if r.x.Cwd == "" {
			continue // --resume would start in the collector's directory and refuse
		}
		c, rw := r.e.size()
		p.resume = append(p.resume, resumeEntry{SessionID: r.x.SessionID, Cwd: r.x.Cwd, Cols: c, Rows: rw,
			Cut: kind, Num: r.x.Num, Title: r.x.DisplayTitle(), Why: why})
	}
	return p
}

// restartState is what GET /api/restart reports.
func (s *Server) restartState(ctx context.Context) model.RestartState {
	st := model.RestartState{CanRestart: s.CanRestart && s.cancelFn != nil, Waiting: []model.RestartBlocker{}}
	s.restartMu.Lock()
	if p := s.restartSched; p != nil {
		st.Pending, st.Since, st.Deadline, st.By = true, p.since, p.deadline, p.by
	}
	if s.restartLast != "" && time.Since(s.restartLastAt) < restartLastKeep {
		st.Last, st.LastAt = s.restartLast, s.restartLastAt
	}
	if r := s.restartResult; r != nil && time.Since(r.At) < restartResultKeep {
		c := *r
		c.Continued, c.Asked, c.Failed = slices.Clone(r.Continued), slices.Clone(r.Asked), slices.Clone(r.Failed)
		st.Result = &c
	}
	s.restartMu.Unlock()
	p := s.planRestart(ctx)
	st.Hosted, st.Unregistered, st.Archived = len(p.resume), p.unregistered, p.archived
	st.Busy = append([]model.RestartBlocker{}, p.busy...)
	if st.Pending {
		st.Waiting = append(st.Waiting, p.busy...)
	}
	return st
}

// handleRestartState: GET /api/restart.
func (s *Server) handleRestartState(w http.ResponseWriter, r *http.Request) {
	writeOK(w, s.restartState(r.Context()))
}

// handleRestartCancel: DELETE /api/restart — cancel a scheduled restart.
func (s *Server) handleRestartCancel(w http.ResponseWriter, r *http.Request) {
	s.cancelScheduledRestart("cancelled")
	writeOK(w, s.restartState(r.Context()))
}
