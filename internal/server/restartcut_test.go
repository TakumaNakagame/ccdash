package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/tunnel"
)

func fastResume(t *testing.T) {
	gap, watch := resumeGap, resumeWatch
	resumeGap, resumeWatch = time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { resumeGap, resumeWatch = gap, watch })
}

// Only sessions cut off mid-work are told to go on, in the start itself;
// the list on disk never holds one that was already started, so a
// collector that dies halfway can't tell a session twice.
func TestResumeTellsOnlyTheCutOff(t *testing.T) {
	fastResume(t)
	calls := fakeClaude(t)
	s, d, _ := newTestServer(t)
	t.Cleanup(s.closeAllPTYs)
	ctx, dir := context.Background(), t.TempDir()
	for _, id := range []string{"work", "ask", "idle", "gone"} {
		_ = d.UpsertSession(ctx, &model.Session{SessionID: id, Cwd: dir, Status: model.StatusIdle})
	}
	list := []resumeEntry{
		{SessionID: "work", Cwd: dir, Cut: model.RestartKindWork}, {SessionID: "ask", Cwd: dir, Cut: model.RestartKindAsk},
		{SessionID: "idle", Cwd: dir}, {SessionID: "gone", Cwd: filepath.Join(dir, "nope"), Cut: model.RestartKindWork},
	}
	if err := writeResumeList(list); err != nil {
		t.Fatal(err)
	}
	s.resumeSaved()
	got := calls()
	if len(got) != 3 {
		t.Fatalf("spawns = %v", got)
	}
	for _, c := range got {
		told := strings.Contains(strings.Join(c, " "), "[ccdash]")
		if told != (c[1] == "work") {
			t.Errorf("%s told to go on: %v", c[1], told)
		}
	}
	r := s.restartState(ctx).Result
	if r == nil || !r.Done || len(r.Continued) != 1 || len(r.Asked) != 1 || len(r.Failed) != 1 || r.Failed[0].SessionID != "gone" || r.Resumed != 3 {
		t.Fatalf("result = %+v", r)
	}
	if x, _, _ := d.GetSession(ctx, "ask"); x.AttentionReason != model.RestartAskReason {
		t.Errorf("ask: %q", x.AttentionReason)
	}
	p, _ := resumeFilePath()
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Error("the list is still there")
	}
	n := len(got)
	s.resumeSaved()
	if len(calls()) != n {
		t.Error("resumed again")
	}
}

func TestResumeListShrinksBeforeEachStart(t *testing.T) {
	fastResume(t)
	resumeGap = 400 * time.Millisecond // "dies" while waiting for the second
	fakeClaude(t)
	s, d, _ := newTestServer(t)
	t.Cleanup(s.closeAllPTYs)
	dir := t.TempDir()
	for _, id := range []string{"a", "b"} {
		_ = d.UpsertSession(context.Background(), &model.Session{SessionID: id, Cwd: dir})
	}
	_ = writeResumeList([]resumeEntry{{SessionID: "a", Cwd: dir, Cut: "work"}, {SessionID: "b", Cwd: dir, Cut: "work"}})
	done := make(chan struct{})
	go func() { s.resumeSaved(); close(done) }()
	for s.lookupPTY("a") == nil {
		time.Sleep(5 * time.Millisecond)
	}
	p, _ := resumeFilePath()
	b, _ := os.ReadFile(p)
	var left []resumeEntry
	if json.Unmarshal(b, &left) != nil || len(left) != 1 || left[0].SessionID != "b" {
		t.Errorf("on disk after a started: %s", b)
	}
	<-done
}

// Restarting now cuts sessions off: another machine may only schedule.
func TestPeerCannotForceRestart(t *testing.T) {
	s, _, tok := newTestServer(t)
	s.CanRestart, s.cancelFn = true, func() { t.Error("restarted") }
	for _, body := range []string{``, `{}`, `{"when":"now"}`} {
		if r := doPeer(t, s, http.MethodPost, "/api/restart", tok, body); r != http.StatusForbidden {
			t.Errorf("%q from a peer: %d, want 403", body, r)
		}
	}
	old := restartCheckEvery
	restartCheckEvery = time.Hour
	t.Cleanup(func() { restartCheckEvery = old; s.cancelScheduledRestart("") })
	if r := doPeer(t, s, http.MethodPost, "/api/restart", tok, `{"when":"idle"}`); r != http.StatusOK {
		t.Errorf("scheduling from a peer: %d", r)
	}
}

// A headless child inherits its parent's hook tag; it must not become a key
// of the parent's terminal.
func TestHeadlessGetsNoPTY(t *testing.T) {
	fakeClaude(t)
	s, d, tok := newTestServer(t)
	t.Cleanup(s.closeAllPTYs)
	dir := t.TempDir()
	_ = d.UpsertSession(context.Background(), &model.Session{SessionID: "parent", Cwd: dir})
	r := do(t, s, http.MethodPost, "/pty/start", tok, []byte(`{"sessionId":"parent","resumeId":"parent","cwd":"`+dir+`"}`))
	var st struct {
		Tag int `json:"tag"`
	}
	if json.Unmarshal(r.body, &st) != nil || st.Tag == 0 {
		t.Fatalf("start: %s", r.body)
	}
	hookAs(t, s, tok, "helper", dir, st.Tag, "sdk-cli")
	if s.lookupPTY("helper") != nil {
		t.Error("the helper is keyed to its parent's terminal")
	}
	hookAs(t, s, tok, "cleared", dir, st.Tag, "cli")
	if s.lookupPTY("cleared") == nil {
		t.Error("an interactive session of the same terminal is not")
	}
	if rows, _ := s.hostedRows(context.Background()); len(rows) != 1 {
		t.Errorf("one terminal counts as %d sessions", len(rows))
	}
}

func TestArchivingAnswersAttention(t *testing.T) {
	_, d, _ := newTestServer(t)
	ctx := context.Background()
	_ = d.UpsertSession(ctx, &model.Session{SessionID: "x", Cwd: "/w"})
	_ = d.SetAttention(ctx, "x", model.AttentionNeedsYou, "確認: Trust this folder?")
	_ = d.SetArchived(ctx, "x", true)
	if x, _, _ := d.GetSession(ctx, "x"); x.Attention != "" || !x.Archived {
		t.Errorf("%+v", x)
	}
}

func doPeer(t *testing.T, s *Server, method, path, tok, body string) int {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("X-Ccdash-Token", tok)
	req.Header.Set(tunnel.HeaderPeerID, "other")
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)
	return rec.Code
}

func hookAs(t *testing.T, s *Server, tok, id, cwd string, tag int, entrypoint string) {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"session_id": id, "cwd": cwd, "hook_event_name": "SessionStart"})
	req := httptest.NewRequest(http.MethodPost, "/hooks/session-start", strings.NewReader(string(b)))
	req.Header.Set("X-Ccdash-Token", tok)
	req.Header.Set("X-Ccdash-Wrapper-Pid", strconv.Itoa(tag))
	req.Header.Set("X-Ccdash-Entrypoint", entrypoint)
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("hook: %d %s", rec.Code, rec.Body)
	}
}
