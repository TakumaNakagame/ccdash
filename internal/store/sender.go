package store

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// Sender is the Store of `ccdash mcp --sender` (docs/decisions/0014): a
// Remote that carries a registered outside sender's token instead of the
// collector's own. The collector lets that token read what ccdash mcp's
// viewing tools read (server.senderReadRoutes); a sender's own work goes
// to /ext: starting a session (whose parent is the sender), messaging one
// of those, its my_sessions mark. Every other write is refused by the
// collector — ccdash mcp offers no tool for one in this mode either.
type Sender struct {
	*Remote
}

// NewSender builds a Sender for the collector at baseURL.
func NewSender(baseURL, senderToken string) *Sender {
	r := NewRemote(baseURL, senderToken)
	r.bearer = true
	r.ptyList = "/ext/pty"
	return &Sender{Remote: r}
}

// SenderInfo is GET /ext/whoami: who the token is, its my_sessions mark
// and the few settings ccdash mcp reads (attach_enabled, default_model,
// default_effort).
type SenderInfo struct {
	Name           string            `json:"name"`
	Label          string            `json:"label"`
	Color          string            `json:"color"`
	ChildrenSeenAt int64             `json:"children_seen_at"`
	Settings       map[string]string `json:"settings"`
}

func (s *Sender) Whoami(ctx context.Context) (SenderInfo, error) {
	var out SenderInfo
	err := s.doJSON(ctx, 5*time.Second, http.MethodGet, "/ext/whoami", nil, nil, &out)
	return out, err
}

// AllSettings is whoami's settings: a sender reads no others.
func (s *Sender) AllSettings(ctx context.Context) (map[string]string, error) {
	who, err := s.Whoami(ctx)
	if err != nil {
		return nil, err
	}
	if who.Settings == nil {
		return map[string]string{}, nil
	}
	return who.Settings, nil
}

func (s *Sender) GetSetting(ctx context.Context, key string) (string, error) {
	all, err := s.AllSettings(ctx)
	if err != nil {
		return "", err
	}
	return all[key], nil
}

// StartSession goes to POST /ext/start: the collector makes the sender the
// parent (req.Parent is not sent) and refuses resumes and roles.
func (s *Sender) StartSession(ctx context.Context, req StartRequest) (Started, error) {
	if req.ResumeID != "" || req.SessionID != "" {
		return Started{}, fmt.Errorf("a sender starts new sessions only")
	}
	body := map[string]any{
		"cwd": req.Cwd, "prompt": req.Prompt, "project": req.Project, "permissionMode": req.PermissionMode,
		"model": req.Model, "effort": req.Effort, "plain": req.Plain,
		"workdir": req.Workdir, "inPlace": req.InPlace, "workdirRule": req.WorkdirRule,
	}
	var out Started
	err := s.doJSON(ctx, orchestratedTimeout, http.MethodPost, "/ext/start", nil, body, &out)
	return out, err
}

// TellSession goes to POST /ext/sessions/{id}/message: the collector names
// the sender itself (t.FromSession / FromRef are not sent).
func (s *Sender) TellSession(ctx context.Context, sessionID string, t Tell) (Told, error) {
	var out Told
	err := s.doJSON(ctx, tellTimeout, http.MethodPost, "/ext/sessions/"+url.PathEscape(sessionID)+"/message", nil,
		map[string]string{"text": t.Text}, &out)
	return out, err
}

// SetChildrenSeen stamps the sender's own my_sessions mark (sessionID is
// the sender's "sender:<name>" and not sent).
func (s *Sender) SetChildrenSeen(ctx context.Context, _ string, at time.Time) error {
	return s.doJSON(ctx, mutationTimeout, http.MethodPost, "/ext/children-seen", nil, map[string]int64{"at": at.UnixMilli()}, nil)
}

// Peers: a front end can't use Claude Code's SendMessage.
func (s *Sender) Peers(ctx context.Context) (map[string]string, error) {
	return map[string]string{}, nil
}
