package e2e

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

const nudge = "[ccdash] ccdash の再起動で"

type restartState struct {
	Pending bool `json:"pending"`
	Hosted  int  `json:"hosted"`
	Waiting []struct {
		SessionID string `json:"session_id"`
		Kind      string `json:"kind"`
	} `json:"waiting"`
	Result *struct {
		Done      bool `json:"done"`
		Resumed   int  `json:"resumed"`
		Continued []struct {
			SessionID string `json:"session_id"`
		} `json:"continued"`
		Failed []struct {
			SessionID string `json:"session_id"`
		} `json:"failed"`
	} `json:"result"`
}

// folder makes a directory under the stack's work dir, with the marker
// files named.
func (s *stack) folder(name string, markers ...string) string {
	s.t.Helper()
	d := filepath.Join(s.work(), name)
	if err := os.MkdirAll(d, 0o755); err != nil {
		s.t.Fatal(err)
	}
	for _, m := range markers {
		if err := os.WriteFile(filepath.Join(d, m), nil, 0o644); err != nil {
			s.t.Fatal(err)
		}
	}
	return d
}

func (s *stack) status(id, want string) {
	s.t.Helper()
	eventually(s.t, 15*time.Second, id+" is "+want, func() bool {
		r, _ := s.sessionByID(id)
		return r.Status == want
	})
}

// A restart right now with every kind of session hosted: only the ones cut
// off mid-work are told to go on, once each; the one holding an approval is
// left to the operator; idle, stopped-by-Esc and archived ones are not
// touched; a folder that is gone is reported.
func TestFlowRestartNowContinues(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	working, waiting := s.idleSession("works", nil)
	bgKey, bg := s.idleSession("waits for ci", nil)
	s.runTurn(bgKey, bg, mcpCall("set_status", map[string]any{"status": "background", "note": "CI"}))
	askKey, ask := s.idleSession("asks", nil)
	escKey, esc := s.idleSession("stopped by hand", nil)
	_, idle := s.idleSession("idle", nil)
	_, put := s.idleSession("put away", nil)
	gone := s.folder("gone")
	_, lost := s.idleSession("its folder goes", map[string]any{"cwd": gone})

	s.input(working, map[string]any{"text": "long job\n@sleep 90s", "submit": true})
	s.status(waiting, "active")
	s.input(escKey, map[string]any{"text": "stop me\n@sleep 90s", "submit": true})
	s.status(esc, "active")
	s.input(escKey, map[string]any{"keys": "\x1b"})
	eventually(t, 10*time.Second, "Esc reached the transcript", func() bool { return strings.Contains(s.transcriptText(esc), "interrupted by user") })
	s.postOK("/api/sessions/"+put+"/archive", map[string]any{"archived": true})
	s.input(askKey, map[string]any{"text": "deploy\n@question Which one?|Red|Blue", "submit": true})
	eventually(t, 10*time.Second, "the question", func() bool {
		r := s.rawSession(ask)
		return r != nil && r["attention"] == "needs_you"
	})
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}

	s.postOK("/api/restart", map[string]any{"when": "now", "by": "e2e"})
	var st restartState
	eventually(t, 60*time.Second, "the restart's report", func() bool {
		st = restartState{}
		return jsonInto(s.peek("/api/restart"), &st) && st.Result != nil && st.Result.Done
	})
	var told []string
	for _, c := range st.Result.Continued {
		told = append(told, c.SessionID)
	}
	if len(told) != 2 || !slices.Contains(told, waiting) || !slices.Contains(told, bg) {
		t.Errorf("told to go on: %v, want %s and %s", told, waiting, bg)
	}
	if len(st.Result.Failed) != 1 || st.Result.Failed[0].SessionID != lost {
		t.Errorf("failed: %+v, want %s", st.Result.Failed, lost)
	}
	for _, id := range []string{waiting, bg} {
		eventually(t, 15*time.Second, id+" is told", func() bool { return strings.Contains(s.transcriptText(id), nudge) })
		if n := strings.Count(s.transcriptText(id), `"content":"`+nudge); n != 1 {
			t.Errorf("%s was told %d times", id, n)
		}
	}
	for what, id := range map[string]string{"ask": ask, "esc": esc, "idle": idle, "archived": put} {
		if strings.Contains(s.transcriptText(id), nudge) {
			t.Errorf("the %s session was told to go on", what)
		}
	}
	for id, want := range map[string]string{ask: "再起動で確認の画面が消えました", lost: "再起動の後に再開できませんでした"} {
		if r := s.rawSession(id); r == nil || r["attention"] != "needs_you" || !strings.HasPrefix(str(r["attention_reason"]), want) {
			t.Errorf("%s: attention %v, want %s", id, r["attention_reason"], want)
		}
	}
	_, ptys := s.do(http.MethodGet, "/pty/", nil)
	if strings.Contains(string(ptys), put) {
		t.Error("the archived session was resumed")
	}
	if !strings.Contains(string(ptys), idle) || !strings.Contains(string(ptys), esc) {
		t.Error("an idle session did not come back")
	}
}

// A `claude -p` a hosted session runs is not a session of that terminal: no
// PTY under its id, not in a restart's count, not resumed. A resumed claude
// stopped at the folder-trust question doesn't hold a scheduled restart.
func TestFlowRestartLeavesHelpersAlone(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	key, id := s.idleSession("runs a helper", nil)
	s.input(key, map[string]any{"text": "go\n@headless look at this", "submit": true})
	var helper string
	eventually(t, 20*time.Second, "the helper's session id", func() bool {
		m := regexp.MustCompile(`headless said: session ([0-9a-f-]{36})`).FindStringSubmatch(s.transcriptText(id))
		if m != nil {
			helper = m[1]
		}
		return helper != ""
	})
	s.status(id, "idle")
	if _, b := s.do(http.MethodGet, "/pty/", nil); strings.Contains(string(b), helper) {
		t.Fatalf("the helper passes for a session of its parent's terminal: %s", b)
	}
	if code, _ := s.do(http.MethodPost, "/pty/"+helper+"/input", map[string]any{"text": "hello", "submit": true}); code != http.StatusNotFound {
		t.Errorf("typing into the helper: %d, want 404", code)
	}

	// Resume a second one into a folder that now asks for trust.
	dir := s.folder("asks-trust")
	_, stuck := s.idleSession("stuck at the start", map[string]any{"cwd": dir})
	s.folder("asks-trust", ".untrusted")
	s.postOK("/pty/"+stuck+"/restart", map[string]any{})
	eventually(t, 15*time.Second, "the trust question", func() bool {
		r := s.rawSession(stuck)
		return r != nil && strings.Contains(str(r["attention_reason"]), "Trust this folder")
	})
	before := strings.Count(s.argLog(), `"--resume","`+id+`"`)
	s.postOK("/api/restart", map[string]any{"when": "idle", "by": "e2e"})
	eventually(t, 40*time.Second, "the scheduled restart went ahead", func() bool {
		return strings.Count(s.argLog(), `"--resume","`+id+`"`) == before+1
	})
	s.waitHealthy()
	eventually(t, 40*time.Second, "its report", func() bool {
		var st restartState
		return jsonInto(s.peek("/api/restart"), &st) && st.Result != nil && st.Result.Done && len(st.Result.Continued) == 0
	})
	if strings.Contains(s.argLog(), helper) {
		t.Error("the helper was resumed")
	}
	if strings.Contains(s.transcriptText(id), nudge) {
		t.Error("a restart that waited told a session to go on")
	}
}

func jsonInto(b []byte, v any) bool { return json.Unmarshal(b, v) == nil }

func str(v any) string { s, _ := v.(string); return s }

// peek reads a route while the collector may be away (s.do fails the test
// on a refused connection); nil then.
func (s *stack) peek(path string) []byte {
	req, _ := http.NewRequest(http.MethodGet, s.url(path), nil)
	req.Header.Set("X-Ccdash-Token", s.token)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return b
}
