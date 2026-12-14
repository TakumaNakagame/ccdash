package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/model"
)

func TestConnDecide(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	errAt := now.Add(-time.Minute)
	cases := []struct {
		name  string
		st    connState
		errAt time.Time
		typed time.Time
		want  connAct
	}{
		{"no error", connState{}, time.Time{}, time.Time{}, connNone},
		{"fresh error", connState{}, errAt, time.Time{}, connSend},
		{"already answered", connState{answered: errAt}, errAt, time.Time{}, connNone},
		{"new error after a nudge", connState{answered: errAt.Add(-time.Minute), sent: []time.Time{now.Add(-10 * time.Minute)}}, errAt, time.Time{}, connSend},
		{"too fresh", connState{}, now.Add(-5 * time.Second), time.Time{}, connWait},
		{"someone typed", connState{}, errAt, now.Add(-30 * time.Second), connWait},
		{"typed long ago", connState{}, errAt, now.Add(-time.Hour), connSend},
		{"too soon after the last", connState{sent: []time.Time{now.Add(-30 * time.Second)}}, errAt, time.Time{}, connWait},
		{"three this hour", connState{sent: []time.Time{now.Add(-50 * time.Minute), now.Add(-30 * time.Minute), now.Add(-10 * time.Minute)}}, errAt, time.Time{}, connGiveUp},
		{"too old", connState{}, now.Add(-7 * time.Hour), time.Time{}, connNone},
	}
	for _, c := range cases {
		st := c.st
		if got := connDecide(&st, c.errAt, c.typed, now); got != c.want {
			t.Errorf("%s: got %d, want %d", c.name, got, c.want)
		}
	}
}

func TestConnNetOK(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	s, _, _ := newTestServer(t)
	ctx := context.Background()
	if !s.connNetOK(ctx, "exit 0") || s.connNetOK(ctx, "exit 1") {
		t.Fatal("the check command's exit status isn't followed")
	}

	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound) // any answer means the network is there
	}))
	defer api.Close()
	old, oldClient := connBaseURL, http.DefaultClient
	t.Cleanup(func() { connBaseURL, http.DefaultClient = old, oldClient })
	http.DefaultClient = api.Client()
	connBaseURL = func() string { return api.URL + "/proxy/anthropic" }
	if !s.connNetOK(ctx, "") {
		t.Fatal("a 404 from the API host should count as reachable")
	}
	api.Close()
	if s.connNetOK(ctx, "") {
		t.Fatal("a closed API host counts as reachable")
	}
}

func connFast(t *testing.T) {
	t.Helper()
	msgFast(t)
	q, h, g := connQuiet, connHandsOff, connGap
	connQuiet, connHandsOff, connGap = 0, time.Minute, 0
	t.Cleanup(func() { connQuiet, connHandsOff, connGap = q, h, g })
	t.Setenv("SHELL", "/bin/sh")
}

const connErrLine = `{"type":"assistant","sessionId":"kid-1","timestamp":"%s","message":{"model":"<synthetic>","role":"assistant","content":[{"type":"text","text":"API Error: Connection lost mid-response. The response above may be incomplete."}]},"error":"server_error","isApiErrorMessage":true,"apiError":"connection_failed"}` + "\n"

func appendLine(t *testing.T, path, line string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(line); err != nil {
		t.Fatal(err)
	}
}

func connErr(at time.Time) string {
	return strings.Replace(connErrLine, "%s", at.UTC().Format(time.RFC3339Nano), 1)
}

// TestConnNudge: a hosted session stopped on the lost connection gets the
// nudge once the check passes, once per error, never while the check fails,
// never right after someone typed, and not at all with auto_continue off.
func TestConnNudge(t *testing.T) {
	connFast(t)
	s, d, tok := newTestServer(t)
	ctx := context.Background()
	dir := family(t, d, model.StatusIdle)
	tr := filepath.Join(dir, "kid-1.jsonl")
	appendLine(t, tr, `{"type":"user","sessionId":"kid-1","timestamp":"2026-12-14T00:00:00Z","message":{"role":"user","content":"copy the files"}}`+"\n")
	appendLine(t, tr, connErr(time.Now().Add(-time.Minute)))
	x, _, _ := d.GetSession(ctx, "kid-1")
	x.TranscriptPath = tr
	if err := d.UpsertSession(ctx, &x); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "typed")
	childCmd(t, "cat > "+out)
	host(t, s, tok, "kid-1", dir)
	s.ptyMu.Lock()
	e := s.ptyMap["kid-1"]
	s.ptyMu.Unlock()
	if x, _, _ = d.GetSession(ctx, "kid-1"); x.TranscriptPath != tr {
		t.Fatalf("transcript path = %q", x.TranscriptPath)
	}
	typed := func() int {
		b, _ := os.ReadFile(out)
		return strings.Count(string(b), model.ConnNudge)
	}

	// The network isn't back: nothing.
	if err := d.SetSetting(ctx, "connection_check_command", "exit 1"); err != nil {
		t.Fatal(err)
	}
	s.connTick(ctx, time.Now())
	time.Sleep(200 * time.Millisecond)
	if n := typed(); n != 0 {
		t.Fatalf("typed %d times while the network was down", n)
	}

	// Off: nothing either.
	_ = d.SetSetting(ctx, "connection_check_command", "exit 0")
	_ = d.SetSetting(ctx, "auto_continue", "false")
	s.connTick(ctx, time.Now())
	time.Sleep(200 * time.Millisecond)
	if n := typed(); n != 0 {
		t.Fatalf("typed %d times with auto_continue off", n)
	}
	_ = d.SetSetting(ctx, "auto_continue", "true")

	// Someone typed just now: wait.
	e.touch()
	s.connTick(ctx, time.Now())
	time.Sleep(200 * time.Millisecond)
	if n := typed(); n != 0 {
		t.Fatalf("typed %d times right after a person typed", n)
	}
	e.typedAt.Store(0)

	// Back: once.
	s.connTick(ctx, time.Now())
	waitFile(t, out, model.ConnNudge)
	s.connTick(ctx, time.Now().Add(time.Second))
	time.Sleep(200 * time.Millisecond)
	if n := typed(); n != 1 {
		t.Fatalf("typed %d times for one error, want 1", n)
	}

	// It lost the connection again: a new error gets a new nudge, up to
	// connMaxPerHour; past that the operator gets the session.
	for i := 2; i <= connMaxPerHour+1; i++ {
		appendLine(t, tr, connErr(time.Now()))
		s.connTick(ctx, time.Now().Add(time.Duration(i)*time.Second))
		time.Sleep(200 * time.Millisecond)
	}
	if n := typed(); n != connMaxPerHour {
		t.Fatalf("typed %d times, want %d", n, connMaxPerHour)
	}
	x, _, _ = d.GetSession(ctx, "kid-1")
	if x.Attention != model.AttentionNeedsYou || x.AttentionReason != model.ConnGaveUpReason {
		t.Fatalf("after giving up: attention %q %q", x.Attention, x.AttentionReason)
	}
}
