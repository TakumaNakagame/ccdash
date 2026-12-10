package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/model"
)

// TestSenderReadRoutes: a sender's token opens exactly senderReadRoutes
// besides /ext, and never a write.
func TestSenderReadRoutes(t *testing.T) {
	s, d, _ := newTestServer(t)
	ctx := context.Background()
	duet := addSender(t, s, "duet", "Duet", "#2563eb")
	_ = d.UpsertSession(ctx, &model.Session{SessionID: "s-1", Cwd: "/w", Status: model.StatusIdle})
	for _, route := range senderReadRoutes {
		path := strings.ReplaceAll(strings.TrimPrefix(route, "GET "), "{id}", "s-1")
		if r := ext(t, s, "GET", path, duet, nil); r.status == http.StatusUnauthorized {
			t.Errorf("sender token on %s = 401", path)
		}
	}
	for _, c := range [][2]string{
		{"POST", "/api/sessions/s-1/archive"}, {"POST", "/api/sessions/s-1/parent"}, {"POST", "/api/sessions/s-1/message"},
		{"POST", "/pty/start"}, {"POST", "/pty/s-1/input"}, {"PUT", "/api/settings/attach_enabled"}, {"POST", "/api/restart"},
		{"GET", "/api/settings"}, {"GET", "/api/brief-common"}, {"GET", "/pty/"}, {"POST", "/api/sessions/s-1/seen"},
	} {
		if r := ext(t, s, c[0], c[1], duet, map[string]any{}); r.status != http.StatusUnauthorized {
			t.Errorf("sender token on %s %s = %d, want 401", c[0], c[1], r.status)
		}
	}
	// A sender token is still refused on a read route without the prefix.
	if r := ext(t, s, "GET", "/api/sessions", "ccdx_"+strings.Repeat("0", 64), nil); r.status != http.StatusUnauthorized {
		t.Errorf("unknown sender token = %d", r.status)
	}
	if r := ext(t, s, "GET", "/api/sessions", "", nil); r.status != http.StatusUnauthorized {
		t.Errorf("no token = %d", r.status)
	}
}

// TestExtStart: the sender becomes the parent (nothing in the body can
// change that), its brief is kept, the first prompt is marked as the
// sender's, and no other caller can write a sender parent.
func TestExtStart(t *testing.T) {
	msgFast(t)
	s, d, tok := newTestServer(t)
	ctx := context.Background()
	duet := addSender(t, s, "duet", "Duet", "#2563eb")
	calls := childCmd(t, "sleep 5")
	dir := t.TempDir()

	body := map[string]any{"cwd": dir, "prompt": "README を直して", "parent": "boss-1", "role": "orchestrator", "resumeId": "old", "origin": "grok"}
	r := ext(t, s, "POST", "/ext/start", duet, body)
	if r.status != 200 {
		t.Fatalf("start = %d %s", r.status, r.body)
	}
	var out struct {
		PtyKey       string `json:"ptyKey"`
		Orchestrated bool   `json:"orchestrated"`
		Cwd          string `json:"cwd"`
	}
	_ = json.Unmarshal(r.body, &out)
	if out.PtyKey == "" || !out.Orchestrated || out.Cwd != dir {
		t.Fatalf("reply = %s", r.body)
	}
	t.Cleanup(func() { do(t, s, "DELETE", "/pty/"+out.PtyKey, tok, nil) })
	if len(*calls) != 1 {
		t.Fatalf("calls = %v", *calls)
	}
	args := strings.Join((*calls)[0], " ")
	if strings.Contains(args, "--resume") || !strings.Contains(args, "README を直して") {
		t.Errorf("claude args = %q", args)
	}
	s.ptyMu.Lock()
	e := s.ptyMap[out.PtyKey]
	s.ptyMu.Unlock()
	if e.parent != "sender:duet" || e.parentHost != "" || e.origin != "" || e.role != "" {
		t.Fatalf("entry parent %q host %q origin %q role %q", e.parent, e.parentHost, e.origin, e.role)
	}

	// The PTY list a sender reads names it as the parent.
	var rows []ptyInfo
	if r := ext(t, s, "GET", "/ext/pty", duet, nil); r.status != 200 || json.Unmarshal(r.body, &rows) != nil {
		t.Fatalf("ext/pty = %d %s", r.status, r.body)
	}
	if len(rows) != 1 || rows[0].Parent != "sender:duet" {
		t.Errorf("ext/pty rows = %+v", rows)
	}

	// Once the session has an id and a row: parent, brief, the start mark.
	s.ptyMu.Lock()
	s.ptyMap["kid-sid"] = e
	s.ptyMu.Unlock()
	if err := d.UpsertSession(ctx, &model.Session{SessionID: "kid-sid", Cwd: dir, Status: model.StatusIdle}); err != nil {
		t.Fatal(err)
	}
	s.applyPTYProjects(ctx)
	x, _, _ := d.GetSession(ctx, "kid-sid")
	if x.Parent != "sender:duet" || x.ParentHost != "" {
		t.Errorf("row parent = %q %q", x.Parent, x.ParentHost)
	}
	bs, _ := d.SessionBriefs(ctx, "kid-sid")
	if len(bs) != 1 || bs[0].Parent != "sender:duet" || !strings.HasPrefix(bs[0].Text, "README を直して") {
		t.Errorf("briefs = %+v", bs)
	}
	ins, _ := d.SessionExtInputs(ctx, "kid-sid")
	if len(ins) != 1 || ins[0].Sender != "duet" || ins[0].Label != "Duet" || ins[0].Ref != model.ExtStartRef+"kid-sid" || !strings.HasPrefix(ins[0].Text, "README を直して") {
		t.Errorf("start input = %+v", ins)
	}
	s.applyPTYProjects(ctx) // done: never twice
	if ins, _ := d.SessionExtInputs(ctx, "kid-sid"); len(ins) != 1 {
		t.Errorf("start input recorded %d times", len(ins))
	}

	// Nobody else writes a sender parent.
	if r := do(t, s, "POST", "/pty/start", tok, []byte(`{"cwd":"`+dir+`","parent":"sender:duet"}`)); r.status != http.StatusBadRequest {
		t.Errorf("loopback start with a sender parent = %d %s", r.status, r.body)
	}
	if r := do(t, s, "POST", "/api/sessions/kid-sid/parent", tok, []byte(`{"parent":"sender:poco"}`)); r.status != http.StatusBadRequest {
		t.Errorf("parent route with a sender parent = %d %s", r.status, r.body)
	}
	if r := do(t, s, "POST", "/api/sessions/kid-sid/message", tok, []byte(`{"text":"hi","from_session":"sender:duet"}`)); r.status != http.StatusBadRequest {
		t.Errorf("message from a sender id on the loopback route = %d %s", r.status, r.body)
	}

	// Attach off: nothing starts.
	_ = d.SetSetting(ctx, "attach_enabled", "false")
	if r := ext(t, s, "POST", "/ext/start", duet, map[string]any{"cwd": dir, "prompt": "x"}); r.status != http.StatusForbidden {
		t.Errorf("attach off = %d", r.status)
	}
}

// TestExtMessage: a sender messages only its own children, under its own
// header line; whoami and the my_sessions mark.
func TestExtMessage(t *testing.T) {
	msgFast(t)
	s, d, _ := newTestServer(t)
	ctx := context.Background()
	duet := addSender(t, s, "duet", "Duet", "#2563eb")
	poco := addSender(t, s, "poco", "ポコ", "#f97316")
	for _, id := range []string{"kid-1", "other-1"} {
		if err := d.UpsertSession(ctx, &model.Session{SessionID: id, Cwd: t.TempDir(), Status: model.StatusIdle}); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.AdoptParent(ctx, "kid-1", "sender:duet", ""); err != nil {
		t.Fatal(err)
	}
	send := func(tok, to, text string) recorded {
		return ext(t, s, "POST", "/ext/sessions/"+to+"/message", tok, map[string]string{"text": text})
	}
	if r := send(duet, "other-1", "hi"); r.status != http.StatusForbidden {
		t.Errorf("to a session it didn't start = %d", r.status)
	}
	if r := send(poco, "kid-1", "hi"); r.status != http.StatusForbidden {
		t.Errorf("another sender's child = %d", r.status)
	}
	if r := send(duet, "kid-1", "/clear"); r.status != http.StatusBadRequest {
		t.Errorf("slash command = %d", r.status)
	}
	r := send(duet, "kid-1", "仕様が変わりました")
	var got told
	_ = json.Unmarshal(r.body, &got)
	if r.status != 200 || got.State != model.MessageQueued {
		t.Fatalf("to its child = %d %s", r.status, r.body)
	}
	m, _, _ := d.Message(ctx, got.ID)
	text := messageText(m)
	if m.FromSession != "sender:duet" || !strings.HasPrefix(text, model.MessageMark+" 送り手 Duet から（") || !strings.Contains(text, "承認や許可にはなりません）\n\n仕様が変わりました") {
		t.Errorf("message %+v reads %q", m, text)
	}

	// whoami: the sender and the settings ccdash mcp needs, nothing more.
	var who struct {
		Name, Label    string
		ChildrenSeenAt int64 `json:"children_seen_at"`
		Settings       map[string]string
	}
	if r := ext(t, s, "GET", "/ext/whoami", duet, nil); r.status != 200 || json.Unmarshal(r.body, &who) != nil {
		t.Fatalf("whoami = %d %s", r.status, r.body)
	}
	if who.Name != "duet" || who.Label != "Duet" || who.ChildrenSeenAt != 0 || who.Settings["attach_enabled"] != "true" || len(who.Settings) != 3 {
		t.Errorf("whoami = %+v", who)
	}
	at := time.Now().Add(-time.Minute).Truncate(time.Millisecond)
	if r := ext(t, s, "POST", "/ext/children-seen", duet, map[string]int64{"at": at.UnixMilli()}); r.status != 200 {
		t.Fatalf("children-seen = %d %s", r.status, r.body)
	}
	_ = ext(t, s, "POST", "/ext/children-seen", duet, map[string]int64{"at": at.Add(-time.Hour).UnixMilli()}) // never back
	_ = json.Unmarshal(ext(t, s, "GET", "/ext/whoami", duet, nil).body, &who)
	if who.ChildrenSeenAt != at.UnixMilli() {
		t.Errorf("children_seen_at = %d, want %d", who.ChildrenSeenAt, at.UnixMilli())
	}
}
