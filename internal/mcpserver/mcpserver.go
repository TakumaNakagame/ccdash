// Package mcpserver is `ccdash mcp`: a Model Context Protocol server on
// stdio that lets Claude see what ccdash sees — projects, sessions, what
// needs the operator, a session's recent conversation — and organize it:
// put sessions into projects, create / rename / merge projects, recolor
// them, retitle, pin, recolor and archive sessions, put them on the grid,
// mark them seen — start a new claude session in a directory
// (start_session, like the TUI's `n`), and stop / resume a session the
// collector hosts (stop_session, resume_session). It goes through
// store.Store, so it works against the local DB or a remote collector (-r)
// alike. It never answers approvals; --read-only drops the organizing tools
// and the session lifecycle ones.
//
// The protocol subset is small enough to speak by hand: newline-delimited
// JSON-RPC 2.0 with initialize, ping, tools/list and tools/call.
package mcpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/codex"
	"github.com/TakumaNakagame/ccdash/internal/hubcfg"
	"github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/settings"
	"github.com/TakumaNakagame/ccdash/internal/store"
	"github.com/TakumaNakagame/ccdash/internal/transcript"
)

// protocolVersion is what we answer when the client asks for a version we
// don't know; known ones are echoed back.
const protocolVersion = "2025-06-18"

var knownVersions = map[string]bool{"2024-11-05": true, "2025-03-26": true, "2025-06-18": true}

// Server serves one stdio connection.
type Server struct {
	st       store.Store
	version  string
	readOnly bool
	sender   string                  // --sender: the outside sender this server acts as (sender.go); "" = a claude session
	codex    bool                    // --agent codex: the caller is a Codex session (codex.go)
	rejoin   func() (*Fleet, string) // WithRejoin
	hubURL   string                  // hub origin for session links; "" = not joined, no links
	fleet    *Fleet                  // the other hosts through the hub; nil = this machine only (hosts.go)
	now      func() time.Time
	self     func() string // the calling claude's session id ("" = unknown); see selfSession
	letter   func() string // this machine's hub letter (hubcfg.Letter); nil with -r
	// roleEnv is the role the collector started this claude with
	// (CCDASH_ROLE …; role.go); nil = never from the environment.
	roleEnv func() (role, project string)
}

// WithHubURL makes every session row carry a link to its chat in that hub's
// portal (<hub>/s/<session id>; the hub finds the device).
func (s *Server) WithHubURL(u string) *Server {
	s.hubURL = strings.TrimRight(u, "/")
	return s
}

// New returns a server over st; readOnly leaves out the organizing tools.
func New(st store.Store, version string, readOnly bool) *Server {
	return &Server{st: st, version: version, readOnly: readOnly, now: time.Now, self: selfSession, letter: hubcfg.Letter, roleEnv: envRole}
}

func (s *Server) tools() []map[string]any {
	if s.sender != "" {
		return s.senderTools()
	}
	if s.codex {
		return s.codexTools()
	}
	// set_status touches only the caller's own session, so --read-only
	// keeps it: the status rule holds in every session.
	// open_file likewise only points the caller's own (or its parent's)
	// chat at one of the caller's files; it reads nothing back.
	out := append(append(append([]map[string]any{}, readTools...), taskReadTools...), statusTool, openFileTool)
	if s.readOnly {
		return out
	}
	return append(append(out, writeTools...), taskWriteTools...)
}

var statusTool = map[string]any{
	"name": "set_status",
	"description": "Tell the operator what this session hands back at the end of the turn — call it once, then write your final message once, after the call (never the report before the call and again after it). " +
		"answer = you wait for their answer / decision; action = they must do something themselves first; " +
		"report = done, the message just reports; background = you wait on something else (CI, a build, a task) and continue by yourself. " +
		"note: one short line in the operator's language (what you need / what you report). The status shows in ccdash (TUI, portal, app) and answer / action mark the session \"needs you\".",
	"inputSchema": required(map[string]any{
		"status":  map[string]any{"type": "string", "enum": model.WaitKinds},
		"note":    map[string]any{"type": "string", "description": "one short line: what you need from the operator, or what you report"},
		"session": map[string]any{"type": "string", "description": "only if the call fails to find your session: your session id"},
	}, "status", "note"),
	"annotations": map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": true},
}

var openFileTool = map[string]any{
	"name": "open_file",
	"description": "Show a file from your working directory in ccdash's file pane, beside the chat in the portal — use it instead of printing a draft or report in full, " +
		"e.g. right after writing reports/x.md. target self (default) = your own chat; parent = the chat of the session that started you (your orchestrator), " +
		"when what you wrote is for it to read. Pick by who should look. path is relative to your cwd (or absolute under it); line / heading jump there. " +
		"Files outside your cwd, secrets (.env, keys, ~/.aws …) and big files (> 2 MB text, 10 MB image) are refused. The operator sees it the next time that chat is open.",
	"inputSchema": required(map[string]any{
		"path":    map[string]any{"type": "string", "description": "file to show, relative to your working directory"},
		"line":    map[string]any{"type": "integer", "description": "1-based line to jump to (code / text)"},
		"heading": map[string]any{"type": "string", "description": "Markdown heading to jump to (its text)"},
		"target":  map[string]any{"type": "string", "enum": []string{model.ViewSelf, model.ViewParent}, "description": "whose chat shows it: self (default) or parent"},
	}, "path"),
	"annotations": map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": true},
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// Serve reads requests from r until EOF and writes responses to w.
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	enc := json.NewEncoder(w)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req request
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			if err := enc.Encode(response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32700, "parse error"}}); err != nil {
				return err
			}
			continue
		}
		result, rerr := s.handle(ctx, req)
		if len(req.ID) == 0 { // a notification: no reply
			continue
		}
		resp := response{JSONRPC: "2.0", ID: req.ID, Result: result, Error: rerr}
		if rerr == nil && result == nil {
			resp.Result = struct{}{}
		}
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	return sc.Err()
}

func (s *Server) handle(ctx context.Context, req request) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		v := protocolVersion
		if knownVersions[p.ProtocolVersion] {
			v = p.ProtocolVersion
		}
		return map[string]any{
			"protocolVersion": v,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "ccdash", "version": s.version},
			"instructions":    s.instructions(),
		}, nil
	case "ping":
		return struct{}{}, nil
	case "tools/list":
		return map[string]any{"tools": s.tools()}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, &rpcError{-32602, "invalid params"}
		}
		out, err := s.call(ctx, p.Name, p.Arguments)
		if err != nil {
			// Tool failures are results the model can read, not protocol errors.
			return map[string]any{"isError": true, "content": []any{text(err.Error())}}, nil
		}
		return map[string]any{"content": []any{text(out)}}, nil
	}
	if strings.HasPrefix(req.Method, "notifications/") {
		return nil, nil
	}
	return nil, &rpcError{-32601, "method not found: " + req.Method}
}

func text(s string) map[string]any { return map[string]any{"type": "text", "text": s} }

func schema(props map[string]any) map[string]any {
	return map[string]any{"type": "object", "properties": props, "additionalProperties": false}
}

var readOnlyHint = map[string]any{"readOnlyHint": true}

var writeHint = map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": true}

var sessionList = map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": `sessions as refs ("A231"), "#N" / N for this machine, or session ids`}

// required is schema plus the arguments a call must carry. With none it
// leaves "required" out: a nil slice would be written as null, and Claude
// Code refuses the whole tools/list for one "required": null — every ccdash
// tool gone from the session (v1.5.0-rc.2; TestToolSchemas).
func required(props map[string]any, req ...string) map[string]any {
	m := schema(props)
	if len(req) > 0 {
		m["required"] = req
	}
	return m
}

// agentCodex: model.AgentCodex (start_session has a parameter named model).
const agentCodex = "codex"

var writeTools = []map[string]any{
	{
		"name": "start_session",
		"description": "Start a new claude session in a directory, hosted by the ccdash collector (what `n` does in the TUI). The session shows up in ccdash, live in its right pane, where the operator drives it. Optionally put it into a project and give it a first prompt and choose its model and effort; the result reports the model / effort it was started with. " +
			"ccdash appends the operator's own notes to a non-empty prompt — a common one per machine and one per project (answer language, git rules, what needs a confirmation…) — so don't repeat such cautions; notes in the result names what was appended, plain: true appends nothing, and only the operator can write them. " +
			"For another machine pass host and a directory that exists there. " +
			"Every job runs in a folder of its own: pass workdir, a short name for the job, and ccdash makes the folder under cwd (or the project's directory) — a git worktree beside the repository on a new branch work/<name>, or <dir>/work/<date>-<name> elsewhere — starts the session there and tells it so. So pass the project's or the repository's directory as cwd, don't make folders or worktrees yourself, and don't ask for one in the prompt. A cwd that already is one job's folder is used as it is. " +
			"The calling session becomes its parent (my_sessions lists it) and the prompt is kept as the session's brief. Waits up to ~10 s for claude to register and returns ref, session_id, url and peer (its name for Claude Code's SendMessage; this machine only); " +
			"pending: true (with started = the PTY key) when it isn't up yet, plus waiting_on when it stopped at a dialog the operator must answer.",
		"inputSchema": required(map[string]any{
			"cwd":             map[string]any{"type": "string", "description": "absolute path of an existing directory on the collector's machine. Optional when project has a working directory there; an explicit cwd wins over it. For work on one repository of a project that has several, that repository"},
			"workdir":         map[string]any{"type": "string", "description": "short name of the job, for its own folder and branch, e.g. \"local-llm\" or \"fix-login\" (letters, digits, - _ .; no path, no date). Always pass it unless in_place is given or cwd already is a job's folder"},
			"in_place":        map[string]any{"type": "string", "description": "start in cwd itself, with no folder of its own, and why. Only for work that must happen in that very directory (running a service there, tidying it, going on with uncommitted changes) — not because the job is small or only reads"},
			"project":         map[string]any{"type": "string", "description": "put the new session into this project: an existing one (list_projects) whenever one covers the work; its working directory and note apply"},
			"new_project":     newProjectArg,
			"prompt":          map[string]any{"type": "string", "description": "first message to send claude; empty = just open it (nothing is appended)"},
			"plain":           map[string]any{"type": "boolean", "description": "send the prompt exactly as given: don't append the operator's common / project notes (default false)"},
			"permission_mode": map[string]any{"type": "string", "enum": []string{"manual", "acceptEdits", "auto", "plan"}, "description": "claude --permission-mode; default = claude's own"},
			"model":           map[string]any{"type": "string", "description": "claude --model: an alias (fable, opus, sonnet, haiku) or a full model id. Omit to use the operator's ccdash setting 'Default model' (and, with that empty, whatever claude picks). Pick a cheaper model for simple work when the operator asked for that"},
			"report_back":     map[string]any{"type": "boolean", "description": "ask it to send you its result (or what stopped it) with tell_session when it ends; that message starts a turn of yours. Pass it when you go on with the result; leave it out when you watch with my_sessions (default false)"},
			"agent":           map[string]any{"type": "string", "enum": []string{"claude", agentCodex}, "description": "which coding agent runs it: claude (default) or codex (OpenAI's Codex CLI; the host must have it installed and signed in). With codex, model is an OpenAI model id (omit it for the host's default), permission_mode doesn't apply, and the session is reached with tell_session, not SendMessage. What it is sent goes to OpenAI"},
			"effort":          map[string]any{"type": "string", "enum": codex.Efforts, "description": "claude --effort (ultra: codex only); omit to use the operator's ccdash setting 'Default effort' (or claude's own)"},
		}),
		"annotations": map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": false},
	},
	{
		"name": "stop_session",
		"description": "Stop one session: ends its claude process (SIGTERM, then a kill), which the ccdash collector hosts. " +
			"Side effects: whatever that claude is doing is cut off (a reply mid-turn is lost; tools it started may be left half done), and the operator loses it in their live view until it is resumed. " +
			"The transcript is kept; resume_session brings the session back. Only for sessions started by ccdash (TUI `n`, the portal, start_session or resumed there) — " +
			"a claude started in a terminal can't be stopped from here. Refuses a session that is already stopped, your own session, and (unless force) one that is working mid-turn. Use it only when the operator asked to stop that session.",
		"inputSchema": required(map[string]any{
			"session": map[string]any{"type": "string", "description": `one session: "#N", N or session id`},
			"force":   map[string]any{"type": "boolean", "description": "also stop a session that is working mid-turn (status active)"},
		}, "session"),
		"annotations": map[string]any{"readOnlyHint": false, "destructiveHint": true, "idempotentHint": false},
	},
	{
		"name": "resume_session",
		"description": "Resume a stopped session: starts `claude --resume` on its transcript in its own directory, hosted by the ccdash collector, so it shows up running in ccdash again (live in its right pane; an archived session is unarchived). " +
			"Refuses a session that is still running — under ccdash or in a terminal. Optionally send a first prompt and pick the permission mode.",
		"inputSchema": required(map[string]any{
			"session":         map[string]any{"type": "string", "description": `one session: "#N", N or session id`},
			"prompt":          map[string]any{"type": "string", "description": "message to send once it is back; empty = just open it"},
			"permission_mode": map[string]any{"type": "string", "enum": []string{"manual", "acceptEdits", "auto", "plan"}, "description": "claude --permission-mode; default = claude's own"},
		}, "session"),
		"annotations": map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": false},
	},
	{
		"name": "schedule_restart",
		"description": "Schedule a restart of the ccdash collector (e.g. to load an updated ccdash) for when no session it hosts is busy — working, holding an approval or a question, or waiting on something in the background. " +
			"Then every hosted session is stopped and resumed with claude --resume (conversations are kept; an unregistered fresh claude with no prompt yet is dropped), and ccdash is unreachable for a few seconds. " +
			"Nothing is cut off mid-turn: it keeps waiting while anything is busy, and gives up after timeout_minutes (default 120). The operator sees a warning in ccdash meanwhile and can cancel it. " +
			"Your own session counts as busy until your turn ends, so the restart (and your resume) comes after your final message. cancel: true drops a scheduled restart. Use it only when the operator asked for a restart.",
		"inputSchema": schema(map[string]any{
			"cancel":          map[string]any{"type": "boolean", "description": "cancel the scheduled restart instead"},
			"timeout_minutes": map[string]any{"type": "integer", "description": "give up after this many minutes of waiting (default 120, max 1440)"},
		}),
		"annotations": map[string]any{"readOnlyHint": false, "destructiveHint": true, "idempotentHint": true},
	},
	{
		"name": "update_ccdash",
		"description": "Update ccdash itself on a host (this machine by default; host = another joined machine): installs the newest official release of the channel " +
			"(stable, or dev = rc builds too; never a URL, version or file), then that collector restarts once none of its hosted sessions is busy, like schedule_restart. " +
			"The download runs in the background: the reply is the state when it started; call again with check: true to see current / installed / last. " +
			"check: true only reports the version state (current, latest, available) and installs nothing. Use it only when the operator asked for an update, and tell them what you did.",
		"inputSchema": schema(map[string]any{
			"channel": map[string]any{"type": "string", "enum": []string{"stable", "dev"}, "description": "release channel; default = the host's own (its update_channel setting)"},
			"check":   map[string]any{"type": "boolean", "description": "only report the version state; install nothing"},
		}),
		"annotations": map[string]any{"readOnlyHint": false, "destructiveHint": true, "idempotentHint": true},
	},
	{
		"name":        "set_project",
		"description": "Put sessions into an existing project (list_projects), or take them out with an empty project. A name no host has is refused unless new_project is true.",
		"inputSchema": required(map[string]any{
			"sessions":    sessionList,
			"project":     map[string]any{"type": "string", "description": `project name; "" removes the sessions from their project`},
			"new_project": newProjectArg,
		}, "sessions", "project"),
		"annotations": writeHint,
	},
	{
		"name":        "rename_project",
		"description": "Rename a project. Renaming it to the name of another existing project merges the two (the sessions move over, the target keeps its color).",
		"inputSchema": required(map[string]any{
			"from": map[string]any{"type": "string"},
			"to":   map[string]any{"type": "string"},
		}, "from", "to"),
		"annotations": writeHint,
	},
	{
		"name":        "order_projects",
		"description": "Set the order projects appear in (first = top of the list). Listed projects go first in the given order; the rest follow in their current order.",
		"inputSchema": required(map[string]any{
			"projects": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		}, "projects"),
		"annotations": writeHint,
	},
	{
		"name":        "set_project_color",
		"description": `Set a project's color: "#rrggbb", or "random" for one that keeps apart from the other projects' colors.`,
		"inputSchema": required(map[string]any{
			"project": map[string]any{"type": "string"},
			"color":   map[string]any{"type": "string"},
		}, "project", "color"),
		"annotations": writeHint,
	},
	{
		"name":        "set_title",
		"description": "Rename a session as shown in ccdash (an empty title goes back to the automatic one).",
		"inputSchema": required(map[string]any{
			"session": map[string]any{"type": "string", "description": `"#N", N or session id`},
			"title":   map[string]any{"type": "string"},
		}, "session", "title"),
		"annotations": writeHint,
	},
	{
		"name":        "set_later",
		"description": "Mark sessions \"watch later\" (gathered at the top of the list until cleared) or clear the mark.",
		"inputSchema": required(map[string]any{
			"sessions": sessionList,
			"later":    map[string]any{"type": "boolean"},
		}, "sessions", "later"),
		"annotations": writeHint,
	},
	{
		"name":        "set_grid",
		"description": "Put sessions on the grid (the tiled view shared by the TUI's V and the portal's grid; tiles go in the order they were put there) or take them off.",
		"inputSchema": required(map[string]any{
			"sessions": sessionList,
			"grid":     map[string]any{"type": "boolean"},
		}, "sessions", "grid"),
		"annotations": writeHint,
	},
	{
		"name":        "set_pinned",
		"description": "Pin sessions (kept at the top of their list / project block, most recently pinned first; never auto-archived) or unpin them.",
		"inputSchema": required(map[string]any{
			"sessions": sessionList,
			"pinned":   map[string]any{"type": "boolean"},
		}, "sessions", "pinned"),
		"annotations": writeHint,
	},
	{
		"name":        "set_color",
		"description": `Set sessions' color bar: "#rrggbb", "random" for one that keeps apart from the running sessions' colors, or "" for the automatic one.`,
		"inputSchema": required(map[string]any{
			"sessions": sessionList,
			"color":    map[string]any{"type": "string"},
		}, "sessions", "color"),
		"annotations": writeHint,
	},
	{
		"name":        "mark_seen",
		"description": "Mark sessions as seen by the operator: clears NEW and the finished-unseen (done) mark, as opening them in ccdash does. Approvals, questions and declared answer / action waits stay.",
		"inputSchema": required(map[string]any{
			"sessions": sessionList,
		}, "sessions"),
		"annotations": writeHint,
	},
	{
		"name":        "set_archived",
		"description": "Archive sessions (hide them from the working list) or bring them back.",
		"inputSchema": required(map[string]any{
			"sessions": sessionList,
			"archived": map[string]any{"type": "boolean"},
		}, "sessions", "archived"),
		"annotations": writeHint,
	},
	{
		"name": "archive_finished",
		"description": "Tidy up: archive the sessions whose claude has exited (never a running one — it never stops claude). " +
			"Skips pinned and watch-later sessions and ones the operator hasn't looked at yet (NEW / finished unseen / needs you) unless include_unread. " +
			"Narrow it with sessions, project or idle_hours; dry_run lists what it would archive.",
		"inputSchema": schema(map[string]any{
			"sessions":       sessionList,
			"project":        map[string]any{"type": "string", "description": "only sessions in this project"},
			"idle_hours":     map[string]any{"type": "number", "description": "only sessions with no activity for this many hours (default 0 = any)"},
			"include_unread": map[string]any{"type": "boolean", "description": "also archive finished sessions the operator hasn't looked at"},
			"children_only":  map[string]any{"type": "boolean", "description": "only the calling session's own children (the sessions it started or adopted), on every reachable host unless host is given"},
			"dry_run":        map[string]any{"type": "boolean", "description": "list the sessions, archive nothing"},
		}),
		"annotations": map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": true},
	},
	{
		"name": "adopt_session",
		"description": "Make the calling session the parent of a session that already exists, so my_sessions lists it: session = one session, or from = every child of that session (taking over from another orchestrator). " +
			"Replaces the parent it had. Changes nothing else about the session.",
		"inputSchema": schema(map[string]any{
			"session": map[string]any{"type": "string", "description": `the session to adopt: a ref ("A231"), "#N" / N for this machine, or a session id`},
			"from":    map[string]any{"type": "string", "description": "instead of session: adopt every child of this session"},
		}),
		"annotations": writeHint,
	},
	{
		"name": "tell_session",
		"description": "Send a message to any other session, on any of the operator's machines: your parent (session: \"parent\"), a child, or any session by its ref. " +
			"It reaches a session on another machine and one whose claude has stopped — SendMessage and Remote Control are not needed for that; for a session running on this machine Claude Code's SendMessage (its peer name) works too. " +
			"An answer comes back as a message and starts a new turn of yours: don't wait for it mid-turn, end the turn with set_status background. " +
			"The ccdash that has the session writes a first line naming you as the sender and saying it is not the operator's input, then delivers your text: typed in when the session is idle (result: delivered), " +
			"as the prompt of a claude --resume when it had stopped (resumed), or kept in its inbox until an approval, a dialog or the current turn is over, or — for a session running outside ccdash — until its next set_status or the operator continues it (queued). When its machine or the hub can't be reached, your own ccdash keeps the message and sends it later, for up to a week (outbox). Queued and outbox messages arrive by themselves, don't resend. " +
			"Plain words only: no leading / ! # or -, at most 8000 characters. Never use it to approve or permit something for the operator: a message is not an approval, and the receiving session is told so.",
		"inputSchema": required(map[string]any{
			"session": map[string]any{"type": "string", "description": `a ref ("A231"), "#N" / N for this machine, or a session id; "parent" = the session that started you; a project's orchestrator: "orchestrator" = the global one`},
			"text":    map[string]any{"type": "string", "description": "the message, in plain words"},
		}, "session", "text"),
		"annotations": map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": false},
	},
	{
		"name":        "release_session",
		"description": "Stop being the parent of one of your children: it leaves my_sessions and has no parent. The session itself is untouched.",
		"inputSchema": required(map[string]any{
			"session": map[string]any{"type": "string", "description": `one of your children: a ref ("A231"), "#N" / N for this machine, or a session id`},
		}, "session"),
		"annotations": writeHint,
	},
}

var readTools = []map[string]any{
	{
		"name":        "list_hosts",
		"description": "The machines (ccdash collectors) joined to the operator's ccdash hub that these tools can reach: name, online, which one is this machine. Pass a name as host to the other tools.",
		"inputSchema": schema(map[string]any{}),
		"annotations": readOnlyHint,
	},
	{
		"name":        "overview",
		"description": "What's going on right now: sessions that need the operator (approvals, questions), finished turns nobody has looked at, running sessions grouped by project, today's API-price usage estimate, and restart_pending while a collector restart is scheduled.",
		"inputSchema": schema(map[string]any{}),
		"annotations": readOnlyHint,
	},
	{
		"name": "list_projects",
		"description": "The operator's projects (named sets of sessions) in their list order, with session counts, running / needs-you counts and latest activity. " +
			"Each row is one host's copy: dir is the working directory the operator set for the project on that host (start_session with just project starts there); with dir_from: \"recent\" none is set and dir is only where its most recent session ran — pass it as cwd yourself if it fits. " +
			"has_brief says the operator keeps a note that start_session appends for this project.",
		"inputSchema": schema(map[string]any{}),
		"annotations": readOnlyHint,
	},
	{
		"name":        "list_sessions",
		"description": "Sessions, newest first. Filter by project, by text (title, path, repo, #N), to running ones, to ones that need attention, or to the grid (in tile order).",
		"inputSchema": schema(map[string]any{
			"project":          map[string]any{"type": "string", "description": "only sessions in this project"},
			"query":            map[string]any{"type": "string", "description": "case-insensitive text to match in title / cwd / repo / branch / group / #N"},
			"running_only":     map[string]any{"type": "boolean", "description": "only sessions whose claude is running (active or idle)"},
			"attention_only":   map[string]any{"type": "boolean", "description": "only sessions that need the operator or finished unseen"},
			"grid_only":        map[string]any{"type": "boolean", "description": "only sessions on the grid, in tile order"},
			"include_archived": map[string]any{"type": "boolean", "description": "also search archived sessions"},
			"limit":            map[string]any{"type": "integer", "description": "max rows (default 30, max 200)"},
		}),
		"annotations": readOnlyHint,
	},
	{
		"name":        "get_session",
		"description": "One session's details plus its recent conversation (user prompts, Claude's replies, tool calls) and any pending approvals. brief is what it was asked when ccdash started it (kept by ccdash).",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"session":  map[string]any{"type": "string", "description": `"#N", N, or the session id`},
				"messages": map[string]any{"type": "integer", "description": "how many recent transcript entries (default 30, max 200)"},
			},
			"required":             []string{"session"},
			"additionalProperties": false,
		},
		"annotations": readOnlyHint,
	},
	{
		"name": "my_sessions",
		"description": "Your children — the sessions the calling session started with start_session or took over with adopt_session — on every reachable host, in one call. Grouped in this order: " +
			"needs_operator (a pending approval, a question, a declared answer / action wait, or a new spawn stuck on a dialog), working (mid-turn, or waiting on something in the background; also spawns still starting), " +
			"reported (finished a turn that the operator hasn't looked at yet, or that ended since your previous my_sessions call — you are being shown it for the first time), finished (the rest; the 20 most recent). " +
			"Each row: ref, title, project, host, status, declared_status + declared_note, last_reply (the first 300 characters of its latest reply), url, peer (the name to give Claude Code's SendMessage; only for running sessions on this machine), " +
			"reach (how to send it a message: \"SendMessage:<peer>\" for a session running on this machine, else \"tell_session\"), " +
			"age (since it last did anything), children (how many sessions it started itself). since_last: true returns only the rows that changed since your previous my_sessions call (unchanged = how many were left out). " +
			"Always the caller's own children: it takes no session argument. Archived children are not listed.",
		"inputSchema": schema(map[string]any{
			"since_last": map[string]any{"type": "boolean", "description": "only children that changed since this session's previous my_sessions call"},
		}),
		// It moves only the caller's own "last asked" bookmark.
		"annotations": map[string]any{"readOnlyHint": true, "idempotentHint": false},
	},
}

// Host arguments (see hosts.go). The tools that read lists cover every
// reachable host by default; the ones that act on one host default to this
// machine; the ones that take sessions use host only for a bare "#N".
var (
	hostAll     = map[string]any{"type": "string", "description": `only this host (a name from list_hosts); default = every host this machine can reach`}
	hostHere    = map[string]any{"type": "string", "description": `the host (a name from list_hosts) to act on; default = this machine`}
	hostSession = map[string]any{"type": "string", "description": `the host of a bare "#N" (a name or letter from list_hosts); default = this machine. Refs like "B22" already name their host`}
)

func init() {
	add := func(ts []map[string]any, prop map[string]any, names ...string) {
		for _, t := range ts {
			for _, n := range names {
				if t["name"] == n {
					t["inputSchema"].(map[string]any)["properties"].(map[string]any)["host"] = prop
				}
			}
		}
	}
	add(readTools, hostAll, "overview", "list_projects", "list_sessions")
	add(readTools, hostSession, "get_session")
	add(writeTools, hostHere, "start_session", "schedule_restart", "update_ccdash", "rename_project", "order_projects", "set_project_color", "archive_finished")
	add(writeTools, hostSession, "adopt_session", "release_session", "tell_session", "stop_session", "resume_session", "set_project", "set_title", "set_later", "set_grid", "set_pinned", "set_color", "mark_seen", "set_archived")
}

func (s *Server) call(ctx context.Context, name string, raw json.RawMessage) (string, error) {
	s.tryJoin()
	if s.sender != "" && !senderOffers(name) {
		return "", fmt.Errorf("%s is not available: ccdash mcp runs as the outside sender %s", name, s.sender)
	}
	if s.codex && !codexOffers(name) {
		return "", fmt.Errorf("%s is not available to a Codex session", name)
	}
	if v, ok, err := s.callTask(ctx, name, raw); ok {
		if err != nil {
			return "", err
		}
		b, err := json.MarshalIndent(v, "", " ")
		return string(b), err
	}
	var args struct {
		Project         string   `json:"project"`
		NewProject      bool     `json:"new_project"`
		Query           string   `json:"query"`
		RunningOnly     bool     `json:"running_only"`
		AttentionOnly   bool     `json:"attention_only"`
		GridOnly        bool     `json:"grid_only"`
		IncludeArchived bool     `json:"include_archived"`
		Limit           int      `json:"limit"`
		Session         string   `json:"session"`
		Messages        int      `json:"messages"`
		Sessions        []string `json:"sessions"`
		From            string   `json:"from"`
		To              string   `json:"to"`
		Color           string   `json:"color"`
		Title           *string  `json:"title"`
		Projects        []string `json:"projects"`
		Archived        *bool    `json:"archived"`
		Later           *bool    `json:"later"`
		Grid            *bool    `json:"grid"`
		Pinned          *bool    `json:"pinned"`
		IdleHours       float64  `json:"idle_hours"`
		IncludeUnread   bool     `json:"include_unread"`
		DryRun          bool     `json:"dry_run"`
		Cwd             string   `json:"cwd"`
		Prompt          string   `json:"prompt"`
		PermissionMode  string   `json:"permission_mode"`
		Status          string   `json:"status"`
		Note            string   `json:"note"`
		Force           bool     `json:"force"`
		Cancel          bool     `json:"cancel"`
		Channel         string   `json:"channel"`
		Check           bool     `json:"check"`
		Host            string   `json:"host"`
		TimeoutMinutes  int      `json:"timeout_minutes"`
		SinceLast       bool     `json:"since_last"`
		ChildrenOnly    bool     `json:"children_only"`
		Model           string   `json:"model"`
		Effort          string   `json:"effort"`
		Agent           string   `json:"agent"`
		Plain           bool     `json:"plain"`
		Direct          bool     `json:"direct"`
		ReportBack      bool     `json:"report_back"`
		Workdir         string   `json:"workdir"`
		InPlace         string   `json:"in_place"`
		Text            string   `json:"text"`
		Path            string   `json:"path"`
		Line            int      `json:"line"`
		Heading         string   `json:"heading"`
		Target          string   `json:"target"`
		View            string   `json:"view"`
		Name            string   `json:"name"`
		AddProjects     []string `json:"add_projects"`
		RemoveProjects  []string `json:"remove_projects"`
		Rest            *bool    `json:"rest"`
	}
	if len(raw) > 0 && string(raw) != "null" {
		if err := unmarshalArgs(raw, &args); err != nil {
			return "", fmt.Errorf("bad arguments: %w", err)
		}
	}
	if s.codex {
		// The schema says so; a model may still try.
		if name == "set_status" {
			args.Session = ""
		}
	}
	var v any
	var err error
	if s.readOnly {
		for _, t := range writeTools {
			if t["name"] == name {
				return "", fmt.Errorf("%s is not available: ccdash mcp runs with --read-only", name)
			}
		}
	}
	if name == "start_session" || name == "set_project" {
		if args.Project, err = s.pickProject(ctx, args.Project, args.NewProject); err != nil {
			return "", err
		}
	}
	switch name {
	case "set_status":
		v, err = s.setStatus(ctx, args.Status, args.Note, args.Session)
	case "open_file":
		v, err = s.openFile(ctx, store.FileViewRequest{Path: args.Path, Line: args.Line, Heading: args.Heading, Target: args.Target})
	case "start_session":
		if args.ReportBack && strings.TrimSpace(args.Prompt) != "" {
			args.Prompt = strings.TrimRight(args.Prompt, "\n\t ") + reportBackNote
		}
		v, err = s.startSession(ctx, args.Host, args.Cwd, args.Project, args.Prompt, args.PermissionMode, args.Model, args.Effort, args.Agent, args.Workdir, args.InPlace, args.Plain, args.Direct)
	case "stop_session":
		v, err = s.stopSession(ctx, args.Session, args.Host, args.Force)
	case "resume_session":
		v, err = s.resumeSession(ctx, args.Session, args.Host, args.Prompt, args.PermissionMode)
	case "schedule_restart":
		v, err = s.scheduleRestart(ctx, args.Host, args.Cancel, args.TimeoutMinutes)
	case "update_ccdash":
		v, err = s.updateCcdash(ctx, args.Host, args.Channel, args.Check)
	case "set_project":
		v, err = s.setProject(ctx, args.Sessions, args.Host, args.Project)
	case "rename_project":
		v, err = s.renameProject(ctx, args.Host, args.From, args.To)
	case "order_projects":
		v, err = s.orderProjects(ctx, args.Host, args.Projects)
	case "set_project_color":
		v, err = s.setProjectColor(ctx, args.Host, args.Project, args.Color)
	case "set_title":
		if args.Title == nil {
			return "", fmt.Errorf("title is required")
		}
		v, err = s.setTitle(ctx, args.Session, args.Host, *args.Title)
	case "set_later":
		v, err = s.setFlag(ctx, args.Sessions, args.Host, "later", "watch_later", args.Later, func(st store.Store) func(context.Context, string, bool) error { return st.SetLater })
	case "set_grid":
		v, err = s.setFlag(ctx, args.Sessions, args.Host, "grid", "on_grid", args.Grid, func(st store.Store) func(context.Context, string, bool) error { return st.SetGrid })
	case "set_pinned":
		v, err = s.setFlag(ctx, args.Sessions, args.Host, "pinned", "pinned", args.Pinned, func(st store.Store) func(context.Context, string, bool) error { return st.SetFavorite })
	case "set_color":
		v, err = s.setColor(ctx, args.Sessions, args.Host, args.Color)
	case "mark_seen":
		v, err = s.markSeen(ctx, args.Sessions, args.Host)
	case "set_archived":
		if args.Archived == nil {
			return "", fmt.Errorf("archived is required")
		}
		v, err = s.setArchived(ctx, args.Sessions, args.Host, *args.Archived)
	case "archive_finished":
		v, err = s.archiveFinished(ctx, args.Sessions, args.Host, args.Project, args.IdleHours, args.IncludeUnread, args.DryRun, args.ChildrenOnly)
	case "adopt_session":
		v, err = s.adoptSession(ctx, args.Session, args.From, args.Host)
	case "release_session":
		v, err = s.releaseSession(ctx, args.Session, args.Host)
	case "tell_session":
		v, err = s.tellSession(ctx, args.Session, args.Host, args.Text)
	case "my_sessions":
		// Never someone else's children: the caller is not an argument.
		if args.Session != "" || args.Host != "" {
			return "", fmt.Errorf("my_sessions takes no session or host: it always lists the calling session's own children, on every reachable host")
		}
		v, err = s.mySessions(ctx, args.SinceLast)
	case "overview":
		v, err = s.overview(ctx, args.Host, args.View)
	case "list_views":
		v, err = s.listViews(ctx)
	case "set_view":
		v, err = s.setView(ctx, viewEdit{args.View, args.Name, args.Color, args.AddProjects, args.RemoveProjects, args.Rest})
	case "remove_view":
		v, err = s.removeView(ctx, args.View)
	case "list_hosts":
		v, err = s.listHosts(ctx)
	case "list_projects":
		v, err = s.listProjects(ctx, args.Host, args.View)
	case "list_sessions":
		v, err = s.listSessions(ctx, args.Host, args.View, args.Project, args.Query, args.RunningOnly, args.AttentionOnly, args.GridOnly, args.IncludeArchived, args.Limit)
	case "get_session":
		v, err = s.getSession(ctx, args.Session, args.Host, args.Messages)
	default:
		return "", fmt.Errorf("unknown tool %q", name)
	}
	if err != nil {
		if strings.Contains(err.Error(), "not available through the hub") && !strings.Contains(err.Error(), "update ccdash there") {
			err = fmt.Errorf("%w (the other host's ccdash is probably older than this tool — update ccdash there)", err)
		}
		return "", err
	}
	b, err := json.MarshalIndent(v, "", " ")
	return string(b), err
}

// sessionRow is the compact view of a session the tools return.
type sessionRow struct {
	Ref        string   `json:"ref,omitempty"`
	Agent      string   `json:"agent,omitempty"`       // "codex"; empty = Claude Code
	Host       string   `json:"host,omitempty"`        // the hub device name of its collector (multi-host)
	HostLetter string   `json:"host_letter,omitempty"` // the hub's letter for that host (its sessions are <letter>N)
	Title      string   `json:"title"`
	Project    string   `json:"project,omitempty"`
	Group      string   `json:"group,omitempty"`
	Status     string   `json:"status"`
	Attention  string   `json:"attention,omitempty"`
	Reason     string   `json:"attention_reason,omitempty"`
	Pending    int      `json:"pending_approvals,omitempty"`
	Cwd        string   `json:"cwd"`
	Branch     string   `json:"branch,omitempty"`
	Account    string   `json:"account,omitempty"`
	LastSeen   string   `json:"last_seen"`
	Ago        string   `json:"last_seen_ago"`
	Pinned     bool     `json:"pinned,omitempty"`
	New        bool     `json:"new_since_seen,omitempty"` // progress since the operator last looked
	Later      bool     `json:"watch_later,omitempty"`
	Grid       bool     `json:"on_grid,omitempty"`         // on the grid shared by the TUI (V) and the portal
	Wait       string   `json:"declared_status,omitempty"` // what the session said it hands back (set_status)
	WaitNote   string   `json:"declared_note,omitempty"`
	Archived   bool     `json:"archived,omitempty"`
	SessionID  string   `json:"session_id"`
	URL        string   `json:"url,omitempty"`   // the session's chat in the hub portal
	Tasks      []string `json:"tasks,omitempty"` // open tasks this session worked on, as refs ("B#11"), on any host
	// Peer is the name Claude Code's SendMessage reaches the session by:
	// running sessions on this machine only (read live, see peers).
	Peer string `json:"peer,omitempty"`
	// Parent is the session id of the session that started or adopted it.
	Parent string `json:"parent,omitempty"`
	// Role: "orchestrator" / "project-orchestrator" (of its project).
	Role string `json:"role,omitempty"`
}

func (s *Server) row(l located) sessionRow {
	x := l.x
	r := sessionRow{
		Ref: l.x.Ref(), Host: l.h.name, Title: x.DisplayTitle(), Project: x.Project, Group: groupOf(x),
		Status: string(x.Status), Attention: x.Attention, Reason: x.AttentionReason, Pending: x.PendingCount,
		Cwd: x.Cwd, Branch: x.Branch, Pinned: x.Favorite, New: x.Unseen, Later: x.Later, Grid: x.Grid, Wait: x.Wait, WaitNote: x.WaitNote, Archived: x.Archived, SessionID: x.SessionID,
		Parent: x.Parent, Role: x.Role, Agent: x.Agent,
	}
	if r.Ref != "" {
		r.Ref = l.ref()
	}
	if x.HostLetter == "" && l.h.letter != "" {
		r.HostLetter = l.h.letter
	} else {
		r.HostLetter = x.HostLetter
	}
	if s.hubURL != "" {
		r.URL = s.hubURL + "/s/" + url.PathEscape(x.SessionID)
	}
	if x.Account != "default" {
		r.Account = x.Account
	}
	if !x.LastSeen.IsZero() {
		r.LastSeen = x.LastSeen.Local().Format(time.RFC3339)
		r.Ago = ago(s.now().Sub(x.LastSeen))
	}
	if r.Title == "" {
		r.Title = "(no prompt yet)"
	}
	return r
}

// groupOf mirrors the TUI's tab grouping.
func groupOf(x model.Session) string {
	if x.UserGroup != "" {
		return x.UserGroup
	}
	if x.BaseDir != "" {
		return filepath.Base(x.BaseDir)
	}
	if x.Repo != "" {
		return x.Repo
	}
	if x.Cwd == "" {
		return ""
	}
	parts := strings.Split(strings.TrimRight(x.Cwd, "/"), "/")
	return parts[len(parts)-1]
}

func running(x model.Session) bool {
	return x.Status == model.StatusActive || x.Status == model.StatusIdle
}

func ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

// noteHosts adds what a cross-host read couldn't cover to out.
func noteHosts(out map[string]any, offline []string, errs map[string]string) {
	if len(offline) > 0 {
		out["offline_hosts"] = offline
	}
	if len(errs) > 0 {
		out["unreachable_hosts"] = errs
	}
}

func (s *Server) overview(ctx context.Context, hostArg, view string) (any, error) {
	hs, offline, err := s.hostsFor(ctx, hostArg)
	if err != nil {
		return nil, err
	}
	ls, errs, err := s.sessionsOn(ctx, hs, false)
	if err != nil {
		return nil, err
	}
	if ls, err = s.inView(ctx, view, ls); err != nil {
		return nil, err
	}
	var needs, unseen []sessionRow
	byProject := map[string][]sessionRow{}
	total, run := len(ls), 0
	for _, l := range ls {
		switch l.x.Attention {
		case model.AttentionNeedsYou:
			needs = append(needs, s.row(l))
		case model.AttentionDone:
			unseen = append(unseen, s.row(l))
		}
		if running(l.x) {
			run++
			byProject[l.x.Project] = append(byProject[l.x.Project], s.row(l))
		}
	}
	out := map[string]any{
		"sessions_in_list":        total,
		"running":                 run,
		"needs_you":               needs,
		"finished_unseen":         unseen,
		"running_by_project":      byProject,
		"running_by_project_note": `the "" key holds running sessions that are in no project`,
	}
	if len(hs) > 1 {
		out["hosts"] = hostNames(hs)
		out["running_by_project_note"] = `the "" key holds running sessions that are in no project; projects belong to one host each (rows carry host)`
	}
	noteHosts(out, offline, errs)
	var waiting []map[string]any
	restarts := map[string]any{}
	logins := map[string]any{}
	usage := map[string]any{}
	for _, h := range hs {
		if ws, err := h.st.WaitingSpawns(ctx); err == nil {
			for _, w := range ws {
				row := map[string]any{"key": w.Key, "cwd": w.Cwd, "prompt": w.Prompt}
				if h.name != "" {
					row["host"] = h.name
				}
				waiting = append(waiting, row)
			}
		}
		if rs, err := h.st.RestartStatus(ctx); err == nil && rs.Pending {
			restarts[hostLabel(h)] = s.restartView(h, rs)
		}
		if ls, err := h.st.LoginStatus(ctx); err == nil && ls.Expired {
			logins[hostLabel(h)] = s.loginView(h, ls)
		}
		if u, err := h.st.UsageSummary(ctx, 1); err == nil {
			usage[hostLabel(h)] = map[string]any{
				"usd_at_api_list_price": fmt.Sprintf("%.2f", u.Today.Cost),
				"input_tokens":          u.Today.Input,
				"output_tokens":         u.Today.Output,
			}
		}
	}
	if len(waiting) > 0 {
		out["new_sessions_waiting"] = waiting
		out["new_sessions_waiting_note"] = "claudes started by ccdash that stopped at a dialog (e.g. Claude Code's folder-trust question) before they have a session; the operator answers it in ccdash (TUI row / portal 起動中)"
	}
	if len(logins) > 0 {
		out["login_expired"] = logins
		out["login_expired_note"] = "Claude Code's login stopped working on these hosts (keyed by host), so their sessions can't go on; the operator logs in again from ccdash (the portal's banner → ログインし直す) — you can't, so tell them"
	}
	// One host keeps the single-host shape.
	if len(hs) == 1 {
		for _, v := range restarts {
			out["restart_pending"] = v
		}
		for _, v := range usage {
			out["today_usage_estimate"] = v
		}
	} else {
		if len(restarts) > 0 {
			out["restart_pending"] = restarts
		}
		if len(usage) > 0 {
			out["today_usage_estimate_by_host"] = usage
		}
	}
	return out, nil
}

func hostNames(hs []host) []string {
	out := make([]string, len(hs))
	for i, h := range hs {
		out[i] = hostLabel(h)
		if h.self {
			out[i] += " (this machine)"
		}
	}
	return out
}

type projectRow struct {
	Name     string `json:"name"`
	Host     string `json:"host,omitempty"`
	Color    string `json:"color,omitempty"`
	Sessions int    `json:"sessions"`
	Running  int    `json:"running"`
	NeedsYou int    `json:"needs_you"`
	Latest   string `json:"latest_activity,omitempty"`
	// Dir is the project's working directory on that host: the one the
	// operator set (start_session then needs no cwd), else — DirFrom
	// "recent" — where its most recent session ran, as a hint only.
	Dir     string `json:"dir,omitempty"`
	DirFrom string `json:"dir_from,omitempty"`
	// HasBrief: the operator keeps a note start_session appends for it.
	HasBrief bool `json:"has_brief"`
	// Orchestrator is the project's own orchestrator on that host: hand
	// it the project's requests (reach says how).
	Orchestrator *orchRef `json:"orchestrator,omitempty"`
	orchID       string
	latest       time.Time
	recent       string // the collector's recent_dir (archived sessions count)
	sessCwd      string // the newest listed session's cwd, for an older collector
}

func (s *Server) listProjects(ctx context.Context, hostArg, view string) (any, error) {
	hs, offline, err := s.hostsFor(ctx, hostArg)
	if err != nil {
		return nil, err
	}
	f, err := s.viewFilter(ctx, view, nil)
	if err != nil {
		return nil, err
	}
	var out []projectRow
	errs := map[string]string{}
	for _, h := range hs {
		rows, err := s.projectsOn(ctx, h)
		if err != nil {
			if len(hs) == 1 {
				return nil, h.explain(err)
			}
			errs[hostLabel(h)] = h.explain(err).Error()
			continue
		}
		for _, r := range rows {
			if f.project(r.Name) {
				out = append(out, r)
			}
		}
	}
	if out == nil {
		out = []projectRow{}
	}
	res := map[string]any{"projects": out}
	noteHosts(res, offline, errs)
	return res, nil
}

func (s *Server) projectsOn(ctx context.Context, h host) ([]projectRow, error) {
	ps, err := h.st.ListProjects(ctx)
	if err != nil {
		return nil, err
	}
	ss, err := h.st.ListSessions(ctx, false)
	if err != nil {
		return nil, err
	}
	rows := map[string]*projectRow{}
	var order []string
	for _, p := range ps {
		rows[p.Name] = &projectRow{Name: p.Name, Host: h.name, Color: model.ProjectColorOf(p.Name, p.Color),
			Dir: p.Dir, HasBrief: strings.TrimSpace(p.Brief) != "", recent: p.RecentDir}
		order = append(order, p.Name)
	}
	peers := s.peers(ctx)
	for _, x := range ss {
		if x.Project == "" {
			continue
		}
		r := rows[x.Project]
		if r == nil {
			r = &projectRow{Name: x.Project, Host: h.name, Color: model.ProjectColorOf(x.Project, x.ProjectColor)}
			rows[x.Project] = r
			order = append(order, x.Project)
		}
		r.Sessions++
		if running(x) {
			r.Running++
		}
		if x.Attention == model.AttentionNeedsYou {
			r.NeedsYou++
		}
		if x.LastSeen.After(r.latest) {
			r.latest = x.LastSeen
			r.sessCwd = x.Cwd
		}
		// The row says who (an older collector lists no orchestrator on
		// the project; the session's role says the same).
		if x.Role == model.RoleProjectOrchestrator && (r.orchID == x.SessionID || r.orchID == "" && r.Orchestrator == nil) {
			r.Orchestrator = s.orchRefOf(located{x, h}, peers)
			r.Orchestrator.Project = ""
		}
	}
	out := make([]projectRow, 0, len(order))
	for _, n := range order {
		r := rows[n]
		if !r.latest.IsZero() {
			r.Latest = r.latest.Local().Format(time.RFC3339) + " (" + ago(s.now().Sub(r.latest)) + ")"
		}
		if r.Dir == "" {
			if r.recent == "" {
				r.recent = r.sessCwd
			}
			if r.recent != "" {
				r.Dir, r.DirFrom = r.recent, "recent"
			}
		}
		out = append(out, *r)
	}
	return out, nil
}

func (s *Server) listSessions(ctx context.Context, hostArg, view, project, query string, runningOnly, attentionOnly, gridOnly, archived bool, limit int) (any, error) {
	hs, offline, err := s.hostsFor(ctx, hostArg)
	if err != nil {
		return nil, err
	}
	ls, errs, err := s.sessionsOn(ctx, hs, archived)
	if err != nil {
		return nil, err
	}
	if ls, err = s.inView(ctx, view, ls); err != nil {
		return nil, err
	}
	sort.SliceStable(ls, func(i, j int) bool { return ls[i].x.LastSeen.After(ls[j].x.LastSeen) })
	if gridOnly { // tile order, as the TUI and the portal lay them out
		sort.SliceStable(ls, func(i, j int) bool { return ls[i].x.GridAt.Before(ls[j].x.GridAt) })
	}
	if limit <= 0 {
		limit = 30
	}
	limit = min(limit, 200)
	q := strings.ToLower(strings.TrimSpace(query))
	var out []sessionRow
	matched := 0
	byTask := s.tasksBySession(ctx)
	peers := s.peers(ctx)
	for _, l := range ls {
		x := l.x
		if project != "" && x.Project != project ||
			runningOnly && !running(x) ||
			attentionOnly && x.Attention == "" ||
			gridOnly && !x.Grid ||
			q != "" && !matches(l, q) {
			continue
		}
		matched++
		if len(out) < limit {
			r := s.row(l)
			r.Tasks = byTask[x.SessionID]
			r.Peer = peerOf(peers, l)
			out = append(out, r)
		}
	}
	res := map[string]any{"matched": matched, "sessions": out}
	if len(hs) > 1 {
		res["hosts"] = hostNames(hs)
	}
	noteHosts(res, offline, errs)
	return res, nil
}

func matches(l located, q string) bool {
	x := l.x
	if ref := l.ref(); ref != "" && (q == strings.ToLower(ref) || model.MatchesRef(q, x.HostLetter, x.Num)) {
		return true
	}
	for _, f := range []string{x.DisplayTitle(), x.Project, x.UserGroup, x.Repo, x.Cwd, x.Branch, x.SessionID, l.h.name} {
		if f != "" && strings.Contains(strings.ToLower(f), q) {
			return true
		}
	}
	return false
}

// findSession resolves "#N", "N" or a session id (archived ones too) on
// this machine's collector — for the tools that only work here
// (set_status). The others use locate (hosts.go).
func (s *Server) findSession(ctx context.Context, ref string) (model.Session, error) {
	ref = strings.TrimSpace(ref)
	if l, n, ok := letterRef(ref); ok && strings.EqualFold(l, s.selfLetter()) {
		ref = n
	}
	for _, archived := range []bool{false, true} {
		ss, err := s.st.ListSessions(ctx, archived)
		if err != nil {
			return model.Session{}, err
		}
		if x, ok := findIn(ss, ref); ok {
			return x, nil
		}
	}
	return model.Session{}, fmt.Errorf("no session %q (use #N or a session id; list_sessions shows them)", ref)
}

type entry struct {
	At   string `json:"at,omitempty"`
	Kind string `json:"kind"`
	Text string `json:"text"`
}

func (s *Server) getSession(ctx context.Context, ref, hostArg string, n int) (any, error) {
	if ref == "" {
		return nil, fmt.Errorf("session is required")
	}
	l, err := s.locate(ctx, ref, hostArg)
	if err != nil {
		return nil, err
	}
	x, st := l.x, l.h.st
	if n <= 0 {
		n = 30
	}
	n = min(n, 200)
	row := s.row(l)
	row.Tasks = s.tasksBySession(ctx)[x.SessionID]
	if l.h.self && running(x) {
		row.Peer = peerOf(s.peers(ctx), l)
	}
	out := map[string]any{"session": row}
	briefInto(ctx, st, x.SessionID, out)
	if aps, err := st.ListPendingApprovals(ctx); err == nil {
		var mine []map[string]any
		for _, a := range aps {
			if a.SessionID == x.SessionID {
				mine = append(mine, map[string]any{"tool": a.Tool, "input": clip(string(a.ToolInput), 400), "since": a.Timestamp.Local().Format(time.RFC3339)})
			}
		}
		if len(mine) > 0 {
			out["pending_approvals"] = mine
		}
	}
	if x.TranscriptPath == "" {
		out["transcript"] = "no transcript recorded yet"
		return out, nil
	}
	tail, err := st.TranscriptTail(ctx, x, 512<<10)
	if err != nil {
		out["transcript_error"] = err.Error()
		return out, nil
	}
	var es []entry
	for _, m := range tail.Messages {
		e := entry{Kind: string(m.Kind)}
		if !m.Timestamp.IsZero() {
			e.At = m.Timestamp.Local().Format("01-02 15:04")
		}
		switch m.Kind {
		case transcript.KindUser, transcript.KindAssistant:
			e.Text = clip(m.Text, 2000)
		case transcript.KindToolUse:
			e.Text = m.Tool + " " + clip(m.ToolInput, 300)
		case transcript.KindToolResult:
			if !m.IsError {
				continue // results are bulky; the call line says what ran
			}
			e.Kind = "tool_error"
			e.Text = clip(m.Text, 300)
		default:
			continue // thinking / system
		}
		if strings.TrimSpace(e.Text) == "" {
			continue
		}
		es = append(es, e)
	}
	if len(es) > n {
		es = es[len(es)-n:]
	}
	out["recent"] = es
	return out, nil
}

func clip(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n]) + "…"
}

func refsOf(ss []model.Session) []string {
	out := make([]string, len(ss))
	for i, x := range ss {
		out[i] = x.Ref()
		if out[i] == "" {
			out[i] = x.SessionID
		}
	}
	return out
}

func (s *Server) setProject(ctx context.Context, refs []string, hostArg, project string) (any, error) {
	project = strings.TrimSpace(project)
	ls, err := s.locateAll(ctx, refs, hostArg)
	if err != nil {
		return nil, err
	}
	for _, l := range ls {
		if err := l.h.st.SetProject(ctx, l.x.SessionID, project); err != nil {
			return nil, err
		}
	}
	if project == "" {
		return map[string]any{"removed_from_project": refsOfLoc(ls)}, nil
	}
	return map[string]any{"project": project, "sessions": refsOfLoc(ls)}, nil
}

func (s *Server) renameProject(ctx context.Context, hostArg, from, to string) (any, error) {
	from, to = strings.TrimSpace(from), strings.TrimSpace(to)
	if from == "" || to == "" {
		return nil, fmt.Errorf("from and to are required")
	}
	h, err := s.hostNamed(ctx, hostArg)
	if err != nil {
		return nil, err
	}
	ps, err := h.st.ListProjects(ctx)
	if err != nil {
		return nil, err
	}
	found, merge := false, false
	for _, p := range ps {
		found = found || p.Name == from
		merge = merge || p.Name == to && to != from
	}
	if !found {
		return nil, fmt.Errorf("no project %q on %s (list_projects shows them)", from, hostLabel(h))
	}
	if err := h.st.RenameProject(ctx, from, to); err != nil {
		return nil, err
	}
	out := map[string]any{"renamed": from, "to": to}
	if merge {
		out = map[string]any{"merged": from, "into": to}
	}
	if h.name != "" {
		out["host"] = h.name
	}
	return out, nil
}

func (s *Server) setProjectColor(ctx context.Context, hostArg, project, color string) (any, error) {
	project = strings.TrimSpace(project)
	if project == "" {
		return nil, fmt.Errorf("project is required")
	}
	if color != "random" && !model.ValidColor(color) {
		return nil, fmt.Errorf(`color must be "#rrggbb" or "random"`)
	}
	h, err := s.hostNamed(ctx, hostArg)
	if err != nil {
		return nil, err
	}
	if err := h.st.SetProjectColor(ctx, project, color); err != nil {
		return nil, err
	}
	out := map[string]any{"project": project, "color": color}
	if h.name != "" {
		out["host"] = h.name
	}
	return out, nil
}

func (s *Server) orderProjects(ctx context.Context, hostArg string, names []string) (any, error) {
	if len(names) == 0 {
		return nil, fmt.Errorf("projects is required")
	}
	h, err := s.hostNamed(ctx, hostArg)
	if err != nil {
		return nil, err
	}
	if err := h.st.SetProjectOrder(ctx, names); err != nil {
		return nil, err
	}
	rows, err := s.projectsOn(ctx, h)
	if err != nil {
		return nil, err
	}
	return map[string]any{"projects": rows}, nil
}

func (s *Server) setTitle(ctx context.Context, ref, hostArg, title string) (any, error) {
	l, err := s.locate(ctx, ref, hostArg)
	if err != nil {
		return nil, err
	}
	title = strings.TrimSpace(title)
	if err := l.h.st.SetCustomTitle(ctx, l.x.SessionID, title); err != nil {
		return nil, err
	}
	return map[string]any{"session": l.ref(), "title": title}, nil
}

// setFlag applies one boolean store setter to every session in refs; arg
// is the tool argument's name, key the result's.
func (s *Server) setFlag(ctx context.Context, refs []string, hostArg, arg, key string, v *bool, set func(store.Store) func(context.Context, string, bool) error) (any, error) {
	if v == nil {
		return nil, fmt.Errorf("%s is required", arg)
	}
	ls, err := s.locateAll(ctx, refs, hostArg)
	if err != nil {
		return nil, err
	}
	for _, l := range ls {
		if err := set(l.h.st)(ctx, l.x.SessionID, *v); err != nil {
			return nil, err
		}
	}
	return map[string]any{key: *v, "sessions": refsOfLoc(ls)}, nil
}

func (s *Server) setColor(ctx context.Context, refs []string, hostArg, color string) (any, error) {
	color = strings.TrimSpace(color)
	if color != "" && color != "random" && !model.ValidColor(color) {
		return nil, fmt.Errorf(`color must be "#rrggbb", "random" or ""`)
	}
	ls, err := s.locateAll(ctx, refs, hostArg)
	if err != nil {
		return nil, err
	}
	for _, l := range ls {
		if err := l.h.st.SetColor(ctx, l.x.SessionID, color); err != nil {
			return nil, err
		}
	}
	if color == "" {
		color = "automatic"
	}
	return map[string]any{"color": color, "sessions": refsOfLoc(ls)}, nil
}

func (s *Server) markSeen(ctx context.Context, refs []string, hostArg string) (any, error) {
	ls, err := s.locateAll(ctx, refs, hostArg)
	if err != nil {
		return nil, err
	}
	for _, l := range ls {
		if err := l.h.st.MarkSeen(ctx, l.x.SessionID); err != nil {
			return nil, err
		}
	}
	return map[string]any{"seen": refsOfLoc(ls)}, nil
}

func (s *Server) setArchived(ctx context.Context, refs []string, hostArg string, archived bool) (any, error) {
	ls, err := s.locateAll(ctx, refs, hostArg)
	if err != nil {
		return nil, err
	}
	for _, l := range ls {
		if err := l.h.st.SetArchived(ctx, l.x.SessionID, archived); err != nil {
			return nil, err
		}
	}
	return map[string]any{"archived": archived, "sessions": refsOfLoc(ls)}, nil
}

// archiveFinished archives exited sessions (see the tool description);
// running ones are reported as skipped, never stopped. Without sessions it
// covers one host: host, else this machine — or, with childrenOnly, the
// caller's children on every reachable host.
func (s *Server) archiveFinished(ctx context.Context, refs []string, hostArg, project string, idleHours float64, unread, dryRun, childrenOnly bool) (any, error) {
	var ls []located
	var err error
	self := ""
	if childrenOnly {
		if self, err = s.caller("archive_finished with children_only"); err != nil {
			return nil, err
		}
	}
	if len(refs) > 0 {
		ls, err = s.locateAll(ctx, refs, hostArg)
	} else if childrenOnly {
		// Children live wherever they were started.
		var hs []host
		if hs, _, err = s.hostsFor(ctx, hostArg); err == nil {
			ls, _, err = s.sessionsOn(ctx, hs, false)
		}
	} else {
		var h host
		if h, err = s.hostNamed(ctx, hostArg); err == nil {
			ls, _, err = s.sessionsOn(ctx, []host{h}, false)
		}
	}
	if err != nil {
		return nil, err
	}
	project = strings.TrimSpace(project)
	cutoff := s.now().Add(-time.Duration(idleHours * float64(time.Hour)))
	var picked []located
	skipped := map[string][]string{}
	skip := func(why string, l located) { skipped[why] = append(skipped[why], l.ref()) }
	for _, l := range ls {
		x := l.x
		switch {
		case x.Archived, project != "" && x.Project != project, childrenOnly && x.Parent != self:
			continue
		case running(x):
			skip("running", l)
		case x.Favorite:
			skip("pinned", l)
		case x.Later:
			skip("watch_later", l)
		case !unread && (x.Unseen || x.Attention != "" || x.PendingCount > 0):
			skip("unread_or_needs_you", l)
		case idleHours > 0 && x.LastSeen.After(cutoff):
			skip("recent_activity", l)
		default:
			picked = append(picked, l)
		}
	}
	if !dryRun {
		for _, l := range picked {
			if err := l.h.st.SetArchived(ctx, l.x.SessionID, true); err != nil {
				return nil, err
			}
		}
	}
	rows := make([]sessionRow, len(picked))
	for i, l := range picked {
		rows[i] = s.row(l)
	}
	out := map[string]any{"dry_run": dryRun, "archived": len(picked), "sessions": rows}
	if dryRun {
		out["archived_note"] = "nothing archived (dry_run); these would be"
	}
	if len(skipped) > 0 {
		out["skipped"] = skipped
	}
	return out, nil
}

// reportBackNote is what start_session's report_back adds to the prompt.
const reportBackNote = "\n\n終わったら、結果の要点を ccdash の `tell_session`（session: \"parent\"）で依頼元のセッションに送る。手が止まったときも、何で止まったかを同じ方法で送る。"

func (s *Server) startSession(ctx context.Context, hostArg, cwd, project, prompt, mode, model, effort, agent, workdir, inPlace string, plain, direct bool) (any, error) {
	model, effort = strings.TrimSpace(model), strings.TrimSpace(effort)
	if !settings.ValidModel(model) {
		return nil, fmt.Errorf("model must be an alias (fable, opus, sonnet, haiku) or a model id, got %q", model)
	}
	if agent == "claude" {
		agent = ""
	}
	efforts := settings.Efforts
	if agent == agentCodex {
		efforts = codex.Efforts
	}
	if effort != "" && !slices.Contains(efforts, effort) {
		return nil, fmt.Errorf("effort must be one of %s, got %q", strings.Join(efforts, ", "), effort)
	}
	if agent != "" && agent != agentCodex {
		return nil, fmt.Errorf("agent must be claude or codex, got %q", agent)
	}
	cwd, project = strings.TrimSpace(cwd), strings.TrimSpace(project)
	if cwd != "" {
		if !filepath.IsAbs(cwd) {
			return nil, fmt.Errorf("cwd must be an absolute path, got %q", cwd)
		}
		cwd = filepath.Clean(cwd)
	}
	if strings.HasPrefix(strings.TrimSpace(prompt), "-") {
		return nil, fmt.Errorf("prompt must not start with '-'")
	}
	h, err := s.hostNamed(ctx, hostArg)
	if err != nil {
		return nil, err
	}
	if err := s.attachOn(ctx, h, "starting sessions"); err != nil {
		return nil, err
	}
	// The global orchestrator hands a project's work to that project's
	// own orchestrator, when it has a running one (role.go).
	var stoppedOrch *orchRef
	if !direct {
		var routed map[string]any
		if routed, stoppedOrch = s.routeToProject(ctx, project); routed != nil {
			return routed, nil
		}
	}
	if agent != "" {
		// An older collector ignores the field and would start claude.
		info, err := h.st.StartInfo(ctx, project)
		if err != nil || !slices.Contains(info.Agents, agent) {
			return nil, fmt.Errorf("the ccdash collector on %s can't start %s (it isn't set up there, or ccdash is an older version)", hostLabel(h), agent)
		}
	}
	if cwd == "" {
		// The collector fills the directory in (the project's, or what the
		// operator's setup command names). Ask first: one that can't — an
		// older collector included, which would start claude in its own
		// directory — must not get a start with no cwd.
		info, err := h.st.StartInfo(ctx, project)
		switch {
		case err != nil:
			return nil, fmt.Errorf("cwd is required: the ccdash collector on %s can't pick a directory by itself (is it running, and are it and the hub up to date? %v)", hostLabel(h), err)
		case info.Dir == "" && !info.Setup && project == "":
			return nil, fmt.Errorf("cwd is required (an absolute path), unless project names a project that has a working directory — list_projects shows dir")
		case info.Dir == "" && !info.Setup:
			return nil, fmt.Errorf("project %q has no working directory on %s, so cwd is required. list_projects shows where its sessions ran (dir with dir_from: recent); the operator sets the directory in ccdash (the portal's project menu, or `ccdash brief project`)", project, hostLabel(h))
		}
	}
	workdir, inPlace = strings.TrimSpace(workdir), strings.TrimSpace(inPlace)
	if workdir != "" && inPlace != "" {
		return nil, fmt.Errorf("pass workdir (a folder of its own) or in_place (none, and why), not both")
	}
	// The caller becomes the new session's parent (my_sessions).
	parent, parentHost := strings.TrimSpace(s.self()), ""
	if parent != "" {
		parentHost = s.parentHostFor(ctx, h)
	}
	started, err := h.st.StartSession(ctx, store.StartRequest{
		Cwd: cwd, Prompt: prompt, Project: project, PermissionMode: mode, Parent: parent, ParentHost: parentHost,
		Model: model, Effort: effort, Agent: agent, Orchestrated: true, Plain: plain,
		Workdir: workdir, InPlace: inPlace, WorkdirRule: true,
	})
	if err != nil {
		return nil, fmt.Errorf("start session on %s (is its ccdash collector running?): %w", hostLabel(h), err)
	}
	key := started.PtyKey
	if started.Cwd != "" {
		cwd = started.Cwd // the project's directory, or what the setup command chose
	}
	out := map[string]any{
		"started": key,
		"cwd":     cwd,
		"note":    "the session appears in ccdash once claude starts (a few seconds); open it there to drive it",
	}
	if h.name != "" {
		out["host"] = h.name
	}
	switch {
	case started.Base != "":
		out["work_folder_of"] = started.Base
		if workdir == "" {
			out["workdir_note"] = "you gave the job no name, so its folder got one from the prompt. Next time pass workdir, a short name — also when your copy of this tool's definition doesn't list it (a resumed conversation keeps the old one); it is accepted all the same"
		}
	case workdir != "":
		out["workdir_note"] = "no folder was made: the ccdash collector on " + hostLabel(h) + " is an older version (update_ccdash, if the operator wants it); the session runs in cwd itself"
	}
	if started.Home {
		out["home_note"] = "it runs in the home directory, where Claude Code asks the folder-trust question again every time the session is resumed (a ccdash restart included); start such sessions in a folder of their own"
	}
	// Which of the operator's notes went after the prompt.
	notes := started.Notes
	if notes == nil {
		notes = []string{}
	}
	out["notes"] = notes
	if !started.Orchestrated {
		out["notes_note"] = "the ccdash collector on " + hostLabel(h) + " is an older version: it appended no notes and ran no setup command"
	}
	// Name the new session for the caller (ref, url, peer) once claude has
	// registered; a new folder can stop claude at the folder-trust question
	// before it registers anything — say so instead of leaving the caller
	// guessing.
	s.spawnResult(ctx, h, s.awaitSpawn(ctx, h.st, key), out)
	if project != "" {
		out["project"] = project
	}
	s.reportModel(ctx, h, out, agent, model, effort)
	if stoppedOrch != nil {
		out["project_orchestrator"] = stoppedOrch
		out["project_orchestrator_note"] = "the project's own orchestrator is stopped, so the session was started directly; a tell_session to it wakes it, if the operator wants requests to go through it"
	}
	return out, nil
}

// reportModel adds the model / effort a new session was started with to a
// start_session result: the caller's own choice, else this machine's
// default_model / default_effort settings (the collector applies them),
// else a note that claude picked. Another host's settings can't be read
// from here, so its default is only named as such.
func (s *Server) reportModel(ctx context.Context, h host, out map[string]any, agent, model, effort string) {
	var cfg settings.Settings
	known := false
	if h.self {
		if c, err := settings.Load(ctx, s.st); err == nil {
			cfg, known = c, true
		}
	}
	who := "claude"
	if agent != "" {
		who = agent
	}
	put := func(key, asked, def, label string) {
		switch {
		case asked != "":
			out[key] = asked
		case known && def != "":
			out[key] = def
			out[key+"_from"] = "ccdash setting '" + label + "'"
		case known:
			out[key+"_from"] = who + "'s own default (ccdash setting '" + label + "' is empty)"
		default:
			out[key+"_from"] = "that host's ccdash setting '" + label + "', or " + who + "'s own default"
		}
	}
	if agent == agentCodex {
		put("model", model, cfg.DefaultCodexModel, "Default model (Codex)")
		put("effort", effort, cfg.DefaultCodexEffort, "Default effort (Codex)")
		return
	}
	put("model", model, cfg.DefaultModel, "Default model")
	put("effort", effort, cfg.DefaultEffort, "Default effort")
}

// attachOn is the switch that keeps the TUI from spawning claude: it gates
// every tool that starts or stops one. Another host's switch is read from
// its /hub/info (it enforces it on /pty itself as well).
func (s *Server) attachOn(ctx context.Context, h host, what string) error {
	if !h.self {
		on, err := s.fleet.attachOn(ctx, h.id)
		if err != nil {
			return err
		}
		if !on {
			return fmt.Errorf("%s is OFF on host %s (its ccdash settings: Attach)", what, h.name)
		}
		return nil
	}
	cfg, err := settings.Load(ctx, s.st)
	if err != nil {
		return err
	}
	if !cfg.AttachEnabled {
		return fmt.Errorf("%s is OFF in ccdash (settings: Attach)", what)
	}
	return nil
}

// hosted reports whether h's collector runs session id's claude in a PTY.
func (s *Server) hosted(ctx context.Context, h host, id string) (bool, error) {
	keys, err := h.st.HostedSessions(ctx)
	if err != nil {
		return false, fmt.Errorf("ask the collector on %s which sessions it hosts (is it running?): %w", hostLabel(h), err)
	}
	for _, k := range keys {
		if k == id {
			return true, nil
		}
	}
	return false, nil
}

// stopSession ends one hosted claude (see the tool description for what it
// refuses).
func (s *Server) stopSession(ctx context.Context, ref, hostArg string, force bool) (any, error) {
	if strings.TrimSpace(ref) == "" {
		return nil, fmt.Errorf("session is required")
	}
	l, err := s.locate(ctx, ref, hostArg)
	if err != nil {
		return nil, err
	}
	if err := s.attachOn(ctx, l.h, "stopping sessions"); err != nil {
		return nil, err
	}
	x, name := l.x, l.ref()
	if self := s.self(); self != "" && self == x.SessionID {
		return nil, fmt.Errorf("%s is your own session; stopping it would cut off this very turn", name)
	}
	on, err := s.hosted(ctx, l.h, x.SessionID)
	if err != nil {
		return nil, err
	}
	if !on {
		if running(x) {
			return nil, fmt.Errorf("%s runs outside ccdash (started in a terminal, status %s); ccdash can't stop it — the operator has to end it where it runs", name, x.Status)
		}
		return nil, fmt.Errorf("%s is already stopped (status %s); resume_session brings it back", name, x.Status)
	}
	if x.Status == model.StatusActive && !force {
		return nil, fmt.Errorf("%s is working mid-turn; stopping it now loses that work — pass force: true only if the operator wants it stopped anyway", name)
	}
	if err := l.h.st.StopSession(ctx, x.SessionID); err != nil {
		return nil, fmt.Errorf("stop %s: %w", name, err)
	}
	return map[string]any{
		"stopped": name,
		"cwd":     x.Cwd,
		"note":    "claude has exited; the transcript is kept and resume_session brings the session back. ccdash shows it as stopped within ~10 s",
	}, nil
}

// resumeSession runs `claude --resume` for a stopped session under its
// host's collector, keyed by its session id (like the portal's resume and
// the restart path).
func (s *Server) resumeSession(ctx context.Context, ref, hostArg, prompt, mode string) (any, error) {
	if strings.TrimSpace(ref) == "" {
		return nil, fmt.Errorf("session is required")
	}
	if strings.HasPrefix(strings.TrimSpace(prompt), "-") {
		return nil, fmt.Errorf("prompt must not start with '-'")
	}
	l, err := s.locate(ctx, ref, hostArg)
	if err != nil {
		return nil, err
	}
	if err := s.attachOn(ctx, l.h, "starting sessions"); err != nil {
		return nil, err
	}
	x, name := l.x, l.ref()
	on, err := s.hosted(ctx, l.h, x.SessionID)
	if err != nil {
		return nil, err
	}
	if on {
		return nil, fmt.Errorf("%s is already running under ccdash; nothing to resume", name)
	}
	if running(x) {
		// Two claudes on one transcript would interleave it. Right after a
		// stop the row lags until the next discovery pass.
		return nil, fmt.Errorf("%s is still running outside ccdash (status %s); a second claude on the same transcript would garble it. If it was just stopped, wait ~10 s and retry", name, x.Status)
	}
	if x.Cwd == "" {
		return nil, fmt.Errorf("%s has no known directory; claude --resume needs it", name)
	}
	if x.Archived {
		if err := l.h.st.SetArchived(ctx, x.SessionID, false); err != nil {
			return nil, err
		}
	}
	started, err := l.h.st.StartSession(ctx, store.StartRequest{
		SessionID: x.SessionID, ResumeID: x.SessionID, Cwd: x.Cwd, Prompt: prompt, PermissionMode: mode,
	})
	if err != nil {
		return nil, fmt.Errorf("resume %s (is the ccdash collector running?): %w", name, err)
	}
	key := started.PtyKey
	out := map[string]any{
		"resumed": name,
		"pty":     key,
		"cwd":     x.Cwd,
		"note":    "claude --resume is starting; the session shows as running in ccdash within a few seconds",
	}
	if x.Archived {
		out["unarchived"] = true
	}
	return out, nil
}

// restartView is a scheduled restart as the tools report it: each session
// it waits for carries its ref, and its portal url when there is a hub, so
// the operator can go and finish it.
func (s *Server) restartView(h host, rs model.RestartState) map[string]any {
	waiting := make([]map[string]any, len(rs.Waiting))
	for i, b := range rs.Waiting {
		row := map[string]any{
			"session": located{x: model.Session{SessionID: b.SessionID, Num: b.Num}, h: h}.ref(),
			"why":     b.Why,
		}
		if b.Title != "" {
			row["title"] = b.Title
		}
		if s.hubURL != "" {
			row["url"] = s.hubURL + "/s/" + url.PathEscape(b.SessionID)
		}
		waiting[i] = row
	}
	out := map[string]any{
		"pending":         rs.Pending,
		"waiting_for":     waiting,
		"hosted_sessions": rs.Hosted,
	}
	if rs.Pending {
		out["since"] = rs.Since.Format(time.RFC3339)
		out["gives_up_at"] = rs.Deadline.Format(time.RFC3339)
		out["note"] = "the collector restarts once nothing in waiting_for is busy; every hosted session is then stopped and resumed"
	}
	if rs.Last != "" {
		out["last"] = rs.Last
	}
	return out
}

func (s *Server) scheduleRestart(ctx context.Context, hostArg string, cancel bool, minutes int) (any, error) {
	h, err := s.hostNamed(ctx, hostArg)
	if err != nil {
		return nil, err
	}
	withHost := func(m map[string]any) map[string]any {
		if h.name != "" {
			m["host"] = h.name
		}
		return m
	}
	if cancel {
		rs, err := h.st.CancelRestart(ctx)
		if err != nil {
			return nil, fmt.Errorf("cancel the restart on %s (is the ccdash collector running?): %w", hostLabel(h), err)
		}
		return withHost(s.restartView(h, rs)), nil
	}
	if err := s.attachOn(ctx, h, "restarting the collector"); err != nil {
		return nil, err
	}
	if minutes < 0 || minutes > 1440 {
		return nil, fmt.Errorf("timeout_minutes must be 1..1440")
	}
	rs, err := h.st.ScheduleRestart(ctx, "mcp", time.Duration(minutes)*time.Minute)
	if err != nil {
		return nil, fmt.Errorf("schedule the restart on %s (is the ccdash collector running? it must run as `ccdash server` to restart itself): %w", hostLabel(h), err)
	}
	return withHost(s.restartView(h, rs)), nil
}

// updateCcdash: update_ccdash. The collector there does the work (POST
// /api/update: the newest official release of the channel, sha256 checked,
// then an idle restart); through the hub that is a peer's control route and
// the target device still checks its own attach setting.
func (s *Server) updateCcdash(ctx context.Context, hostArg, channel string, check bool) (any, error) {
	h, err := s.hostNamed(ctx, hostArg)
	if err != nil {
		return nil, err
	}
	switch channel {
	case "", "stable", "dev":
	default:
		return nil, fmt.Errorf("channel must be stable or dev")
	}
	view := func(st model.UpdateState) map[string]any {
		m := map[string]any{"current": st.Current, "channel": st.Channel, "available": st.Available}
		for k, v := range map[string]string{"host": h.name, "latest": st.Latest, "installed": st.Installed, "check_err": st.CheckErr} {
			if v != "" {
				m[k] = v
			}
		}
		if st.Running {
			m["running"] = true
		}
		if st.RestartNeeded {
			m["restart_needed"] = true
			m["note"] = "installed, but this collector can't restart itself (it runs under a TUI or ccdash -k): the operator restarts it where it runs"
		}
		if st.Last != nil {
			m["last"] = st.Last
		}
		return m
	}
	if check {
		st, err := h.st.UpdateStatus(ctx)
		if err != nil {
			return nil, fmt.Errorf("read the ccdash version on %s: %w", hostLabel(h), h.explain(err))
		}
		return view(st), nil
	}
	if err := s.attachOn(ctx, h, "updating ccdash"); err != nil {
		return nil, err
	}
	st, err := h.st.StartUpdate(ctx, channel, "mcp")
	if err != nil {
		return nil, fmt.Errorf("start the ccdash update on %s: %w", hostLabel(h), h.explain(err))
	}
	m := view(st)
	m["started"] = true
	m["next"] = "the download runs in the background, then the collector restarts once idle; check with update_ccdash check: true"
	return m, nil
}

// loginView is one host's expired Claude Code login for overview: the
// sessions stopped on it (refs + url). Never a sign-in URL — the state has
// none.
func (s *Server) loginView(h host, ls model.LoginState) map[string]any {
	stopped := make([]map[string]any, len(ls.Sessions))
	for i, x := range ls.Sessions {
		row := map[string]any{"session": located{x: model.Session{SessionID: x.SessionID, Num: x.Num}, h: h}.ref()}
		if x.Title != "" {
			row["title"] = x.Title
		}
		if s.hubURL != "" {
			row["url"] = s.hubURL + "/s/" + url.PathEscape(x.SessionID)
		}
		stopped[i] = row
	}
	out := map[string]any{"stopped_sessions": stopped}
	if !ls.ExpiresAt.IsZero() {
		out["expires_at"] = ls.ExpiresAt.Format(time.RFC3339)
	}
	return out
}
