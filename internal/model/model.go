package model

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

type SessionStatus string

const (
	StatusActive  SessionStatus = "active"  // Claude is currently processing
	StatusIdle    SessionStatus = "idle"    // Claude is alive, awaiting input
	StatusRecent  SessionStatus = "recent"  // Claude exited within ~6h — easy to resume
	StatusStopped SessionStatus = "stopped" // Claude exited long ago
)

// AgentCodex is Session.Agent for a Codex CLI session.
const AgentCodex = "codex"

type Session struct {
	SessionID string `json:"session_id"`
	// HostLetter is the hub's letter for the machine this session runs on
	// ("A", "B" …; hubcfg.Letter), filled in when the rows are read — not
	// stored. It makes Ref unique across machines.
	HostLetter     string `json:"host_letter,omitempty"`
	Cwd            string `json:"cwd"`
	Repo           string `json:"repo,omitempty"`
	Branch         string `json:"branch,omitempty"`
	Commit         string `json:"commit,omitempty"`
	WrapperPID     int    `json:"wrapper_pid,omitempty"`
	ProcPID        int    `json:"proc_pid,omitempty"`
	Pane           string `json:"pane,omitempty"`
	TmuxPane       string `json:"tmux_pane,omitempty"`
	TmuxSession    string `json:"tmux_session,omitempty"`
	TranscriptPath string `json:"transcript_path,omitempty"`
	Model          string `json:"model,omitempty"`
	// Agent is which coding agent runs the session: "" = Claude Code,
	// AgentCodex = OpenAI's Codex CLI (docs/decisions/0016-codex-agent.md).
	// Set when the row is made and never changed: a resume follows it.
	Agent string `json:"agent,omitempty"`
	// Entrypoint is how claude was last started: "cli" for an interactive
	// session, "sdk-cli" etc. for `claude -p` (see Headless).
	Entrypoint string `json:"entrypoint,omitempty"`
	// HideHeadless is an upsert input, not a column: file the row as
	// auto-archived when it is first seen to be headless.
	HideHeadless bool      `json:"-"`
	Num          int64     `json:"num,omitempty"`       // short sequential ID shown as "#N"; unique, assigned on insert
	Title        string    `json:"title,omitempty"`     // auto-derived from transcript (first prompt)
	GenTitle     string    `json:"gen_title,omitempty"` // claude -p generated title (ctrl+t); beats Title
	GenTitleAt   time.Time `json:"gen_title_at,omitempty"`
	TitleStatus  string    `json:"title_status,omitempty"` // "", "running", "done", "error" for title generation
	CustomTitle  string    `json:"custom_title,omitempty"` // operator override; takes precedence
	UserGroup    string    `json:"user_group,omitempty"`   // operator-named group; overrides repo-based grouping. Rendered as a tab in the strip.
	Account      string    `json:"account,omitempty"`      // account name from accounts.json (e.g. "personal", "enterprise")
	Archived     bool      `json:"archived,omitempty"`
	Favorite     bool      `json:"favorite,omitempty"` // shown as "pinned" in the UIs
	// PinnedAt is when the session was pinned; pins sort most recent first.
	PinnedAt      time.Time `json:"pinned_at,omitzero"`
	ColorOverride string    `json:"color,omitempty"`         // operator-picked "#rrggbb"; see Color
	Project       string    `json:"project,omitempty"`       // operator-named project; groups sessions at the top of the list
	ProjectColor  string    `json:"project_color,omitempty"` // the project's "#rrggbb" (projects table)
	// ProjectOrder is the project's place in the list (lower = nearer the
	// newest end). Set by the operator, never by activity.
	ProjectOrder int           `json:"project_order,omitempty"`
	FirstSeen    time.Time     `json:"first_seen"`
	LastSeen     time.Time     `json:"last_seen"`
	Status       SessionStatus `json:"status"`
	PendingCount int           `json:"pending_count,omitempty"`
	// Attention is what the session wants from the operator: "needs_you"
	// (an approval, a question, a menu on screen) or "done" (finished a turn
	// the operator hasn't looked at yet); "" otherwise. See internal/server
	// attention.go for who sets and clears it.
	Attention       string    `json:"attention,omitempty"`
	AttentionReason string    `json:"attention_reason,omitempty"`
	AttentionAt     time.Time `json:"attention_at,omitzero"`
	// Wait is what the session itself declared at the end of its turn
	// (ccdash mcp set_status): "answer" (waits for the operator's answer),
	// "action" (waits for the operator to do something), "report" (done,
	// just reporting) or "background" (carries on by itself); "" when it
	// declared nothing. Cleared by the next prompt. See WaitLabel.
	Wait     string    `json:"wait,omitempty"`
	WaitNote string    `json:"wait_note,omitempty"`
	WaitAt   time.Time `json:"wait_at,omitzero"`
	// Origin is who started the session through ccdash for someone else:
	// the --origin of a `ccdash handoff-mcp` ("grok" for Grok, "handoff" by
	// default), which may read and drive only the sessions carrying its own
	// origin. "" for everything else. Set once.
	Origin string `json:"origin,omitempty"`
	// LastActivity is when the session last did anything (newest
	// transcript entry, or a hook); SeenAt when the operator last looked
	// (MarkSeen). Unseen = progress since then: the NEW mark.
	LastActivity time.Time `json:"last_activity,omitzero"`
	SeenAt       time.Time `json:"seen_at,omitzero"`
	Unseen       bool      `json:"unseen,omitempty"`
	// Later marks "watch later" (LaterAt = when, most recent first).
	Later   bool      `json:"later,omitempty"`
	LaterAt time.Time `json:"later_at,omitzero"`
	// Grid puts the session on the grid shared by the TUI (V) and the
	// portal; tiles go in GridAt order (when it was put there).
	Grid   bool      `json:"grid,omitempty"`
	GridAt time.Time `json:"grid_at,omitzero"`
	// What an active session is doing, from its hook events (read time,
	// db.fillWork): when the current turn started, and the tool in flight
	// (empty between tools — Claude is thinking or writing).
	TurnStartedAt time.Time `json:"turn_started_at,omitzero"`
	Tool          string    `json:"tool,omitempty"`
	ToolSummary   string    `json:"tool_summary,omitempty"`
	ToolAt        time.Time `json:"tool_at,omitzero"`
	// Parent is the session that started this one through ccdash mcp's
	// start_session (or adopted it): the orchestrator it reports to. ""
	// for a session nobody started that way. ParentHost says where the
	// parent lives when that is another machine (its hub device id, else
	// its letter); "" = this machine. Session ids are unique across
	// machines, so Parent alone identifies the parent — ParentHost only
	// tells a reader not to look for it among this machine's rows.
	Parent     string `json:"parent,omitempty"`
	ParentHost string `json:"parent_host,omitempty"`
	// BaseDir is the directory the session's work folder was made for
	// (docs/decisions/0020-work-folders.md); "" for a session that runs
	// where it was started. HomeDir is what "where this work belongs"
	// questions ask for.
	BaseDir string `json:"base_dir,omitempty"`
	// ChildrenSeenAt is when this session last listed its children with
	// ccdash mcp's my_sessions (what since_last compares against).
	ChildrenSeenAt time.Time `json:"children_seen_at,omitzero"`
	// Undelivered counts the messages still on their way to this session
	// or from it (inbox + outbox); filled by ListSessions.
	Undelivered int `json:"undelivered,omitempty"`
	// Role marks an orchestrator (docs/decisions/0009-orchestrator.md §7,
	// §10): RoleOrchestrator (the global one) or RoleProjectOrchestrator
	// (it watches its own Project; projects.orchestrator points back at
	// it). "" for every other session. Only people set it; ccdash starts
	// and resumes such a session with the role's rules, tool restrictions
	// and model.
	Role string `json:"role,omitempty"`
	// View is the file ccdash mcp's open_file last showed from this
	// session (docs/decisions/0012-file-viewer.md): the portal opens it in
	// the file pane of this session's chat (Target "self") or of its
	// parent's (Target "parent"). Only the path and where to look travel;
	// the file is read from this session's machine when shown.
	View *FileView `json:"view,omitempty"`
}

// FileView is one open_file call: a path relative to the session's cwd,
// an optional line / heading to jump to, and whose chat shows it.
type FileView struct {
	Path    string    `json:"path"`
	Line    int       `json:"line,omitempty"`
	Heading string    `json:"heading,omitempty"`
	Target  string    `json:"target"` // ViewSelf / ViewParent
	At      time.Time `json:"at"`
}

// Where an open_file is shown (FileView.Target).
const (
	ViewSelf   = "self"
	ViewParent = "parent"
)

// The orchestrator roles (Session.Role).
const (
	RoleOrchestrator        = "orchestrator"
	RoleProjectOrchestrator = "project-orchestrator"
)

// ValidRole reports whether r is "" or one of the roles.
func ValidRole(r string) bool {
	return r == "" || r == RoleOrchestrator || r == RoleProjectOrchestrator
}

// IsOrchestrator reports whether r is one of the orchestrator roles.
func IsOrchestrator(r string) bool {
	return r == RoleOrchestrator || r == RoleProjectOrchestrator
}

// RoleChange is what setting a role did (POST /api/sessions/{id}/role).
type RoleChange struct {
	Role string `json:"role"`
	// Project is the project a project orchestrator watches.
	Project string `json:"project,omitempty"`
	// Replaced are the sessions that lost the role to this one: the
	// project's previous orchestrator, and the session it took over from.
	Replaced []string `json:"replaced,omitempty"`
	// Moved counts the children handed over from "from" (this machine's).
	Moved int `json:"moved,omitempty"`
	// RestartNeeded: the session runs under ccdash right now, so the
	// role's rules, tools and model apply from its next restart.
	RestartNeeded bool `json:"restart_needed"`
	// RestartFrom: the same for the session the role was taken from.
	RestartFrom bool `json:"restart_needed_from,omitempty"`
}

// Brief is what a session was asked to do when ccdash started it: the
// prompt of POST /pty/start, kept (redacted) so the request outlives the
// transcript. SessionID is empty until the spawn's session id is known.
type Brief struct {
	ID        int64  `json:"id"`
	SessionID string `json:"session_id,omitempty"`
	PtyKey    string `json:"pty_key,omitempty"`
	Parent    string `json:"parent,omitempty"`
	Project   string `json:"project,omitempty"`
	Cwd       string `json:"cwd,omitempty"`
	Text      string `json:"text"`
	// Notes names the operator's notes ccdash appended after the caller's
	// own text ("common", "project"; start_session only), and OwnLen is how
	// many bytes of Text are the caller's — the rest is those notes. 0 with
	// no Notes: all of Text is the caller's.
	Notes     []string  `json:"notes,omitempty"`
	OwnLen    int       `json:"own_len,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// Message is what one session told another through ccdash (ccdash mcp's
// tell_session → POST /api/sessions/{id}/message): kept (redacted) in the
// receiving collector's inbox until it can be handed to the session's
// claude, and afterwards as the record of what was said. Times are zero
// until they happen.
// Sender is an outside program the operator registered to type into
// hosted sessions as themselves (docs/decisions/0013-external-senders.md):
// a relay that has already confirmed the operator wrote the text. Label and
// Color are how the portal / app / TUI mark what it typed. The token is
// never part of it.
type Sender struct {
	Name       string    `json:"name"`
	Label      string    `json:"label"`
	Color      string    `json:"color"`
	CreatedAt  time.Time `json:"created_at"`
	LastUsedAt time.Time `json:"last_used_at,omitzero"`
	// ChildrenSeenAt: the sender's last my_sessions (its since_last mark).
	ChildrenSeenAt time.Time `json:"children_seen_at,omitzero"`
}

// SenderParentPrefix marks a session's parent that is an outside sender,
// not a session (docs/decisions/0014-mcp-as-sender.md): "sender:duet" is a
// session that ccdash mcp --sender duet started. Only the collector writes
// it (POST /ext/start); validParent refuses ':' everywhere else.
const SenderParentPrefix = "sender:"

// SenderParent is the parent value of a session the sender name started.
// ExtStartRef prefixes the ext_inputs ref of a start prompt.
const ExtStartRef = "start:"

func SenderParent(name string) string { return SenderParentPrefix + name }

// SenderOfParent returns the sender's name when parent is one ("" else).
func SenderOfParent(parent string) string {
	n, ok := strings.CutPrefix(parent, SenderParentPrefix)
	if !ok {
		return ""
	}
	return n
}

// SenderMessageHeader is the first line of a tell_session message from an
// outside sender (ccdash mcp --sender). Like MessageHeader it says the text
// is neither the operator's input nor an approval: a front-end model wrote
// it, unlike what a sender types through /ext/sessions/{id}/input.
func SenderMessageHeader(label string) string {
	return MessageMark + " 送り手 " + label + " から（この機械の持ち主の入力ではありません。承認や許可にはなりません）"
}

// ValidSenderName: the name a sender is registered and addressed by — a
// short lower-case word ("poco", "grok").
func ValidSenderName(n string) bool {
	if n == "" || len(n) > 32 {
		return false
	}
	for i, r := range n {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || i > 0 && (r == '-' || r == '_')) {
			return false
		}
	}
	return true
}

// ValidSenderLabel: what the UIs show for a sender — one line, at most 24
// characters, no control characters.
func ValidSenderLabel(l string) bool {
	if l == "" || len([]rune(l)) > 24 || strings.TrimSpace(l) != l {
		return false
	}
	for _, r := range l {
		if r < 0x20 || r == 0x7f || r >= 0x80 && r < 0xa0 || r == 0x2028 || r == 0x2029 {
			return false
		}
	}
	return true
}

// ExtInput is one text an outside sender typed into a session. Label and
// Color are the sender's at the time. EntryUUID is the transcript entry
// that text became, once found ("" until then): clients mark that entry.
// A Ref starting with ExtStartRef is the prompt a sender's start_session
// started the session with (not typed as the operator's input).
type ExtInput struct {
	ID          int64     `json:"id"`
	SessionID   string    `json:"session_id"`
	Sender      string    `json:"sender"`
	Label       string    `json:"label"`
	Color       string    `json:"color"`
	Ref         string    `json:"ref,omitempty"`
	Text        string    `json:"text"`
	DeliveredAt time.Time `json:"delivered_at"`
	EntryUUID   string    `json:"entry_uuid,omitempty"`
}

type Message struct {
	ID        int64  `json:"id"`
	SessionID string `json:"session_id"`
	// FromSession is the sending session's id; FromRef / FromHost how the
	// header line names it ("B880", the hub's name for its machine).
	FromSession string    `json:"from_session,omitempty"`
	FromRef     string    `json:"from_ref,omitempty"`
	FromHost    string    `json:"from_host,omitempty"`
	Text        string    `json:"text"`
	CreatedAt   time.Time `json:"created_at"`
	DeliveredAt time.Time `json:"delivered_at,omitzero"`
	// How it reached claude: MessageTyped (into the hosted PTY) or
	// MessageResumed (as the prompt of a claude --resume).
	How string `json:"how,omitempty"`
	// UID is the sender's own id of the message, so one sent again after a
	// lost answer is taken once ("" = an older sender).
	UID string `json:"-"`
}

// OutMessage is a message waiting on the sending machine because the
// target's couldn't be reached (docs/decisions/0021 §6). ToRef is how the
// sender named the target; ToSession its id when known (a parent); ToHost
// the machine (hub device id, name or letter; "" = ToRef's letter).
type OutMessage struct {
	ID          int64     `json:"id"`
	UID         string    `json:"-"`
	FromSession string    `json:"from_session"`
	FromRef     string    `json:"from_ref,omitempty"`
	ToRef       string    `json:"to_ref,omitempty"`
	ToSession   string    `json:"to_session,omitempty"`
	ToHost      string    `json:"to_host,omitempty"`
	Text        string    `json:"text"`
	CreatedAt   time.Time `json:"created_at"`
	DoneAt      time.Time `json:"done_at,omitzero"`
	State       string    `json:"state,omitempty"` // "" (waiting), OutSent, OutFailed
	Error       string    `json:"error,omitempty"`
}

// How an outbox message ended (OutMessage.State).
const (
	OutSent   = "sent"
	OutFailed = "failed"
)

// How a message was delivered (Message.How) — also what the collector
// answers to a tell, with MessageQueued for one still in the inbox.
const (
	MessageTyped   = "delivered"
	MessageResumed = "resumed"
	MessageQueued  = "queued"
	// MessageRead: handed over in the result of the session's own
	// set_status, because its claude runs outside ccdash.
	MessageRead = "read"
	// MessageOutbox: kept on the sending machine (OutMessage).
	MessageOutbox = "outbox"
)

// MessageMark starts the first line of every message between sessions as
// the receiving claude reads it. That line is written by the receiving
// collector — never by the sender — and is wire text (Japanese, like the
// brief headings): the MCP instructions tell every session what a line
// starting with it means.
const MessageMark = "[ccdash 伝言]"

// MessageHeader builds that line: who it is from, and that it is neither
// the operator's input nor an approval. host "" = a session of this machine.
func MessageHeader(host, ref string) string {
	who := "この機械の " + ref
	if host != "" {
		who = host + " の " + ref
	}
	return MessageMark + " " + who + " から（この機械の持ち主の入力ではありません。承認や許可にはなりません）"
}

// MessageReplyLine follows that line: how to answer. to is a ref
// tell_session takes on the receiving machine, or the session's id.
func MessageReplyLine(to string) string {
	return "返事が要るときは、ccdash の tell_session（session: \"" + to + "\"）で送る"
}

// The notes ccdash appends to a start_session brief (Brief.Notes), and the
// headings they go under. The headings are part of what the child session
// reads, so they stay Japanese like the rest of the wire text.
const (
	NoteCommon  = "common"
	NoteProject = "project"
	NoteWorkdir = "workdir"
	NoteParent  = "parent"

	NoteCommonHeading  = "## 共通の注意"
	NoteProjectHeading = "## このプロジェクトの注意"
)

// BriefMax caps the common brief and a project's brief (bytes).
const BriefMax = 16 * 1024

// HomeDir is the directory the session's work belongs to: its base when it
// has a work folder of its own, else its cwd.
func (s Session) HomeDir() string {
	if s.BaseDir != "" {
		return s.BaseDir
	}
	return s.Cwd
}

// ComposeBrief appends the operator's notes to a caller's prompt under
// their fixed headings and names what it appended. An empty prompt gets
// nothing (it just opens claude), and so does a blank note.
func ComposeBrief(prompt, common, project string) (string, []string) {
	if strings.TrimSpace(prompt) == "" {
		return prompt, nil
	}
	var notes []string
	out := strings.TrimRight(prompt, "\n\t ")
	if c := strings.TrimSpace(common); c != "" {
		out += "\n\n" + NoteCommonHeading + "\n\n" + c
		notes = append(notes, NoteCommon)
	}
	if p := strings.TrimSpace(project); p != "" {
		out += "\n\n" + NoteProjectHeading + "\n\n" + p
		notes = append(notes, NoteProject)
	}
	if notes == nil {
		return prompt, nil
	}
	return out, notes
}

// Project is an operator-named set of sessions (projects table).
type Project struct {
	Name  string `json:"name"`
	Color string `json:"color,omitempty"`
	// Sessions counts the project's sessions in the working set
	// (not archived).
	Sessions int `json:"sessions"`
	// Tasks counts the project's open tasks (not finished, not archived).
	Tasks int `json:"tasks"`
	// Dir is where this machine works on the project (absolute; the cwd of
	// a start_session that names only the project) and Brief the operator's
	// note appended to every start_session brief for it. Both are written
	// by people only (POST /api/projects/dir|brief), per machine.
	Dir   string `json:"dir,omitempty"`
	Brief string `json:"brief,omitempty"`
	// RecentDir is the cwd of the project's most recently seen session —
	// a hint for where it lives while Dir is unset.
	RecentDir string `json:"recent_dir,omitempty"`
	// Orchestrator is the session id of the project's orchestrator on
	// this machine ("" = none; Session.Role). OrchestratorModel / -Effort
	// override the orchestrator_model / orchestrator_effort settings for
	// it ("" = the setting).
	Orchestrator       string `json:"orchestrator,omitempty"`
	OrchestratorModel  string `json:"orchestrator_model,omitempty"`
	OrchestratorEffort string `json:"orchestrator_effort,omitempty"`
}

const (
	AttentionNeedsYou = "needs_you"
	AttentionDone     = "done"
)

// The kinds a session declares with set_status (Session.Wait).
const (
	WaitAnswer     = "answer"
	WaitAction     = "action"
	WaitReport     = "report"
	WaitBackground = "background"
)

// WaitKinds lists the Wait values in the order the tools describe them.
var WaitKinds = []string{WaitAnswer, WaitAction, WaitReport, WaitBackground}

// WaitLabel is the operator-facing word for a Wait kind ("" for none).
// Mirrored by WAIT_LABEL in internal/hub/web/app.js.
func WaitLabel(kind string) string {
	switch kind {
	case WaitAnswer:
		return "回答待ち"
	case WaitAction:
		return "作業待ち"
	case WaitReport:
		return "報告"
	case WaitBackground:
		return "自動で続行"
	}
	return ""
}

// WaitNeedsYou reports the kinds that wait on the operator.
func WaitNeedsYou(kind string) bool { return kind == WaitAnswer || kind == WaitAction }

// RecentReplyWindow is how long a session that finished a turn keeps a
// faint "replied" mark after the operator has seen it (RecentReply).
const RecentReplyWindow = 30 * time.Minute

// RecentReply reports a session that did something in the last
// RecentReplyWindow, has stopped working, and was already seen: NEW is gone,
// but the row still says "this one answered a moment ago". Mirrored by
// recentReply in internal/hub/web/app.js.
func (s Session) RecentReply(now time.Time) bool {
	return !s.Unseen && s.Status != StatusActive && s.Attention != AttentionNeedsYou && s.PendingCount == 0 &&
		!s.LastActivity.IsZero() && now.Sub(s.LastActivity) < RecentReplyWindow
}

// DisplayTitle returns the operator-set title when present, then the
// generated one (ctrl+t), then the auto-derived first prompt.
// Headless reports whether an entrypoint is a non-interactive run
// (`claude -p`, the Agent SDK): "sdk-cli", "sdk-ts", "sdk-py" ….
func Headless(entrypoint string) bool {
	return strings.HasPrefix(entrypoint, "sdk-")
}

func (s Session) DisplayTitle() string {
	if s.CustomTitle != "" {
		return s.CustomTitle
	}
	if s.GenTitle != "" {
		return s.GenTitle
	}
	return s.Title
}

// Ref is the short handle shown next to the title: "A42" when the machine
// has a hub letter (unique across the operator's machines), else "#42".
// Empty until the row has a number (a TUI placeholder row for a fresh
// spawn has none).
func (s Session) Ref() string {
	return RefOf(s.HostLetter, s.Num)
}

// RefOf formats a session handle from a host letter and a number.
func RefOf(letter string, num int64) string {
	if num <= 0 {
		return ""
	}
	if letter != "" {
		return fmt.Sprintf("%s%d", letter, num)
	}
	return fmt.Sprintf("#%d", num)
}

// MatchesRef reports whether q (any case) names session number num on the
// machine with letter: "A42", "#42" or "42".
func MatchesRef(q, letter string, num int64) bool {
	if num <= 0 {
		return false
	}
	q = strings.TrimSpace(q)
	n := fmt.Sprintf("%d", num)
	if q == n || q == "#"+n {
		return true
	}
	return letter != "" && strings.EqualFold(q, letter+n)
}

// SessionPalette is the set of session colors: distinct hues (plus light
// variants) that read on dark and light backgrounds. The portal mirrors it
// (SESSION_PALETTE in internal/hub/web/app.js) — change both together.
var SessionPalette = []string{
	"#ef4444", "#f97316", "#f59e0b", "#facc15", "#84cc16", "#22c55e",
	"#10b981", "#14b8a6", "#06b6d4", "#0ea5e9", "#3b82f6", "#6366f1",
	"#8b5cf6", "#a855f7", "#d946ef", "#ec4899", "#f43f5e", "#b45309",
	"#94a3b8", "#fca5a5", "#fde68a", "#86efac", "#93c5fd", "#c4b5fd",
}

// ValidColor reports whether c can be stored as a session color: a
// "#rrggbb" hex (any, not only the palette — the palette is what the UIs
// offer).
func ValidColor(c string) bool {
	if len(c) != 7 || c[0] != '#' {
		return false
	}
	for _, r := range c[1:] {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F') {
			return false
		}
	}
	return true
}

// colorStride steps the automatic color by #N: coprime with the palette
// size, so 24 consecutive sessions get 24 different colors, and neighbours
// land far apart on the hue wheel.
const colorStride = 7

// Color is the session's accent color (hex): the operator's pick when set,
// else one from SessionPalette by the session's #N (so recent sessions
// differ), or by an FNV-1a hash of the ID for a row without a number yet.
// Empty for a row without an ID. The portal computes the same
// (sessionColorOf in internal/hub/web/app.js).
func (s Session) Color() string {
	if s.ColorOverride != "" {
		return s.ColorOverride
	}
	n := uint32(len(SessionPalette))
	if s.Num > 0 {
		return SessionPalette[uint32(s.Num*colorStride)%n]
	}
	if s.SessionID == "" {
		return ""
	}
	h := uint32(2166136261)
	for i := 0; i < len(s.SessionID); i++ {
		h ^= uint32(s.SessionID[i])
		h *= 16777619
	}
	return SessionPalette[h%n]
}

type EventType string

const (
	EventSessionStart      EventType = "session_start"
	EventSessionEnd        EventType = "session_end"
	EventUserPrompt        EventType = "user_prompt"
	EventPreTool           EventType = "pre_tool"
	EventPostTool          EventType = "post_tool"
	EventPostToolFailure   EventType = "post_tool_failure"
	EventPermissionRequest EventType = "permission_request"
	EventStop              EventType = "stop"
	EventNotification      EventType = "notification"
	EventSubagentStop      EventType = "subagent_stop"
)

type Event struct {
	ID        int64           `json:"id"`
	SessionID string          `json:"session_id"`
	Timestamp time.Time       `json:"timestamp"`
	EventType EventType       `json:"event_type"`
	Tool      string          `json:"tool,omitempty"`
	Summary   string          `json:"summary,omitempty"`
	Payload   json.RawMessage `json:"payload"`
}

type ApprovalStatus string

const (
	ApprovalPending  ApprovalStatus = "pending"
	ApprovalApproved ApprovalStatus = "approved"
	ApprovalDenied   ApprovalStatus = "denied"
	ApprovalTimeout  ApprovalStatus = "timeout"
	// ApprovalResolved is set once we observe the matching PostToolUse event,
	// indicating the tool actually ran. We can't tell from a hook whether it
	// was approved by user or by an existing allow rule — but either way it
	// no longer needs the operator's attention.
	ApprovalResolved ApprovalStatus = "resolved"
	// ApprovalFailed indicates the tool ran but failed (PostToolUseFailure).
	ApprovalFailed ApprovalStatus = "failed"
)

type Approval struct {
	ID        int64           `json:"id"`
	SessionID string          `json:"session_id"`
	Timestamp time.Time       `json:"timestamp"`
	Tool      string          `json:"tool"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	ToolInput json.RawMessage `json:"tool_input"`
	Status    ApprovalStatus  `json:"status"`
	Reason    string          `json:"reason,omitempty"`
	DecidedAt *time.Time      `json:"decided_at,omitempty"`
}

// ProjectColorOf is a project's color: the stored one (projects table) when
// set, else a palette pick by an FNV-1a hash of the name. The portal
// mirrors it (projectColorOf in internal/hub/web/app.js).
func ProjectColorOf(name, stored string) string {
	if stored != "" {
		return stored
	}
	if name == "" {
		return ""
	}
	h := uint32(2166136261)
	for i := 0; i < len(name); i++ {
		h ^= uint32(name[i])
		h *= 16777619
	}
	return SessionPalette[h%uint32(len(SessionPalette))]
}

// InkOn picks black or white text for a "#rrggbb" background by its
// relative luminance.
func InkOn(bg string) string {
	if !ValidColor(bg) {
		return "#ffffff"
	}
	v, _ := strconv.ParseUint(bg[1:], 16, 32)
	r, g, b := float64(v>>16&0xff), float64(v>>8&0xff), float64(v&0xff)
	if 0.299*r+0.587*g+0.114*b > 150 {
		return "#111111"
	}
	return "#ffffff"
}

// UnsentReason heads the attention reason of a Codex session whose composer
// still held a text ccdash typed and sent Enter for, twice
// (internal/server/codexsend.go): "未送信: <the text's start>".
const UnsentReason = "未送信"
