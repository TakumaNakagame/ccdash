package store

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/TakumaNakagame/ccdash/internal/usage"
	"github.com/TakumaNakagame/ccdash/internal/views"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/accounts"
	"github.com/TakumaNakagame/ccdash/internal/auth"
	"github.com/TakumaNakagame/ccdash/internal/db"
	"github.com/TakumaNakagame/ccdash/internal/fileview"
	"github.com/TakumaNakagame/ccdash/internal/hubcfg"
	"github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/paths"
	"github.com/TakumaNakagame/ccdash/internal/redact"
	"github.com/TakumaNakagame/ccdash/internal/sessfiles"
	"github.com/TakumaNakagame/ccdash/internal/settings"
	"github.com/TakumaNakagame/ccdash/internal/summarize"
	"github.com/TakumaNakagame/ccdash/internal/tasks"
	"github.com/TakumaNakagame/ccdash/internal/transcript"
)

// Local implements Store directly against the embedded/managed collector's
// SQLite DB and the on-disk transcript files. This is ccdash's original
// same-host behavior, predating remote mode.
type Local struct {
	db     *db.DB
	client *http.Client
}

// NewLocal wraps d. The returned Store's DecideApproval reaches the
// collector on 127.0.0.1:paths.DefaultPort — the same loopback address the
// embedded or `-k`/`ccdash server` collector listens on.
func NewLocal(d *db.DB) *Local {
	return &Local{db: d, client: &http.Client{Timeout: 5 * time.Second}}
}

func (l *Local) ListSessions(ctx context.Context, archived bool) ([]model.Session, error) {
	ss, err := l.db.ListSessions(ctx, archived)
	return hubcfg.WithLetter(ss), err
}

func (l *Local) ListPendingApprovals(ctx context.Context) ([]model.Approval, error) {
	return l.db.ListPendingApprovals(ctx)
}

func (l *Local) SetArchived(ctx context.Context, sessionID string, v bool) error {
	return l.db.SetArchived(ctx, sessionID, v)
}

func (l *Local) SetColor(ctx context.Context, sessionID, color string) error {
	return l.db.SetColor(ctx, sessionID, color)
}

func (l *Local) SetWait(ctx context.Context, sessionID, kind, note string) error {
	return l.db.SetWait(ctx, sessionID, kind, redact.String(note))
}

func (l *Local) OpenFile(ctx context.Context, sessionID string, req FileViewRequest) (FileViewResult, error) {
	sess, ok, err := l.db.GetSession(ctx, sessionID)
	if err != nil {
		return FileViewResult{}, err
	}
	if !ok {
		return FileViewResult{}, fmt.Errorf("no session %q", sessionID)
	}
	cfg, err := settings.Load(ctx, l.db)
	if err != nil {
		cfg = settings.Defaults()
	}
	v, f, err := fileview.CheckView(sess.Cwd, sess.Parent, cfg.FileView, req.Path, req.Line, req.Heading, req.Target)
	if err != nil {
		return FileViewResult{}, err
	}
	v.At = time.Now().UTC()
	if err := l.db.SetView(ctx, sessionID, v); err != nil {
		return FileViewResult{}, err
	}
	return FileViewResult{View: v, Kind: f.Kind, Size: f.Size, MTime: f.ModTime}, nil
}

func (l *Local) files(ctx context.Context, sessionID string) (*sessfiles.Index, error) {
	sess, ok, err := l.db.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("no session %q", sessionID)
	}
	if cfg, err := settings.Load(ctx, l.db); err == nil && cfg.FileView == "off" {
		return nil, fileview.ErrOff
	}
	return sessfiles.ForSession(ctx, sess)
}

func (l *Local) SessionFiles(ctx context.Context, sessionID string) ([]sessfiles.File, error) {
	x, err := l.files(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	return x.Files(), nil
}

func (l *Local) SessionFile(ctx context.Context, sessionID, path string) (string, error) {
	x, err := l.files(ctx, sessionID)
	if err != nil {
		return "", err
	}
	return x.Text(path)
}

func (l *Local) SetLater(ctx context.Context, sessionID string, v bool) error {
	return l.db.SetLater(ctx, sessionID, v)
}

func (l *Local) SetGrid(ctx context.Context, sessionID string, v bool) error {
	return l.db.SetGrid(ctx, sessionID, v)
}

func (l *Local) SetFavorite(ctx context.Context, sessionID string, v bool) error {
	return l.db.SetFavorite(ctx, sessionID, v)
}

func (l *Local) UsageSummary(ctx context.Context, days int) (usage.Summary, error) {
	paths := map[string]string{}
	for _, archived := range []bool{false, true} {
		ss, err := l.db.ListSessions(ctx, archived)
		if err != nil {
			return usage.Summary{}, err
		}
		for _, x := range ss {
			if x.TranscriptPath != "" {
				paths[x.SessionID] = x.TranscriptPath
			}
		}
	}
	return usage.Default.Summarize(paths, days), nil
}

func (l *Local) MarkSeen(ctx context.Context, sessionID string) error {
	return l.db.MarkSeen(ctx, sessionID)
}

func (l *Local) SetCustomTitle(ctx context.Context, sessionID, title string) error {
	return l.db.SetCustomTitle(ctx, sessionID, title)
}

func (l *Local) SetUserGroup(ctx context.Context, sessionID, group string) error {
	return l.db.SetUserGroup(ctx, sessionID, group)
}

func (l *Local) SetProject(ctx context.Context, sessionID, project string) error {
	return l.db.SetProject(ctx, sessionID, project)
}

func (l *Local) ListProjects(ctx context.Context) ([]model.Project, error) {
	return l.db.ListProjects(ctx)
}

func (l *Local) RenameProject(ctx context.Context, from, to string) error {
	return l.db.RenameProject(ctx, from, to)
}

func (l *Local) Views(ctx context.Context) ([]views.View, error) { return l.db.Views(ctx) }

func (l *Local) PutView(ctx context.Context, v views.View) (views.View, error) {
	return l.db.PutView(ctx, v)
}

func (l *Local) MoveProject(ctx context.Context, project string, delta int) error {
	return l.db.MoveProject(ctx, project, delta)
}

func (l *Local) SetProjectOrder(ctx context.Context, names []string) error {
	return l.db.SetProjectOrder(ctx, names)
}

func (l *Local) SetProjectColor(ctx context.Context, project, color string) error {
	return l.db.SetProjectColor(ctx, project, color)
}

func (l *Local) GetSetting(ctx context.Context, key string) (string, error) {
	return l.db.GetSetting(ctx, key)
}

func (l *Local) SetSetting(ctx context.Context, key, value string) error {
	return l.db.SetSetting(ctx, key, value)
}

func (l *Local) AllSettings(ctx context.Context) (map[string]string, error) {
	return l.db.AllSettings(ctx)
}

// DecideApproval POSTs to the collector's own /approvals/{id}/decide route,
// exactly like the TUI did directly before Store existed. It cannot write
// approvals.status straight into SQLite because the thing actually blocked
// is a goroutine sitting on a channel in server.Server.pending; only the
// HTTP route can reach it.
func (l *Local) DecideApproval(ctx context.Context, id int64, behavior, reason string, keep bool) error {
	return l.postCollector(ctx, fmt.Sprintf("/approvals/%d/decide", id),
		map[string]any{"behavior": behavior, "reason": reason, "keep": keep}, nil)
}

// StartSession POSTs to the collector's own /pty/start, like the TUI's `n`.
func (l *Local) StartSession(ctx context.Context, req StartRequest) (Started, error) {
	var out Started
	timeout := collectorTimeout
	if req.Orchestrated {
		timeout = orchestratedTimeout
	}
	err := l.callCollectorIn(ctx, timeout, http.MethodPost, "/pty/start", req, &out)
	return out, err
}

func (l *Local) StartInfo(ctx context.Context, project string) (StartInfo, error) {
	var out StartInfo
	err := l.callCollector(ctx, http.MethodGet, "/api/start-info?"+url.Values{"project": {project}}.Encode(), nil, &out)
	return out, err
}

func (l *Local) BriefCommon(ctx context.Context) (string, error) { return l.db.BriefCommon(ctx) }

func (l *Local) SetBriefCommon(ctx context.Context, text string) error {
	return l.db.SetBriefCommon(ctx, text)
}

func (l *Local) SetProjectBrief(ctx context.Context, project, brief string) error {
	return l.db.SetProjectBrief(ctx, project, brief)
}

func (l *Local) SetProjectDir(ctx context.Context, project, dir string) (string, error) {
	return l.db.SetProjectDir(ctx, project, dir)
}

// SetRole writes the row; whether the session runs under the collector
// right now (so the role applies from its next restart) is asked of the
// collector, and left false when it isn't up.
func (l *Local) SetRole(ctx context.Context, sessionID, role, from string) (model.RoleChange, error) {
	ch, err := l.db.SetRole(ctx, sessionID, role, from)
	if err != nil {
		return ch, err
	}
	if hosted, err := l.HostedSessions(ctx); err == nil {
		for _, k := range hosted {
			ch.RestartNeeded = ch.RestartNeeded || k == sessionID
			ch.RestartFrom = ch.RestartFrom || from != "" && k == from
		}
	}
	return ch, nil
}

func (l *Local) SetProjectOrchestrator(ctx context.Context, project, modelName, effort string) error {
	if !settings.ValidModel(modelName) || !settings.ValidEffort(effort) {
		return fmt.Errorf("model must be an alias or a model id, effort one of %s", strings.Join(settings.Efforts, ", "))
	}
	return l.db.SetProjectOrchestratorModel(ctx, project, modelName, effort)
}

func (l *Local) SendInput(ctx context.Context, ptyKey string, in Input) error {
	return l.postCollector(ctx, "/pty/"+url.PathEscape(ptyKey)+"/input", in, nil)
}

// WaitingSpawns reads the collector's GET /pty.
func (l *Local) WaitingSpawns(ctx context.Context) ([]WaitingSpawn, error) {
	var rows []ptyRow
	if err := l.callCollector(ctx, http.MethodGet, "/pty/", nil, &rows); err != nil {
		return nil, err
	}
	return waitingOf(rows), nil
}

func (l *Local) PTYs(ctx context.Context) ([]PTY, error) {
	var rows []PTY
	err := l.callCollector(ctx, http.MethodGet, "/pty/", nil, &rows)
	return rows, err
}

func (l *Local) SetParent(ctx context.Context, sessionID, parent, parentHost string) error {
	return l.db.AdoptParent(ctx, sessionID, parent, parentHost)
}

func (l *Local) SetChildrenSeen(ctx context.Context, sessionID string, at time.Time) error {
	return l.db.SetChildrenSeen(ctx, sessionID, at)
}

func (l *Local) Senders(ctx context.Context) ([]model.Sender, error) {
	return l.db.ListSenders(ctx)
}

func (l *Local) ExtInputs(ctx context.Context, sessionID string) ([]model.ExtInput, error) {
	return l.db.SessionExtInputs(ctx, sessionID)
}

func (l *Local) Briefs(ctx context.Context, sessionID string) ([]model.Brief, error) {
	return l.db.SessionBriefs(ctx, sessionID)
}

func (l *Local) TellSession(ctx context.Context, sessionID string, t Tell) (Told, error) {
	var out Told
	err := l.callCollectorIn(ctx, tellTimeout, http.MethodPost, sessionPath(sessionID, "message"), t, &out)
	return out, err
}

func (l *Local) QueueOut(ctx context.Context, m Outgoing) error {
	return l.callCollector(ctx, http.MethodPost, "/api/outbox", m, nil)
}

func (l *Local) TakeMail(ctx context.Context, sessionID string) (Mail, error) {
	var out Mail
	err := l.callCollector(ctx, http.MethodPost, sessionPath(sessionID, "mail"), nil, &out)
	return out, err
}

// Peers reads the live ~/.claude/sessions files of this machine.
func (l *Local) Peers(ctx context.Context) (map[string]string, error) {
	return accounts.Peers(), nil
}

// HostedSessions reads the collector's GET /pty.
func (l *Local) HostedSessions(ctx context.Context) ([]string, error) {
	var rows []ptyRow
	if err := l.callCollector(ctx, http.MethodGet, "/pty/", nil, &rows); err != nil {
		return nil, err
	}
	return hostedOf(rows), nil
}

func (l *Local) StopSession(ctx context.Context, key string) error {
	return l.callCollector(ctx, http.MethodDelete, "/pty/"+url.PathEscape(key), nil, nil)
}

func (l *Local) RestartStatus(ctx context.Context) (model.RestartState, error) {
	var st model.RestartState
	err := l.callCollector(ctx, http.MethodGet, "/api/restart", nil, &st)
	return st, err
}

func (l *Local) LoginStatus(ctx context.Context) (model.LoginState, error) {
	var st model.LoginState
	err := l.callCollector(ctx, http.MethodGet, "/api/login", nil, &st)
	return st, err
}

func (l *Local) ScheduleRestart(ctx context.Context, by string, timeout time.Duration) (model.RestartState, error) {
	// An older collector ignores {"when":"idle"} and restarts at once; it
	// has no GET /api/restart, so ask that first.
	if _, err := l.RestartStatus(ctx); err != nil {
		return model.RestartState{}, errNoScheduledRestart(err)
	}
	var st model.RestartState
	err := l.callCollector(ctx, http.MethodPost, "/api/restart", restartBody(by, timeout), &st)
	return st, err
}

func (l *Local) UpdateStatus(ctx context.Context) (model.UpdateState, error) {
	var st model.UpdateState
	err := l.callCollector(ctx, http.MethodGet, "/api/update", nil, &st)
	return st, err
}

func (l *Local) StartUpdate(ctx context.Context, channel, by string) (model.UpdateState, error) {
	var st model.UpdateState
	err := l.callCollector(ctx, http.MethodPost, "/api/update", map[string]string{"channel": channel, "by": by}, &st)
	return st, err
}

func (l *Local) RestartNow(ctx context.Context) error {
	return l.callCollector(ctx, http.MethodPost, "/api/restart", map[string]string{"when": model.RestartNow}, nil)
}

func (l *Local) CancelRestart(ctx context.Context) (model.RestartState, error) {
	var st model.RestartState
	err := l.callCollector(ctx, http.MethodDelete, "/api/restart", nil, &st)
	return st, err
}

// postCollector POSTs body as JSON to the loopback collector and decodes a
// 2xx reply into out when out is non-nil.
func (l *Local) postCollector(ctx context.Context, path string, body, out any) error {
	return l.callCollector(ctx, http.MethodPost, path, body, out)
}

// callCollector sends method to the loopback collector, body as JSON when
// non-nil, and decodes a 2xx reply into out when out is non-nil.
func (l *Local) callCollector(ctx context.Context, method, path string, body, out any) error {
	return l.callCollectorIn(ctx, collectorTimeout, method, path, body, out)
}

// collectorTimeout bounds an ordinary call to the loopback collector.
const collectorTimeout = 5 * time.Second

func (l *Local) callCollectorIn(ctx context.Context, timeout time.Duration, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	u := fmt.Sprintf("http://%s:%d%s", paths.DefaultHost, paths.DefaultPort, path)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if tok, err := auth.Load(); err == nil {
		req.Header.Set(auth.HeaderName, tok)
	}
	resp, err := clientFor(l.client, timeout).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// GenerateTitles delegates to summarize.KickoffTitles, shared with the
// server's POST /api/titles handler.
func (l *Local) GenerateTitles(ctx context.Context, sessionIDs []string) error {
	return summarize.KickoffTitles(ctx, l.db, sessionIDs)
}

func (l *Local) TranscriptStat(ctx context.Context, s model.Session) (time.Time, int64, error) {
	if s.TranscriptPath == "" {
		return time.Time{}, 0, fmt.Errorf("no transcript path recorded for this session")
	}
	fi, err := os.Stat(s.TranscriptPath)
	if err != nil {
		return time.Time{}, 0, err
	}
	return fi.ModTime(), fi.Size(), nil
}

func (l *Local) TranscriptTail(ctx context.Context, s model.Session, budgetBytes int) (TailResult, error) {
	if s.TranscriptPath == "" {
		return TailResult{}, fmt.Errorf("no transcript path recorded for this session")
	}
	data, mtime, size, err := transcript.TailBytes(s.TranscriptPath, int64(budgetBytes))
	if err != nil {
		return TailResult{}, err
	}
	return TailResult{Messages: transcript.ParseBytes(data), Mtime: mtime, Size: size}, nil
}

func (l *Local) TranscriptFull(ctx context.Context, s model.Session) ([]transcript.Message, error) {
	if s.TranscriptPath == "" {
		return nil, fmt.Errorf("no transcript path recorded for this session")
	}
	return transcript.Load(s.TranscriptPath)
}

func (l *Local) ListTasks(ctx context.Context, includeArchived bool) (model.TaskList, error) {
	return l.db.TaskList(ctx, includeArchived)
}

func (l *Local) GetTask(ctx context.Context, ident string) (model.Task, error) {
	t, err := l.db.GetTask(ctx, ident)
	if err == nil {
		t.Bucket = tasks.BucketOf(t, time.Now())
	}
	return t, err
}

func (l *Local) AddTask(ctx context.Context, in tasks.Input) (model.Task, error) {
	return l.db.AddTask(ctx, in)
}

func (l *Local) UpdateTask(ctx context.Context, ident string, p tasks.Patch) (model.Task, error) {
	return l.db.UpdateTask(ctx, ident, p)
}

func (l *Local) AddTaskNote(ctx context.Context, ident string, n model.TaskNote) (model.Task, error) {
	return l.db.AddTaskNote(ctx, ident, n)
}

func (l *Local) OrderTasks(ctx context.Context, ids []int64) error {
	return l.db.OrderTasks(ctx, ids)
}

func (l *Local) SyncTasks(ctx context.Context, p tasks.Proposal) (tasks.SyncResult, error) {
	return l.db.SyncTasks(ctx, p)
}

func (l *Local) TaskContext(ctx context.Context) (tasks.Context, error) {
	return l.db.TaskContext(ctx)
}

func (l *Local) ImportTasks(ctx context.Context, f tasks.LegacyFile, opt tasks.ImportOptions, dryRun bool) (tasks.ImportPlan, error) {
	return l.db.ImportTasks(ctx, f, opt, dryRun)
}
