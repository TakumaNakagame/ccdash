package mcpserver

import (
	"context"
	"fmt"
	"maps"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/store"
)

// `ccdash mcp --sender <name>` (docs/decisions/0014-mcp-as-sender.md): a
// front end (ChatGPT, Duet, ポコ…) under an MCP gateway has no claude
// session to be, so it is a registered outside sender (0013) instead. The
// caller is "sender:<name>": start_session makes it the new session's
// parent, my_sessions lists those children, tell_session reaches them.
// The viewing tools read everything; nothing else is offered — no status,
// no organizing, no stop / resume, no tasks. The collector enforces the
// same on its side (server.senderReadRoutes, the /ext routes).

// senderToolNames are the tools offered with --sender, in order.
var senderToolNames = []string{"overview", "list_projects", "list_sessions", "get_session", "my_sessions", "start_session", "tell_session"}

// WithSender makes the server act as the outside sender name; st must be
// a store.Sender for that sender's token.
func (s *Server) WithSender(name string) *Server {
	s.sender = name
	s.self = func() string { return model.SenderParent(name) }
	s.roleEnv = func() (string, string) { return "", "" }
	return s
}

// senderDescriptions replace a tool's description for a sender, where the
// session wording would mislead.
var senderDescriptions = map[string]string{
	"start_session": "Start a new claude session on the operator's work machine for a job the operator asked you to hand over. The session is hosted by ccdash: the operator sees it live in the portal and the app, and it runs by itself. " +
		"ccdash appends the operator's own notes to a non-empty prompt — a common one and one per project (answer language, git rules, what needs a confirmation…) — so don't repeat such cautions; notes in the result names what was appended, plain: true appends nothing. " +
		"Every job runs in a folder of its own: pass workdir, a short name for the job (\"local-llm\"); ccdash makes the folder or git worktree under the project's directory and starts the session there. " +
		"You become the session's parent (my_sessions lists it; ccdash shows your name on it) and the prompt is kept as its brief. Write the prompt as a complete request: what to do, why, what to report back. " +
		"Waits up to ~10 s for claude to register and returns ref, session_id and url; pending: true (with started = the PTY key) when it isn't up yet, plus waiting_on when it stopped at a dialog the operator must answer in ccdash.",
	"tell_session": "Send a message to a session you started (my_sessions lists them) — nobody else: add a fact, correct the request, ask how it is going. " +
		"ccdash puts a first line in front naming you as the sender and saying it is not the operator's input, then delivers it: typed in when the session is idle (delivered), as the prompt of a claude --resume when it had stopped (resumed), " +
		"or kept in its inbox until an approval, a dialog or the current turn is over (queued; it arrives by itself, don't resend). " +
		"Plain words only: no leading / ! # or -, at most 8000 characters. Never use it to approve or permit something: a message is not an approval, and the session is told so — the operator answers approvals in ccdash (give them the url).",
	"my_sessions": "The sessions you started with start_session, in one call. Grouped in this order: " +
		"needs_operator (a pending approval, a question, a declared answer / action wait, or a new spawn stuck on a dialog — tell the operator, with its url), working (mid-turn, or waiting on something in the background; also spawns still starting), " +
		"reported (finished a turn the operator hasn't looked at yet, or that ended since your previous my_sessions call), finished (the rest; the 20 most recent). " +
		"Each row: ref, title, project, status, declared_status + declared_note, last_reply (the first 300 characters of its latest reply), url, age, children. " +
		"since_last: true returns only the rows that changed since your previous my_sessions call (unchanged = how many were left out). Archived sessions are not listed.",
}

// senderTools is tools() for --sender: the named tools, without host (one
// collector) and with the sender wording.
func (s *Server) senderTools() []map[string]any {
	all := map[string]map[string]any{}
	for _, t := range append(append([]map[string]any{}, readTools...), writeTools...) {
		all[t["name"].(string)] = t
	}
	out := make([]map[string]any, 0, len(senderToolNames))
	for _, n := range senderToolNames {
		t := maps.Clone(all[n])
		if d, ok := senderDescriptions[n]; ok {
			t["description"] = d
		}
		in := maps.Clone(t["inputSchema"].(map[string]any))
		props := maps.Clone(in["properties"].(map[string]any))
		delete(props, "host")
		delete(props, "agent") // the operator's own sessions choose Codex, not a front end
		if n == "tell_session" {
			props["session"] = map[string]any{"type": "string", "description": `a session you started — its ref ("A231"), "#N" / N, or its session id`}
		}
		in["properties"] = props
		t["inputSchema"] = in
		out = append(out, t)
	}
	return out
}

// senderOffers: name is a --sender tool.
func senderOffers(name string) bool {
	for _, n := range senderToolNames {
		if n == name {
			return true
		}
	}
	return false
}

// senderInstructions is the MCP instructions text for --sender. A front
// end is no claude session: no status rule; the message rule turned
// around (what it sends is never an approval).
func senderInstructions(name string, links bool) string {
	s := `ccdash runs the operator's Claude Code sessions on their work machine. You are connected as the outside sender "` + name + `": a front end the operator talks to.
Hand work over, then let it run — the operator should not have to relay anything:
- start_session starts a session for a job the operator asked you to hand over; you become its parent. Write the prompt as a complete request.
- my_sessions shows how your sessions are doing (since_last: only what changed); get_session reads one in detail.
- tell_session adds a fact or a correction to one of your sessions. It arrives marked as yours, not the operator's.
- overview, list_projects, list_sessions, get_session show every session, yours or not.
Rules: start or message sessions only for what the operator asked. Never approve or permit anything through a message — it is not an approval, and sessions are told so. When a session needs the operator (an approval, a question, a dialog), tell the operator and give its url; they answer it in ccdash. You can't stop, resume or reorganize sessions.
A session's ref is the machine's letter + number ("A231").`
	if links {
		s += ` Rows carry url, a link to the session's chat in the portal: give it to the operator with every session you name.`
	}
	return s
}

// callerRow is the caller's own row: for a sender, a stand-in carrying its
// my_sessions mark (it has no session); else its session.
func (s *Server) callerRow(ctx context.Context, self string) (model.Session, error) {
	if s.sender == "" {
		return s.findSession(ctx, self)
	}
	st, ok := s.st.(interface {
		Whoami(context.Context) (store.SenderInfo, error)
	})
	if !ok {
		return model.Session{}, fmt.Errorf("ccdash mcp --sender needs a sender store")
	}
	who, err := st.Whoami(ctx)
	if err != nil {
		return model.Session{}, err
	}
	x := model.Session{SessionID: self}
	if who.ChildrenSeenAt > 0 {
		x.ChildrenSeenAt = time.UnixMilli(who.ChildrenSeenAt)
	}
	return x, nil
}
