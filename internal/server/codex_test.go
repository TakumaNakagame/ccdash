package server

import (
	"context"
	"os/exec"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/model"
)

// codexChild swaps the Codex child for `sh -c script`, recording arguments.
func codexChild(t *testing.T, script string) *[][]string {
	t.Helper()
	var mu sync.Mutex
	calls := &[][]string{}
	old := newCodexCommand
	newCodexCommand = func(args ...string) *exec.Cmd {
		mu.Lock()
		*calls = append(*calls, args)
		mu.Unlock()
		return exec.Command("sh", "-c", script)
	}
	t.Cleanup(func() { newCodexCommand = old })
	return calls
}

func codexRow(t *testing.T, s *Server, id string) {
	t.Helper()
	if err := s.db.UpsertSession(context.Background(), &model.Session{SessionID: id, Agent: model.AgentCodex, Cwd: t.TempDir(), Status: model.StatusIdle}); err != nil {
		t.Fatal(err)
	}
}

func TestCodexStart(t *testing.T) {
	cl := childCmd(t, "cat")
	cx := codexChild(t, "cat")
	exe := ccdashExe
	ccdashExe = func() string { return "" }
	t.Cleanup(func() { ccdashExe = exe })
	s, _, tok := newTestServer(t)
	t.Cleanup(s.closeAllPTYs)
	if r := do(t, s, "POST", "/pty/start", tok, []byte(`{"agent":"codex","model":"gpt-6.3-astra","prompt":"hi"}`)); r.status != 200 || !strings.Contains(string(r.body), `"agent":"codex"`) {
		t.Fatalf("start = %d %s", r.status, r.body)
	}
	// A resume runs the row's agent, whatever the request says.
	codexRow(t, s, "cx-1")
	host(t, s, tok, "cx-1", t.TempDir())
	want := [][]string{{"--no-daemon", "--model", "gpt-6.3-astra", "hi"}, {"resume", "--no-daemon", "cx-1"}}
	if !reflect.DeepEqual(*cx, want) || len(*cl) != 0 {
		t.Errorf("codex %q, claude %q", *cx, *cl)
	}
	for _, body := range []string{
		`{"agent":"gemini"}`,
		`{"agent":"codex","permissionMode":"auto"}`,
		`{"agent":"codex","role":"orchestrator"}`,
		`{"agent":"codex","model":"--yolo"}`,
		`{"agent":"codex","prompt":"--dangerously-bypass-approvals-and-sandbox"}`,
	} {
		if r := do(t, s, "POST", "/pty/start", tok, []byte(body)); r.status != 400 {
			t.Errorf("%s = %d %s", body, r.status, r.body)
		}
	}
	// The defaults are Codex's own pair; ultra is a level only it has.
	for _, kv := range [][2]string{{"default_model", "opus"}, {"default_codex_model", "gpt-6.2-sol"}, {"default_codex_effort", "ultra"}} {
		if err := s.db.SetSetting(context.Background(), kv[0], kv[1]); err != nil {
			t.Fatal(err)
		}
	}
	for body, want := range map[string][]string{
		`{"agent":"codex"}`: {"--no-daemon", "--model", "gpt-6.2-sol", "-c", "model_reasoning_effort=ultra"},
		`{"agent":"codex","model":"gpt-6-luna","effort":"low"}`:   {"--no-daemon", "--model", "gpt-6-luna", "-c", "model_reasoning_effort=low"},
		`{"sessionId":"cx-2","resumeId":"cx-2","agent":"claude"}`: {"resume", "--no-daemon", "cx-2"},
	} {
		if strings.Contains(body, "cx-2") {
			codexRow(t, s, "cx-2")
		}
		if r := do(t, s, "POST", "/pty/start", tok, []byte(body)); r.status != 200 || !reflect.DeepEqual((*cx)[len(*cx)-1], want) {
			t.Errorf("%s = %d %s, ran %q", body, r.status, r.body, (*cx)[len(*cx)-1])
		}
	}
	if r := do(t, s, "POST", "/pty/start", tok, []byte(`{"effort":"ultra"}`)); r.status != 400 {
		t.Errorf("claude has no ultra: %d", r.status)
	}
	if len(*cx) != 5 {
		t.Errorf("a refused start ran codex: %q", *cx)
	}
}

// TestCodexTyping: a message goes only onto Codex's empty prompt. A dialog
// ccdash has never seen must hold it back, where for Claude it would not.
func TestCodexTyping(t *testing.T) {
	rule := strings.Repeat("─", 40)
	for name, c := range map[string]struct {
		screen string
		free   bool
	}{
		"empty prompt":   {rule + `\r\n› Ask Codex to do anything\r\n` + rule + `\r\n  ? for shortcuts\r\n`, true},
		"unknown dialog": {`A dialog from next year\r\n› 1. Allow\r\n  2. Deny\r\n`, false},
		"a draft":        {rule + `\r\n› rm -rf\r\n` + rule + `\r\n`, false},
	} {
		t.Run(name, func(t *testing.T) {
			codexChild(t, "printf '"+c.screen+"READY'; exec cat >/dev/null")
			s, _, tok := newTestServer(t)
			t.Cleanup(s.closeAllPTYs)
			codexRow(t, s, "cx-1")
			host(t, s, tok, "cx-1", t.TempDir())
			e := s.lookupPTY("cx-1")
			for end := time.Now().Add(5 * time.Second); !strings.Contains(strings.Join(screenRows(e), "\n"), "READY"); {
				if time.Now().After(end) {
					t.Fatalf("screen never drew: %q", screenRows(e))
				}
				time.Sleep(5 * time.Millisecond)
			}
			x, _, err := s.db.GetSession(context.Background(), "cx-1")
			if err != nil {
				t.Fatal(err)
			}
			later := time.Now().Add(time.Hour) // past the start-up grace
			why := s.typeBlocked(x, e, later)
			_, why2 := s.inputBlocked(x, e, later)
			if (why == "") != c.free || (why2 == "") != c.free {
				t.Errorf("message: %q, sender: %q; want free = %v", why, why2, c.free)
			}
		})
	}
}

// TestCodexTagInheritance: a codex run by hand inside a hosted claude carries
// that claude's hook tag; it must not take over the claude's terminal.
func TestCodexTagInheritance(t *testing.T) {
	childCmd(t, "cat")
	s, _, tok := newTestServer(t)
	t.Cleanup(s.closeAllPTYs)
	if r := do(t, s, "POST", "/pty/start", tok, []byte(`{}`)); r.status != 200 {
		t.Fatalf("start = %d %s", r.status, r.body)
	}
	tag := 0
	s.ptyMu.Lock()
	for _, e := range s.ptyMap {
		tag = e.tag
	}
	s.ptyMu.Unlock()
	s.aliasPTYByTag(tag, "cx-9", model.AgentCodex)
	if s.lookupPTY("cx-9") != nil {
		t.Error("the codex session was tied to the claude's PTY")
	}
	s.aliasPTYByTag(tag, "cl-9", "")
	if s.lookupPTY("cl-9") == nil {
		t.Error("the claude session was not tied to its PTY")
	}
}
