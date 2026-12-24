package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/hubcfg"
	"github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/plaintext"
	"github.com/TakumaNakagame/ccdash/internal/redact"
	"github.com/TakumaNakagame/ccdash/internal/settings"
	"github.com/TakumaNakagame/ccdash/internal/store"
)

// The outbox (docs/decisions/0021 §6): a message to a session on a machine
// that can't be reached right now — it is off, or the hub is — stays here,
// on the sender's machine, and goes out by itself later. The receiving
// collector treats it like any other tell: it names the sender from what
// the hub authenticated and delivers when that is safe (message.go).

// Vars so tests can run the outbox fast.
var (
	outboxTick = 10 * time.Second // nothing is asked of the hub while it is empty
	// outboxKeep: after this a message is given up; its sender hears of it
	// in the result of its next set_status.
	outboxKeep = 7 * 24 * time.Hour
)

var messageUID = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

// handleAPIOutbox keeps a message ccdash mcp couldn't send. Loopback token
// only: it is neither on the hub allowlist nor a peer route.
// POST /api/outbox {"uid","text","from_session","from_ref","to_ref","to_session","to_host"} → {"id"}
func (s *Server) handleAPIOutbox(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req store.Outgoing
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	text, err := plaintext.Check(req.Text)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !messageUID.MatchString(req.UID) || req.ToRef == "" && req.ToSession == "" {
		http.Error(w, "uid and a target are required", http.StatusBadRequest)
		return
	}
	if _, ok, err := s.db.GetSession(ctx, req.FromSession); err != nil || !ok {
		http.Error(w, "from_session is not a session of this machine", http.StatusForbidden)
		return
	}
	id, err := s.db.InsertOutMessage(ctx, model.OutMessage{
		UID: req.UID, FromSession: req.FromSession, FromRef: req.FromRef,
		ToRef: req.ToRef, ToSession: req.ToSession, ToHost: req.ToHost, Text: redact.String(text),
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeOK(w, map[string]any{"id": id})
}

func (s *Server) outboxLoop(ctx context.Context) {
	t := time.NewTicker(outboxTick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.sendOutbox(ctx)
	}
}

// sendOutbox tries every waiting message once.
func (s *Server) sendOutbox(ctx context.Context) {
	ms, err := s.db.PendingOutMessages(ctx)
	if err != nil || len(ms) == 0 {
		return
	}
	now := time.Now()
	keep := ms[:0]
	for _, m := range ms {
		if now.Sub(m.CreatedAt) > outboxKeep {
			s.finishOut(ctx, m, model.OutFailed, "the other machine could not be reached for a week")
			continue
		}
		keep = append(keep, m)
	}
	hc, err := hubcfg.Load()
	if err != nil || len(keep) == 0 {
		return // not joined (yet): keep them
	}
	if cfg, err := settings.Load(ctx, s.db); err == nil && !cfg.HubEnabled {
		return
	}
	hub := strings.TrimRight(hc.URL, "/")
	devs, err := store.NewHubPeer(hub, hc.Token).HubDevices(ctx)
	if err != nil {
		return
	}
	// One message at a time per target, oldest first: a failed try stops
	// the ones after it from overtaking.
	stuck := map[string]bool{}
	for _, m := range keep {
		target := m.ToHost + "\t" + m.ToSession + "\t" + m.ToRef
		if stuck[target] {
			continue
		}
		done, why := sendOut(ctx, hub, hc.Token, devs, m)
		switch {
		case !done:
			stuck[target] = true
		case why == "":
			s.finishOut(ctx, m, model.OutSent, "")
		default:
			s.finishOut(ctx, m, model.OutFailed, why)
		}
	}
}

func (s *Server) finishOut(ctx context.Context, m model.OutMessage, state, why string) {
	if err := s.db.FinishOutMessage(ctx, m.ID, state, redact.String(truncate(why, 300))); err != nil {
		log.Printf("outbox %d: %v", m.ID, err)
		return
	}
	log.Printf("outbox %d from %s: %s %s", m.ID, m.FromSession, state, why)
}

// sendOut hands one message to its machine. done false = try again later;
// done with why = it will never arrive.
func sendOut(ctx context.Context, hub, token string, devs []store.HubDevice, m model.OutMessage) (done bool, why string) {
	host := m.ToHost
	if host == "" {
		host = strings.TrimRight(m.ToRef, "0123456789")
	}
	var dev *store.HubDevice
	for i, d := range devs {
		if d.ID == host || strings.EqualFold(d.Name, host) || d.Letter != "" && strings.EqualFold(d.Letter, host) {
			dev = &devs[i]
			break
		}
	}
	if dev == nil {
		return true, fmt.Sprintf("the hub knows no machine %q", host)
	}
	if !dev.Online {
		return false, ""
	}
	st := store.NewHubPeer(hub+"/api/d/"+url.PathEscape(dev.ID), token)
	sid := m.ToSession
	if sid == "" {
		for _, archived := range []bool{false, true} {
			ss, err := st.ListSessions(ctx, archived)
			if err != nil {
				return outFailure(err)
			}
			for _, x := range ss {
				if x.SessionID == m.ToRef || model.MatchesRef(m.ToRef, dev.Letter, x.Num) {
					sid = x.SessionID
				}
			}
			if sid != "" {
				break
			}
		}
		if sid == "" {
			return true, fmt.Sprintf("%s has no session %s", dev.Name, m.ToRef)
		}
	}
	if _, err := st.TellSession(ctx, sid, store.Tell{Text: m.Text, FromSession: m.FromSession, FromRef: m.FromRef, UID: m.UID}); err != nil {
		return outFailure(err)
	}
	return true, ""
}

// outFailure sorts an error: a refusal is final, anything that may pass
// (no answer, a gateway error, too many messages, a token being renewed)
// is tried again.
func outFailure(err error) (done bool, why string) {
	if store.Unreachable(err) {
		return false, ""
	}
	var se *store.StatusError
	if errors.As(err, &se) && (se.Code == http.StatusTooManyRequests || se.Code == http.StatusUnauthorized) {
		return false, ""
	}
	return true, err.Error()
}

// handleAPIMail is what a session collects with its own set_status: the
// messages waiting for it when its claude runs outside ccdash (nothing can
// be typed into that one), and the ones it wrote that will never arrive.
// Loopback token only. POST /api/sessions/{id}/mail
func (s *Server) handleAPIMail(w http.ResponseWriter, r *http.Request) {
	ctx, sid := r.Context(), r.PathValue("id")
	out := store.Mail{Messages: []string{}, Failed: []model.OutMessage{}}
	failed, err := s.db.TakeFailedOutMessages(ctx, sid)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out.Failed = append(out.Failed, failed...)
	s.msgMu.Lock()
	defer s.msgMu.Unlock()
	s.ptyMu.Lock()
	e := s.ptyMap[sid]
	s.ptyMu.Unlock()
	if e == nil || !e.sess.Alive() {
		ms, err := s.db.PendingMessages(ctx)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		for _, m := range ms {
			if m.SessionID != sid {
				continue
			}
			if err := s.db.MarkMessageDelivered(ctx, m.ID, model.MessageRead); err != nil {
				break
			}
			out.Messages = append(out.Messages, messageText(m))
		}
	}
	writeOK(w, out)
}
