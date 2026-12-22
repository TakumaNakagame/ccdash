package e2e

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// F1: a session ccdash starts runs its hooks into the collector; the row
// appears with the first prompt as its title, the transcript is readable
// and the session is idle (and unread) once the turn ends.
func TestFlowStartHooksRow(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	key := s.start(map[string]any{"prompt": "hello e2e\n@sleep 1100ms\n@say first reply", "project": "e2e"})
	id := s.sessionOfPTY(key)

	eventually(t, 10*time.Second, "turn ends: idle, unread, in its project", func() bool {
		r, _ := s.sessionByID(id)
		return r.Status == "idle" && r.Unseen && r.Project == "e2e"
	})
	if tx := s.transcriptText(id); !strings.Contains(tx, "first reply") {
		t.Fatalf("transcript lacks the reply:\n%s", tail(tx, 2000))
	}
	// The title comes from the transcript on the discovery tick (~10 s).
	eventually(t, 15*time.Second, "titled by its first prompt", func() bool {
		r, _ := s.sessionByID(id)
		return strings.Contains(r.Title, "hello e2e")
	})
	// Seen clears NEW.
	s.postOK("/api/sessions/"+id+"/seen", map[string]any{})
	eventually(t, 5*time.Second, "seen clears unread", func() bool {
		r, _ := s.sessionByID(id)
		return !r.Unseen
	})
}

// F2: a tool call that asks for permission is held by the collector as a
// pending approval; deciding it through the API lets claude go on.
func TestFlowApprovalRelay(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	key := s.start(map[string]any{"prompt": "run it\n@perm Bash {\"command\":\"rm -rf /tmp/x\",\"description\":\"clean\"}\n@say after tool"})
	id := s.sessionOfPTY(key)

	var apID int64
	eventually(t, 15*time.Second, "approval pending", func() bool {
		var aps []struct {
			ID        int64  `json:"id"`
			SessionID string `json:"session_id"`
			Tool      string `json:"tool"`
			Status    string `json:"status"`
		}
		s.getJSON("/api/approvals", &aps)
		for _, a := range aps {
			if a.SessionID == id && a.Tool == "Bash" {
				apID = a.ID
				return true
			}
		}
		return false
	})
	r, _ := s.sessionByID(id)
	if r.PendingCount == 0 && r.Attention != "needs_you" {
		t.Errorf("pending approval not on the row: %+v", r)
	}
	s.postOK("/approvals/"+itoa(apID)+"/decide", map[string]any{"behavior": "allow"})
	eventually(t, 15*time.Second, "claude goes on after allow", func() bool {
		return strings.Contains(s.transcriptText(id), "after tool")
	})
	eventually(t, 10*time.Second, "approval no longer pending", func() bool {
		var aps []map[string]any
		s.getJSON("/api/approvals", &aps)
		return len(aps) == 0
	})
}

// F3: text typed through POST /pty/{key}/input (the portal's chat) becomes
// claude's next prompt.
func TestFlowTypeIntoSession(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	key := s.start(map[string]any{"prompt": "first"})
	id := s.sessionOfPTY(key)
	eventually(t, 15*time.Second, "first turn over", func() bool {
		r, _ := s.sessionByID(id)
		return r.Status == "idle"
	})
	s.input(key, map[string]any{"text": "second line\n@say typed reply", "submit": true})
	eventually(t, 15*time.Second, "typed prompt answered", func() bool {
		return strings.Contains(s.transcriptText(id), "typed reply")
	})
}

// F4: set_status through ccdash mcp (found by the caller's parent PID)
// declares the wait; at the Stop the collector marks the session as
// needing the operator, with the note.
func TestFlowDeclaredStatus(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	key := s.start(map[string]any{"prompt": "ask me\n@say which one?\n@mcp set_status {\"status\":\"answer\",\"note\":\"pick A or B\"}"})
	id := s.sessionOfPTY(key)
	eventually(t, 20*time.Second, "declared answer → needs_you", func() bool {
		r, _ := s.sessionByID(id)
		return r.Wait == "answer" && r.WaitNote == "pick A or B" && r.Attention == "needs_you"
	})
	// The next prompt clears the declaration.
	s.input(key, map[string]any{"text": "A", "submit": true})
	eventually(t, 15*time.Second, "a new prompt clears the declaration", func() bool {
		r, _ := s.sessionByID(id)
		return r.Wait == "" && r.Attention != "needs_you"
	})
}

// F5: a session hands work out with start_session; the child runs with the
// caller as its parent, its brief is kept, and my_sessions lists it.
func TestFlowStartSessionChild(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	childPrompt := `child task\n@say child done`
	parentKey := s.start(map[string]any{"prompt": "orchestrate\n@mcp start_session {\"prompt\":\"" + childPrompt + "\",\"project\":\"e2e-kids\",\"workdir\":\"child-job\",\"cwd\":\"" + s.work() + "\"}"})
	parentID := s.sessionOfPTY(parentKey)

	var child session
	eventually(t, 40*time.Second, "child row with the parent", func() bool {
		for _, r := range s.sessions() {
			if r.Parent == parentID {
				child = r
				return true
			}
		}
		return false
	})
	// The collector writes the parent, then the project (applyPTYProjects).
	eventually(t, 10*time.Second, "the child in its project", func() bool {
		r, _ := s.sessionByID(child.SessionID)
		return r.Project == "e2e-kids"
	})
	eventually(t, 20*time.Second, "child's turn done", func() bool {
		return strings.Contains(s.transcriptText(child.SessionID), "child done")
	})
	// It runs in a folder of its own (0020), and a restart brings it back
	// there with what the project's folder gives.
	row := s.rawSession(child.SessionID)
	cwd, _ := row["cwd"].(string)
	if filepath.Dir(cwd) != filepath.Join(s.work(), "work") || !strings.HasSuffix(cwd, "-child-job") || row["base_dir"] != s.work() {
		t.Errorf("child runs in %q, base_dir %v; want work/<date>-child-job of %s", cwd, row["base_dir"], s.work())
	}
	eventually(t, 20*time.Second, "child idle", func() bool { r, _ := s.sessionByID(child.SessionID); return r.Status == "idle" })
	s.postOK("/pty/"+child.SessionID+"/restart", map[string]any{})
	eventually(t, 20*time.Second, "the resumed child keeps the base's settings", func() bool {
		args, _ := os.ReadFile(s.argsLog)
		for _, l := range strings.Split(string(args), "\n") {
			if strings.Contains(l, `"--resume","`+child.SessionID) && strings.Contains(l, `"--settings=`) && strings.Contains(l, `"--add-dir=`+s.work()+`"`) {
				return true
			}
		}
		return false
	})
	code, b := s.do(http.MethodGet, "/api/sessions/"+child.SessionID+"/brief", nil)
	if code != 200 || !strings.Contains(string(b), "child task") {
		t.Errorf("brief not kept: %d %s", code, b)
	}
	// my_sessions from the parent sees it.
	s.input(parentKey, map[string]any{"text": "@mcp my_sessions {}", "submit": true})
	eventually(t, 20*time.Second, "my_sessions lists the child", func() bool {
		tx := s.transcriptText(parentID)
		return strings.Contains(tx, child.SessionID) || strings.Contains(tx, "#"+itoa(child.Num))
	})
}

// F6: tell_session to a child that has stopped resumes it with the message
// as its prompt, under the [ccdash 伝言] header.
func TestFlowTellStoppedChild(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	parentKey := s.start(map[string]any{"prompt": "orchestrate\n@mcp start_session {\"prompt\":\"short job\\n@exit\",\"in_place\":\"e2e\",\"cwd\":\"" + s.work() + "\"}"})
	parentID := s.sessionOfPTY(parentKey)
	var child session
	eventually(t, 40*time.Second, "child exits", func() bool {
		for _, r := range s.sessions() {
			if r.Parent == parentID && r.Status == "stopped" {
				child = r
				return true
			}
		}
		return false
	})
	args, _ := json.Marshal(map[string]any{"session": child.SessionID, "text": "please continue\n@say resumed ok"})
	s.input(parentKey, map[string]any{"text": "@mcp tell_session " + string(args), "submit": true})
	eventually(t, 40*time.Second, "child resumed with the message", func() bool {
		tx := s.transcriptText(child.SessionID)
		return strings.Contains(tx, "ccdash 伝言") && strings.Contains(tx, "resumed ok")
	})
}

func itoa[T ~int | ~int64](n T) string {
	b, _ := json.Marshal(n)
	return string(b)
}
