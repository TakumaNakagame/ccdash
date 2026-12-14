package server

// Going on after a lost connection (docs/decisions/0015-connection-lost.md).
//
// When the machine's network drops under a turn — a dock swap, Wi-Fi ⇄
// wired, sleep, a VPN reconnect — Claude Code ends the turn with "API
// Error: Connection lost mid-response" (the StopFailure hook with error
// "server_error", and an API-error entry with "apiError":"connection_failed"
// in the transcript) and waits. Nothing tells the operator; a dozen
// sessions can sit there for days.
//
// connLoop looks at every hosted session every connEvery. One whose
// transcript still ends on that error gets model.ConnNudge typed in, once
// the network answers again (connNetOK), under the message rules
// (typeBlocked: never on an approval, a question, a menu, never mid-turn)
// and these:
//   - once per error: the error entry's time is remembered, a new error
//     after the nudge is a new one;
//   - not before connQuiet after the error, not within connHandsOff of a
//     person typing into the session (the raw stream, POST /pty/input);
//   - at most connMaxPerHour nudges a session an hour, connGap apart. A
//     session that loses the connection again past that gets attention
//     needs_you (model.ConnGaveUpReason) and is left to the operator;
//   - errors older than connWindow are left alone (the work may have
//     moved on); so are sessions ccdash doesn't run.
// The settings auto_continue (off = none of this) and
// connection_check_command (how to tell the network is back) steer it.

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/attach"
	"github.com/TakumaNakagame/ccdash/internal/discovery"
	"github.com/TakumaNakagame/ccdash/internal/model"
)

// Variables so tests can shrink them.
var (
	connEvery        = 15 * time.Second
	connQuiet        = 20 * time.Second // the error settles, the operator may act first
	connHandsOff     = 2 * time.Minute  // a person typed into it this recently
	connGap          = 2 * time.Minute  // between two nudges of one session
	connWindow       = 6 * time.Hour    // older errors are the operator's
	connCheckTimeout = 10 * time.Second
	connHTTPTimeout  = 5 * time.Second
)

const connMaxPerHour = 3

// connBaseURL is the API Claude Code talks to; a variable so tests can
// point it at an httptest server.
var connBaseURL = claudeBaseURL

type connRunner struct {
	mu   sync.Mutex
	seen map[string]*connState // session id → what was done about it
}

type connState struct {
	answered time.Time   // the error entry already nudged (or given up on)
	sent     []time.Time // nudges within the last hour
}

type connAct int

const (
	connNone   connAct = iota // nothing to do (no error, or already answered)
	connWait                  // not yet: too fresh, someone typed, too soon after the last
	connSend                  // type the nudge, if the network is back and typeBlocked allows
	connGiveUp                // too many this hour: mark it for the operator
)

// connDecide is what to do about a hosted session whose transcript ends on
// the lost-connection error at errAt (zero = it doesn't), last typed into
// by a person at typed. st.sent must already be pruned to the last hour.
func connDecide(st *connState, errAt, typed, now time.Time) connAct {
	switch {
	case errAt.IsZero(), !errAt.After(st.answered), now.Sub(errAt) > connWindow:
		return connNone
	case now.Sub(errAt) < connQuiet, !typed.IsZero() && now.Sub(typed) < connHandsOff:
		return connWait
	case len(st.sent) >= connMaxPerHour:
		return connGiveUp
	case len(st.sent) > 0 && now.Sub(st.sent[len(st.sent)-1]) < connGap:
		return connWait
	}
	return connSend
}

func (s *Server) connLoop(ctx context.Context) {
	t := time.NewTicker(connEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.connTick(ctx, time.Now())
		}
	}
}

// connTick is one pass over the hosted sessions.
func (s *Server) connTick(ctx context.Context, now time.Time) {
	cfg := s.startDefaults()
	if !cfg.AutoContinue {
		return
	}
	type hosted struct {
		id string
		e  *ptyEntry
	}
	var list []hosted
	s.ptyMu.Lock()
	for id, e := range s.ptyMap {
		// A spawn is under "pid-<N>" until its session id is known, then
		// also under that id: only the session-id keys name a session.
		if e != nil && !strings.HasPrefix(id, "pid-") && e.sess.Alive() {
			list = append(list, hosted{id, e})
		}
	}
	s.ptyMu.Unlock()

	s.conn.mu.Lock()
	if s.conn.seen == nil {
		s.conn.seen = map[string]*connState{}
	}
	s.conn.mu.Unlock()

	netChecked, netOK := false, false
	live := map[string]bool{}
	for _, h := range list {
		live[h.id] = true
		x, ok, err := s.db.GetSession(ctx, h.id)
		if err != nil || !ok || x.TranscriptPath == "" {
			continue
		}
		errAt := discovery.ConnLostAt(x.TranscriptPath)
		s.conn.mu.Lock()
		st := s.conn.seen[h.id]
		if st == nil {
			st = &connState{}
			s.conn.seen[h.id] = st
		}
		st.sent = pruneHour(st.sent, now)
		act := connDecide(st, errAt, h.e.lastTyped(), now)
		s.conn.mu.Unlock()

		switch act {
		case connGiveUp:
			s.conn.mu.Lock()
			st.answered = errAt
			s.conn.mu.Unlock()
			_ = s.db.SetAttention(ctx, h.id, model.AttentionNeedsYou, model.ConnGaveUpReason)
			log.Printf("connection: %s lost the connection again after %d tries this hour; left to the operator", h.id, connMaxPerHour)
		case connSend:
			if !netChecked {
				netChecked, netOK = true, s.connNetOK(ctx, cfg.ConnCheckCommand)
			}
			if !netOK {
				continue
			}
			s.msgMu.Lock()
			why := s.typeBlocked(x, h.e, now)
			typed := why == "" && h.e.typeInto("", model.ConnNudge, false, true)
			if typed {
				s.msgLast[h.id] = now
			}
			s.msgMu.Unlock()
			if !typed {
				continue // try again next pass
			}
			s.conn.mu.Lock()
			st.answered = errAt
			st.sent = append(st.sent, now)
			s.conn.mu.Unlock()
			_, _ = s.db.AppendEvent(ctx, &model.Event{
				SessionID: h.id,
				Timestamp: now,
				EventType: model.EventNotification,
				Summary:   "ccdash: 接続切れから再開を送信",
				Payload:   json.RawMessage(`{}`),
			})
			log.Printf("connection: told %s to go on after a lost connection", h.id)
		}
	}
	s.conn.mu.Lock()
	for id, st := range s.conn.seen {
		if !live[id] && len(pruneHour(st.sent, now)) == 0 {
			delete(s.conn.seen, id)
		}
	}
	s.conn.mu.Unlock()
}

func pruneHour(ts []time.Time, now time.Time) []time.Time {
	out := ts[:0]
	for _, t := range ts {
		if now.Sub(t) < time.Hour {
			out = append(out, t)
		}
	}
	return out
}

// connNetOK says whether the network is back: the operator's
// connection_check_command exits 0, or (none set) an HTTPS request to
// Claude Code's API host gets any answer at all.
func (s *Server) connNetOK(ctx context.Context, command string) bool {
	if command = strings.TrimSpace(command); command != "" {
		ctx, cancel := context.WithTimeout(ctx, connCheckTimeout)
		defer cancel()
		shell := os.Getenv("SHELL")
		args := []string{"-i", "-c", command}
		if shell == "" {
			shell, args = "sh", []string{"-c", command}
		}
		c := exec.CommandContext(ctx, shell, args...)
		c.Env = attach.SafeEnv()
		c.WaitDelay = time.Second
		err := c.Run()
		return err == nil
	}
	u, err := url.Parse(connBaseURL())
	if err != nil || u.Host == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, connHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, u.Scheme+"://"+u.Host+"/", nil)
	if err != nil {
		return false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return true
}

// claudeBaseURL is the API host Claude Code uses here: ANTHROPIC_BASE_URL
// from the environment, else from the env block of the user's Claude Code
// settings, else the public API.
func claudeBaseURL() string {
	if v := os.Getenv("ANTHROPIC_BASE_URL"); v != "" {
		return v
	}
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".claude")
	}
	if b, err := os.ReadFile(filepath.Join(dir, "settings.json")); err == nil {
		var cfg struct {
			Env map[string]string `json:"env"`
		}
		if json.Unmarshal(b, &cfg) == nil && cfg.Env["ANTHROPIC_BASE_URL"] != "" {
			return cfg.Env["ANTHROPIC_BASE_URL"]
		}
	}
	return "https://api.anthropic.com"
}
