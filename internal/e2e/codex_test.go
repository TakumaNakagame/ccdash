package e2e

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// codexRowOf is what the list says about a session beyond the common fields.
func (s *stack) codexRow(id string) (agent, modelName string) {
	var rows []struct {
		SessionID string `json:"session_id"`
		Agent     string `json:"agent"`
		Model     string `json:"model"`
	}
	s.getJSON("/api/sessions", &rows)
	for _, r := range rows {
		if r.SessionID == id {
			return r.Agent, r.Model
		}
	}
	return "", ""
}

func (s *stack) tell(id, from, text string) (state, note string) {
	s.t.Helper()
	var out struct{ State, Note string }
	if err := json.Unmarshal(s.postOK("/api/sessions/"+id+"/message", map[string]any{"text": text, "from_session": from}), &out); err != nil {
		s.t.Fatal(err)
	}
	return out.State, out.Note
}

// C1: a Codex session started from ccdash — its approval answered on the
// card, its conversation readable, a message held back while the approval is
// up and delivered after the turn, and a restart that stays Codex.
func TestFlowCodexSession(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.ccdash("install-hooks", "--codex")
	_, boss := s.idleSession("boss", nil)

	key := s.start(map[string]any{"agent": "codex", "model": "gpt-6.3-astra", "parent": boss, "prompt": "cut it\n@perm ffmpeg -i a b\n@say after the cut"})
	id := s.sessionOfPTY(key)
	if a, _ := s.codexRow(id); a != "codex" {
		t.Errorf("agent = %q", a)
	}
	type approval struct {
		ID        int64          `json:"id"`
		SessionID string         `json:"session_id"`
		ToolInput map[string]any `json:"tool_input"`
	}
	var aps []approval
	eventually(t, 15*time.Second, "the approval", func() bool {
		s.getJSON("/api/approvals", &aps)
		return len(aps) == 1 && aps[0].SessionID == id
	})
	if aps[0].ToolInput["command"] != "ffmpeg -i a b" {
		t.Errorf("approval shows %v", aps[0].ToolInput)
	}
	if state, note := s.tell(id, boss, "go ahead, it is fine"); state != "queued" || !strings.Contains(note, "approval") {
		t.Errorf("a message while the approval is up: %s (%s)", state, note)
	}
	s.postOK("/approvals/"+itoa(aps[0].ID)+"/decide", map[string]any{"behavior": "allow", "keep": true})
	eventually(t, 15*time.Second, "codex goes on after allow", func() bool { return strings.Contains(s.transcriptText(id), `"text":"after the cut"`) })
	if tx := s.transcriptText(id); !strings.Contains(tx, "by allow") {
		t.Errorf("the card's answer didn't decide:\n%s", tx)
	}
	eventually(t, 30*time.Second, "the message, under its header, after the turn", func() bool {
		tx := s.transcriptText(id)
		return strings.Contains(tx, "[ccdash 伝言]") && strings.Contains(tx, "go ahead, it is fine")
	})
	eventually(t, 15*time.Second, "idle, with its model", func() bool {
		r, _ := s.sessionByID(id)
		_, m := s.codexRow(id)
		return r.Status == "idle" && m == "gpt-6.3-astra"
	})

	s.postOK("/pty/"+id+"/restart", nil)
	eventually(t, 15*time.Second, "codex resumed", func() bool {
		return strings.Contains(s.argLog(), `codex ["resume" "--no-daemon"`)
	})
	s.waitPrompt(id)
	s.input(id, map[string]any{"text": "still there?", "submit": true})
	eventually(t, 15*time.Second, "the resumed session answers in the same transcript", func() bool {
		return strings.Contains(s.transcriptText(id), "ok: still there?")
	})
}

// C4: one line typed from a client goes to Codex as a paste, so its Enter
// sends it. Codex took a quick burst of keys and Enter for a paste and kept
// the text in its composer (2026-12-28); fakecodex does the same.
func TestFlowCodexEnter(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.ccdash("install-hooks", "--codex")
	id := s.sessionOfPTY(s.start(map[string]any{"agent": "codex", "prompt": "hi\n@say ready"}))
	s.waitPrompt(id)
	for _, text := range []string{"one line", "B1460への連絡はもうしなくていいよ"} {
		s.input(id, map[string]any{"text": text, "submit": true})
		eventually(t, 15*time.Second, "codex answers "+text, func() bool {
			return strings.Contains(s.transcriptText(id), "ok: "+text)
		})
		s.waitPrompt(id)
	}
	if r, _ := s.sessionByID(id); strings.HasPrefix(r.AttentionReason, "未送信") {
		t.Errorf("flagged as not sent: %q", r.AttentionReason)
	}
}

// waitPrompt waits for Codex's empty prompt on the session's screen.
func (s *stack) waitPrompt(key string) {
	s.t.Helper()
	eventually(s.t, 15*time.Second, "codex's prompt", func() bool {
		_, b := s.do(http.MethodGet, "/pty/"+key+"/text", nil)
		return strings.Contains(string(b), "Ask Codex to do anything")
	})
}

// C2: a dialog ccdash doesn't know. Its Enter would accept, so the message
// must wait however long it takes — and arrive once a person has answered.
func TestFlowCodexUnknownDialog(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.ccdash("install-hooks", "--codex")
	_, boss := s.idleSession("boss", nil)
	id := s.sessionOfPTY(s.start(map[string]any{"agent": "codex", "parent": boss, "prompt": "hi\n@say ready"}))
	// A message that arrives proves the start-up grace is over: from here on
	// nothing but the screen can hold one back.
	s.tell(id, boss, "first word")
	eventually(t, 30*time.Second, "a message at the empty prompt", func() bool { return strings.Contains(s.transcriptText(id), "first word") })
	s.waitPrompt(id)
	s.input(id, map[string]any{"text": "x\n@dialog Delete the originals too?", "submit": true})
	eventually(t, 15*time.Second, "the dialog", func() bool {
		_, b := s.do(http.MethodGet, "/pty/"+id+"/text", nil)
		return strings.Contains(string(b), "Delete the originals")
	})
	// As if the turn's end had been reported while the dialog is up.
	// (Discovery may mark the turn running again in between: try again.)
	state, note := "", ""
	for range 5 {
		s.postOK("/hooks/stop", map[string]any{"session_id": id, "cwd": s.work()})
		if state, note = s.tell(id, boss, "yes please"); !strings.Contains(note, "mid-turn") {
			break
		}
	}
	if state != "queued" || !strings.Contains(note, "isn't an empty prompt") {
		t.Errorf("message onto an unknown dialog: %s (%s)", state, note)
	}
	if strings.Contains(s.transcriptText(id), "dialog accepted") {
		t.Fatal("a message answered the dialog")
	}
	s.input(id, map[string]any{"keys": "\r"}) // the operator
	eventually(t, 40*time.Second, "the message after the operator's answer", func() bool {
		tx := s.transcriptText(id)
		return strings.Contains(tx, "dialog accepted") && strings.Contains(tx, "yes please")
	})
}

// C3: claude hands work to Codex over ccdash mcp, reads its reply, and Codex
// declares its status — but can't read claude's conversation.
func TestFlowCodexFromClaude(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.ccdash("install-hooks", "--codex")
	key, boss := s.idleSession("boss", nil)
	prompt := "pick the cuts\n@mcp get_session {\"session\":\"" + boss + "\"}\n@mcp set_status {\"status\":\"report\",\"note\":\"cuts picked\"}\n@say the cut list"
	s.runTurn(key, boss, mcpCall("start_session", map[string]any{"agent": "codex", "cwd": s.work(), "prompt": prompt, "plain": true, "in_place": "e2e"}))
	var id string
	eventually(t, 20*time.Second, "the codex child", func() bool {
		for _, x := range s.sessions() {
			if x.Parent == boss {
				id = x.SessionID
			}
		}
		return id != ""
	})
	eventually(t, 20*time.Second, "its declared status", func() bool { r, _ := s.sessionByID(id); return r.WaitNote == "cuts picked" })
	if tx := s.transcriptText(id); !strings.Contains(tx, "not available to a Codex session") {
		t.Errorf("get_session from Codex:\n%s", tx)
	}
	tx := s.runTurn(key, boss, mcpCall("get_session", map[string]any{"session": id}))
	if !strings.Contains(tx, "the cut list") || !strings.Contains(tx, `\"agent\": \"codex\"`) {
		t.Errorf("claude can't read Codex's reply:\n%s", tail(tx, 3000))
	}
}
