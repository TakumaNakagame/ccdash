package store

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/TakumaNakagame/ccdash/internal/usage"
	"github.com/TakumaNakagame/ccdash/internal/views"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/auth"
	"github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/sessfiles"
	"github.com/TakumaNakagame/ccdash/internal/tasks"
	"github.com/TakumaNakagame/ccdash/internal/transcript"
)

// Remote implements Store against a ccdash collector's HTTP API
// (internal/server's /api/... routes), for `ccdash --remote http://host:port`.
// Every request carries the shared token via X-Ccdash-Token, the same
// header the hook + approval-decide requests already use.
type Remote struct {
	baseURL string
	token   string
	bearer  bool   // send the token as Authorization: Bearer (a hub peer) instead of X-Ccdash-Token
	ptyList string // the PTY list's path: "" = /pty/ (a Sender reads /ext/pty)
	client  *http.Client
}

// NewRemote builds a Remote store. baseURL is the collector's origin, e.g.
// "http://192.168.1.50:9123" (no trailing slash required).
func NewRemote(baseURL, token string) *Remote {
	return &Remote{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		// Belt-and-suspenders cap on top of the per-call context timeouts
		// below, in case a caller passes a context with no deadline at all.
		client: &http.Client{Timeout: 30 * time.Second},
	}
}

// NewHubPeer builds a Remote that reaches one hub device through the hub's
// device proxy (baseURL = <hub>/api/d/<device id>) with this machine's own
// device token — the multi-host access `ccdash mcp` uses. The hub lets it
// through only while the operator has turned on peer access for this
// device, and only for its peer routes (internal/hub/peer.go).
func NewHubPeer(baseURL, deviceToken string) *Remote {
	r := NewRemote(baseURL, deviceToken)
	r.bearer = true
	return r
}

func (r *Remote) ptyPath() string {
	if r.ptyList != "" {
		return r.ptyList
	}
	return "/pty/"
}

// mutationTimeout caps small write requests (archive/favorite/title/group/project/
// settings). Some of these run synchronously inside Bubble Tea's Update
// (the settings page mutates via settings.Set inline), so a dead collector
// must not freeze the UI longer than this. Reads and the summarize kick
// keep their own longer budgets.
const mutationTimeout = 3 * time.Second

// transcriptEnvelope is the wire shape for GET
// /api/sessions/{id}/transcript — see internal/server's handler for the
// producing side.
type transcriptEnvelope struct {
	Mtime string `json:"mtime"`
	Size  int64  `json:"size"`
	Data  string `json:"data,omitempty"` // base64-encoded raw JSONL bytes
}

// doJSON issues a request, enforces timeout via ctx, and (for 2xx responses)
// decodes the body into out when out is non-nil. Non-2xx responses become an
// error carrying the response body (truncated) so callers get an actionable
// message instead of a bare status code.
func (r *Remote) doJSON(ctx context.Context, timeout time.Duration, method, path string, query url.Values, body any, out any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	u := r.baseURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if r.bearer {
		req.Header.Set("Authorization", "Bearer "+r.token)
	} else {
		req.Header.Set(auth.HeaderName, r.token)
	}

	resp, err := clientFor(r.client, timeout).Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return &StatusError{resp.StatusCode, fmt.Sprintf("%s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(b)))}
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("%s %s: decode response: %w", method, path, err)
	}
	return nil
}

func (r *Remote) ListSessions(ctx context.Context, archived bool) ([]model.Session, error) {
	q := url.Values{"archived": {"0"}}
	if archived {
		q.Set("archived", "1")
	}
	var out []model.Session
	if err := r.doJSON(ctx, 5*time.Second, http.MethodGet, "/api/sessions", q, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *Remote) ListPendingApprovals(ctx context.Context) ([]model.Approval, error) {
	var out []model.Approval
	if err := r.doJSON(ctx, 5*time.Second, http.MethodGet, "/api/approvals", nil, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *Remote) SetArchived(ctx context.Context, sessionID string, v bool) error {
	return r.doJSON(ctx, mutationTimeout, http.MethodPost, sessionPath(sessionID, "archive"), nil,
		map[string]any{"archived": v}, nil)
}

func (r *Remote) SetColor(ctx context.Context, sessionID, color string) error {
	return r.doJSON(ctx, mutationTimeout, http.MethodPost, sessionPath(sessionID, "color"), nil,
		map[string]any{"color": color}, nil)
}

func (r *Remote) SetGrid(ctx context.Context, sessionID string, v bool) error {
	return r.doJSON(ctx, mutationTimeout, http.MethodPost, sessionPath(sessionID, "grid"), nil,
		map[string]any{"grid": v}, nil)
}

func (r *Remote) SetWait(ctx context.Context, sessionID, kind, note string) error {
	return r.doJSON(ctx, mutationTimeout, http.MethodPost, sessionPath(sessionID, "wait"), nil,
		map[string]any{"wait": kind, "note": note}, nil)
}

func (r *Remote) OpenFile(ctx context.Context, sessionID string, req FileViewRequest) (FileViewResult, error) {
	var out FileViewResult
	err := r.doJSON(ctx, mutationTimeout, http.MethodPost, sessionPath(sessionID, "view"), nil, req, &out)
	return out, err
}

func (r *Remote) SessionFiles(ctx context.Context, sessionID string) ([]sessfiles.File, error) {
	var out struct {
		Files []sessfiles.File `json:"files"`
	}
	err := r.doJSON(ctx, 15*time.Second, http.MethodGet, sessionPath(sessionID, "files"), nil, nil, &out)
	return out.Files, err
}

func (r *Remote) SessionFile(ctx context.Context, sessionID, path string) (string, error) {
	var out struct {
		Text string `json:"text"`
	}
	err := r.doJSON(ctx, 15*time.Second, http.MethodGet, sessionPath(sessionID, "files"), url.Values{"path": {path}}, nil, &out)
	return out.Text, err
}

func (r *Remote) SetLater(ctx context.Context, sessionID string, v bool) error {
	return r.doJSON(ctx, mutationTimeout, http.MethodPost, sessionPath(sessionID, "later"), nil,
		map[string]any{"later": v}, nil)
}

func (r *Remote) SetFavorite(ctx context.Context, sessionID string, v bool) error {
	return r.doJSON(ctx, mutationTimeout, http.MethodPost, sessionPath(sessionID, "favorite"), nil,
		map[string]any{"favorite": v}, nil)
}

func (r *Remote) UsageSummary(ctx context.Context, days int) (usage.Summary, error) {
	var out usage.Summary
	q := url.Values{}
	q.Set("days", strconv.Itoa(days))
	err := r.doJSON(ctx, 30*time.Second, http.MethodGet, "/api/usage", q, nil, &out) // first scan of a week of transcripts can take a while
	return out, err
}

func (r *Remote) MarkSeen(ctx context.Context, sessionID string) error {
	return r.doJSON(ctx, mutationTimeout, http.MethodPost, sessionPath(sessionID, "seen"), nil, map[string]any{}, nil)
}

func (r *Remote) SetCustomTitle(ctx context.Context, sessionID, title string) error {
	return r.doJSON(ctx, mutationTimeout, http.MethodPost, sessionPath(sessionID, "title"), nil,
		map[string]any{"title": title}, nil)
}

func (r *Remote) SetUserGroup(ctx context.Context, sessionID, group string) error {
	return r.doJSON(ctx, mutationTimeout, http.MethodPost, sessionPath(sessionID, "group"), nil,
		map[string]any{"group": group}, nil)
}

func (r *Remote) SetProject(ctx context.Context, sessionID, project string) error {
	return r.doJSON(ctx, mutationTimeout, http.MethodPost, sessionPath(sessionID, "project"), nil,
		map[string]any{"project": project}, nil)
}

func (r *Remote) ListProjects(ctx context.Context) ([]model.Project, error) {
	var out []model.Project
	if err := r.doJSON(ctx, 5*time.Second, http.MethodGet, "/api/projects", nil, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *Remote) RenameProject(ctx context.Context, from, to string) error {
	return r.doJSON(ctx, mutationTimeout, http.MethodPost, "/api/projects/rename", nil,
		map[string]any{"from": from, "to": to}, nil)
}

func (r *Remote) Views(ctx context.Context) ([]views.View, error) {
	var out struct {
		Views []views.View `json:"views"`
	}
	err := r.doJSON(ctx, 5*time.Second, http.MethodGet, "/api/views", nil, nil, &out)
	return out.Views, err
}

func (r *Remote) PutView(ctx context.Context, v views.View) (views.View, error) {
	var out views.View
	err := r.doJSON(ctx, mutationTimeout, http.MethodPost, "/api/views", nil, v, &out)
	return out, err
}

func (r *Remote) MoveProject(ctx context.Context, project string, delta int) error {
	return r.doJSON(ctx, mutationTimeout, http.MethodPost, "/api/projects/order", nil,
		map[string]any{"project": project, "delta": delta}, nil)
}

func (r *Remote) SetProjectOrder(ctx context.Context, names []string) error {
	return r.doJSON(ctx, mutationTimeout, http.MethodPost, "/api/projects/order", nil,
		map[string]any{"order": names}, nil)
}

func (r *Remote) SetProjectColor(ctx context.Context, project, color string) error {
	return r.doJSON(ctx, mutationTimeout, http.MethodPost, "/api/projects/color", nil,
		map[string]any{"project": project, "color": color}, nil)
}

// DecideApproval hits the same /approvals/{id}/decide route the embedded
// collector has always exposed — it isn't under /api because it predates
// remote mode and Local uses the identical route against its own loopback
// collector (see store.Local.DecideApproval).
func (r *Remote) DecideApproval(ctx context.Context, id int64, behavior, reason string, keep bool) error {
	path := fmt.Sprintf("/approvals/%d/decide", id)
	return r.doJSON(ctx, 5*time.Second, http.MethodPost, path, nil,
		map[string]any{"behavior": behavior, "reason": reason, "keep": keep}, nil)
}

func (r *Remote) StartSession(ctx context.Context, req StartRequest) (Started, error) {
	var out Started
	timeout := 10 * time.Second
	if req.Orchestrated {
		timeout = orchestratedTimeout
	}
	err := r.doJSON(ctx, timeout, http.MethodPost, "/pty/start", nil, req, &out)
	return out, err
}

func (r *Remote) StartInfo(ctx context.Context, project string) (StartInfo, error) {
	var out StartInfo
	err := r.doJSON(ctx, 5*time.Second, http.MethodGet, "/api/start-info", url.Values{"project": {project}}, nil, &out)
	return out, err
}

func (r *Remote) BriefCommon(ctx context.Context) (string, error) {
	var out struct {
		Brief string `json:"brief"`
	}
	err := r.doJSON(ctx, 5*time.Second, http.MethodGet, "/api/brief-common", nil, nil, &out)
	return out.Brief, err
}

func (r *Remote) SetBriefCommon(ctx context.Context, text string) error {
	return r.doJSON(ctx, mutationTimeout, http.MethodPut, "/api/brief-common", nil, map[string]any{"brief": text}, nil)
}

func (r *Remote) SetProjectBrief(ctx context.Context, project, brief string) error {
	return r.doJSON(ctx, mutationTimeout, http.MethodPost, "/api/projects/brief", nil,
		map[string]any{"project": project, "brief": brief}, nil)
}

func (r *Remote) SetProjectDir(ctx context.Context, project, dir string) (string, error) {
	var out struct {
		Dir string `json:"dir"`
	}
	err := r.doJSON(ctx, mutationTimeout, http.MethodPost, "/api/projects/dir", nil,
		map[string]any{"project": project, "dir": dir}, &out)
	return out.Dir, err
}

func (r *Remote) SendInput(ctx context.Context, ptyKey string, in Input) error {
	return r.doJSON(ctx, 10*time.Second, http.MethodPost, "/pty/"+url.PathEscape(ptyKey)+"/input", nil, in, nil)
}

// WaitingSpawns reads the collector's GET /pty.
func (r *Remote) WaitingSpawns(ctx context.Context) ([]WaitingSpawn, error) {
	var rows []ptyRow
	if err := r.doJSON(ctx, 10*time.Second, http.MethodGet, r.ptyPath(), nil, nil, &rows); err != nil {
		return nil, err
	}
	return waitingOf(rows), nil
}

func (r *Remote) PTYs(ctx context.Context) ([]PTY, error) {
	var rows []PTY
	err := r.doJSON(ctx, 10*time.Second, http.MethodGet, r.ptyPath(), nil, nil, &rows)
	return rows, err
}

func (r *Remote) SetRole(ctx context.Context, sessionID, role, from string) (model.RoleChange, error) {
	var out model.RoleChange
	err := r.doJSON(ctx, mutationTimeout, http.MethodPost, sessionPath(sessionID, "role"), nil,
		map[string]string{"role": role, "from": from}, &out)
	return out, err
}

func (r *Remote) SetProjectOrchestrator(ctx context.Context, project, modelName, effort string) error {
	return r.doJSON(ctx, mutationTimeout, http.MethodPost, "/api/projects/orchestrator", nil,
		map[string]string{"project": project, "model": modelName, "effort": effort}, nil)
}

func (r *Remote) SetParent(ctx context.Context, sessionID, parent, parentHost string) error {
	return r.doJSON(ctx, mutationTimeout, http.MethodPost, sessionPath(sessionID, "parent"), nil,
		map[string]string{"parent": parent, "parentHost": parentHost}, nil)
}

func (r *Remote) SetChildrenSeen(ctx context.Context, sessionID string, at time.Time) error {
	return r.doJSON(ctx, mutationTimeout, http.MethodPost, sessionPath(sessionID, "children-seen"), nil,
		map[string]int64{"at": at.UnixMilli()}, nil)
}

// Senders: an older collector has no route (404) — no senders.
func (r *Remote) Senders(ctx context.Context) ([]model.Sender, error) {
	var out []model.Sender
	err := r.doJSON(ctx, 5*time.Second, http.MethodGet, "/api/senders", nil, nil, &out)
	if err != nil && strings.Contains(err.Error(), ": 404 Not Found") {
		return nil, nil
	}
	return out, err
}

// ExtInputs: an older collector has no route (404) — nothing to mark.
func (r *Remote) ExtInputs(ctx context.Context, sessionID string) ([]model.ExtInput, error) {
	var out []model.ExtInput
	err := r.doJSON(ctx, 5*time.Second, http.MethodGet, sessionPath(sessionID, "inputs"), nil, nil, &out)
	if err != nil && strings.Contains(err.Error(), ": 404 Not Found") {
		return nil, nil
	}
	return out, err
}

func (r *Remote) Briefs(ctx context.Context, sessionID string) ([]model.Brief, error) {
	var out []model.Brief
	err := r.doJSON(ctx, 5*time.Second, http.MethodGet, sessionPath(sessionID, "brief"), nil, nil, &out)
	return out, err
}

// TellSession: through a hub peer this is the one route that says
// something to a session on another machine; the hub adds which device
// asks, and the collector there takes the sender's machine from that.
func (r *Remote) TellSession(ctx context.Context, sessionID string, t Tell) (Told, error) {
	var out Told
	err := r.doJSON(ctx, tellTimeout, http.MethodPost, sessionPath(sessionID, "message"), nil, t, &out)
	return out, err
}

// QueueOut and TakeMail talk to this machine's own collector; through a hub
// neither is offered.
func (r *Remote) QueueOut(ctx context.Context, m Outgoing) error {
	return r.doJSON(ctx, mutationTimeout, http.MethodPost, "/api/outbox", nil, m, nil)
}

func (r *Remote) TakeMail(ctx context.Context, sessionID string) (Mail, error) {
	var out Mail
	err := r.doJSON(ctx, mutationTimeout, http.MethodPost, sessionPath(sessionID, "mail"), nil, nil, &out)
	return out, err
}

// HubDevice is one row of the hub's device list, as a peer reads it.
type HubDevice struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Letter string `json:"letter,omitempty"`
	Online bool   `json:"online"`
}

// HubDevices lists the hub's devices; r is a NewHubPeer on the hub's own
// origin, not on one device.
func (r *Remote) HubDevices(ctx context.Context) ([]HubDevice, error) {
	var out []HubDevice
	err := r.doJSON(ctx, 10*time.Second, http.MethodGet, "/api/devices", nil, nil, &out)
	return out, err
}

func (r *Remote) Peers(ctx context.Context) (map[string]string, error) {
	out := map[string]string{}
	err := r.doJSON(ctx, 5*time.Second, http.MethodGet, "/api/peers", nil, nil, &out)
	return out, err
}

// HostedSessions reads the collector's GET /pty.
func (r *Remote) HostedSessions(ctx context.Context) ([]string, error) {
	var rows []ptyRow
	if err := r.doJSON(ctx, 10*time.Second, http.MethodGet, r.ptyPath(), nil, nil, &rows); err != nil {
		return nil, err
	}
	return hostedOf(rows), nil
}

func (r *Remote) StopSession(ctx context.Context, key string) error {
	return r.doJSON(ctx, 15*time.Second, http.MethodDelete, "/pty/"+url.PathEscape(key), nil, nil, nil)
}

func (r *Remote) RestartStatus(ctx context.Context) (model.RestartState, error) {
	var st model.RestartState
	err := r.doJSON(ctx, 10*time.Second, http.MethodGet, "/api/restart", nil, nil, &st)
	return st, err
}

func (r *Remote) LoginStatus(ctx context.Context) (model.LoginState, error) {
	var st model.LoginState
	err := r.doJSON(ctx, 10*time.Second, http.MethodGet, "/api/login", nil, nil, &st)
	return st, err
}

func (r *Remote) ScheduleRestart(ctx context.Context, by string, timeout time.Duration) (model.RestartState, error) {
	if _, err := r.RestartStatus(ctx); err != nil { // see Local.ScheduleRestart
		return model.RestartState{}, errNoScheduledRestart(err)
	}
	var st model.RestartState
	err := r.doJSON(ctx, 10*time.Second, http.MethodPost, "/api/restart", nil, restartBody(by, timeout), &st)
	return st, err
}

func (r *Remote) UpdateStatus(ctx context.Context) (model.UpdateState, error) {
	var st model.UpdateState
	err := r.doJSON(ctx, 10*time.Second, http.MethodGet, "/api/update", nil, nil, &st)
	return st, err
}

func (r *Remote) StartUpdate(ctx context.Context, channel, by string) (model.UpdateState, error) {
	var st model.UpdateState
	err := r.doJSON(ctx, 15*time.Second, http.MethodPost, "/api/update", nil, map[string]string{"channel": channel, "by": by}, &st)
	return st, err
}

func (r *Remote) RestartNow(ctx context.Context) error {
	return r.doJSON(ctx, 10*time.Second, http.MethodPost, "/api/restart", nil, map[string]string{"when": model.RestartNow}, nil)
}

func (r *Remote) CancelRestart(ctx context.Context) (model.RestartState, error) {
	var st model.RestartState
	err := r.doJSON(ctx, 10*time.Second, http.MethodDelete, "/api/restart", nil, nil, &st)
	return st, err
}

func (r *Remote) GetSetting(ctx context.Context, key string) (string, error) {
	all, err := r.AllSettings(ctx)
	if err != nil {
		return "", err
	}
	return all[key], nil
}

// SetSetting runs synchronously inside Bubble Tea's Update on the settings
// page, so it uses the shorter mutation timeout — see mutationTimeout.
func (r *Remote) SetSetting(ctx context.Context, key, value string) error {
	path := "/api/settings/" + url.PathEscape(key)
	return r.doJSON(ctx, mutationTimeout, http.MethodPut, path, nil, map[string]string{"value": value}, nil)
}

// AllSettings fetches the collector's whole settings map in one GET —
// settings.Load calls this once at startup instead of one GetSetting round
// trip per key.
func (r *Remote) AllSettings(ctx context.Context) (map[string]string, error) {
	var all map[string]string
	if err := r.doJSON(ctx, 5*time.Second, http.MethodGet, "/api/settings", nil, nil, &all); err != nil {
		return nil, err
	}
	return all, nil
}

// GenerateTitles starts title generation on the collector host, which has
// the claude binary and the transcripts; it only waits for the kickoff.
func (r *Remote) GenerateTitles(ctx context.Context, sessionIDs []string) error {
	return r.doJSON(ctx, 10*time.Second, http.MethodPost, "/api/titles", nil,
		map[string]any{"sessionIds": sessionIDs}, nil)
}

func (r *Remote) TranscriptStat(ctx context.Context, s model.Session) (time.Time, int64, error) {
	q := url.Values{"mode": {"stat"}}
	var env transcriptEnvelope
	if err := r.doJSON(ctx, 5*time.Second, http.MethodGet, sessionPath(s.SessionID, "transcript"), q, nil, &env); err != nil {
		return time.Time{}, 0, err
	}
	mtime, _ := time.Parse(time.RFC3339Nano, env.Mtime)
	return mtime, env.Size, nil
}

func (r *Remote) TranscriptTail(ctx context.Context, s model.Session, budgetBytes int) (TailResult, error) {
	q := url.Values{"mode": {"tail"}, "bytes": {strconv.Itoa(budgetBytes)}}
	var env transcriptEnvelope
	if err := r.doJSON(ctx, 10*time.Second, http.MethodGet, sessionPath(s.SessionID, "transcript"), q, nil, &env); err != nil {
		return TailResult{}, err
	}
	data, err := base64.StdEncoding.DecodeString(env.Data)
	if err != nil {
		return TailResult{}, fmt.Errorf("decode transcript data: %w", err)
	}
	mtime, _ := time.Parse(time.RFC3339Nano, env.Mtime)
	// The server already dropped the boundary-fragment line (it did the
	// seeking), so this is a plain parse — no re-trimming needed.
	return TailResult{Messages: transcript.ParseBytes(data), Mtime: mtime, Size: env.Size}, nil
}

func (r *Remote) TranscriptFull(ctx context.Context, s model.Session) ([]transcript.Message, error) {
	q := url.Values{"mode": {"full"}}
	var env transcriptEnvelope
	if err := r.doJSON(ctx, 20*time.Second, http.MethodGet, sessionPath(s.SessionID, "transcript"), q, nil, &env); err != nil {
		return nil, err
	}
	data, err := base64.StdEncoding.DecodeString(env.Data)
	if err != nil {
		return nil, fmt.Errorf("decode transcript data: %w", err)
	}
	return transcript.ParseBytes(data), nil
}

func sessionPath(sessionID, suffix string) string {
	return "/api/sessions/" + url.PathEscape(sessionID) + "/" + suffix
}

func taskPath(ident string) string {
	return "/api/tasks/" + url.PathEscape(strings.TrimPrefix(strings.TrimSpace(ident), "#"))
}

func (r *Remote) ListTasks(ctx context.Context, includeArchived bool) (model.TaskList, error) {
	var q url.Values
	if includeArchived {
		q = url.Values{"archived": {"1"}}
	}
	var out model.TaskList
	err := r.doJSON(ctx, 5*time.Second, http.MethodGet, "/api/tasks", q, nil, &out)
	return out, err
}

func (r *Remote) GetTask(ctx context.Context, ident string) (model.Task, error) {
	var out model.Task
	err := r.doJSON(ctx, 5*time.Second, http.MethodGet, taskPath(ident), nil, nil, &out)
	return out, err
}

func (r *Remote) AddTask(ctx context.Context, in tasks.Input) (model.Task, error) {
	var out model.Task
	err := r.doJSON(ctx, mutationTimeout, http.MethodPost, "/api/tasks", nil, in, &out)
	return out, err
}

func (r *Remote) UpdateTask(ctx context.Context, ident string, p tasks.Patch) (model.Task, error) {
	var out model.Task
	err := r.doJSON(ctx, mutationTimeout, http.MethodPost, taskPath(ident), nil, p, &out)
	return out, err
}

func (r *Remote) AddTaskNote(ctx context.Context, ident string, n model.TaskNote) (model.Task, error) {
	var out model.Task
	err := r.doJSON(ctx, mutationTimeout, http.MethodPost, taskPath(ident)+"/notes", nil, n, &out)
	return out, err
}

func (r *Remote) OrderTasks(ctx context.Context, ids []int64) error {
	return r.doJSON(ctx, mutationTimeout, http.MethodPost, "/api/tasks/order", nil, map[string]any{"ids": ids}, nil)
}

func (r *Remote) SyncTasks(ctx context.Context, p tasks.Proposal) (tasks.SyncResult, error) {
	var out tasks.SyncResult
	err := r.doJSON(ctx, 30*time.Second, http.MethodPost, "/api/tasks/sync", nil, p, &out)
	return out, err
}

func (r *Remote) TaskContext(ctx context.Context) (tasks.Context, error) {
	var out tasks.Context
	err := r.doJSON(ctx, 5*time.Second, http.MethodGet, "/api/tasks/context", nil, nil, &out)
	return out, err
}

func (r *Remote) ImportTasks(ctx context.Context, f tasks.LegacyFile, opt tasks.ImportOptions, dryRun bool) (tasks.ImportPlan, error) {
	var out tasks.ImportPlan
	err := r.doJSON(ctx, 30*time.Second, http.MethodPost, "/api/tasks/import", nil,
		map[string]any{"file": f, "map": opt.Map, "unmapped": opt.Unmapped, "dry_run": dryRun}, &out)
	return out, err
}

// clientFor returns c, or a copy with a longer overall timeout when this
// call's own budget (an orchestrated start waiting on a setup command)
// exceeds the client's.
func clientFor(c *http.Client, timeout time.Duration) *http.Client {
	if c.Timeout == 0 || timeout <= c.Timeout {
		return c
	}
	cc := *c
	cc.Timeout = timeout
	return &cc
}
