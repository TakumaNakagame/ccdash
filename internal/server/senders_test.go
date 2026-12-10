package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/auth"
	"github.com/TakumaNakagame/ccdash/internal/model"
)

// addSender registers a sender and returns its token.
func addSender(t *testing.T, s *Server, name, label, color string) string {
	t.Helper()
	tok, hash, err := auth.NewSenderToken()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.db.AddSender(context.Background(), model.Sender{Name: name, Label: label, Color: color}, hash); err != nil {
		t.Fatal(err)
	}
	return tok
}

// ext calls an /ext route with a bearer token (no loopback token).
func ext(t *testing.T, s *Server, method, path, bearer string, body any) recorded {
	t.Helper()
	var b []byte
	if body != nil {
		b, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, path, strings.NewReader(string(b)))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)
	return recorded{status: rec.Code, body: rec.Body.Bytes()}
}

type extReply struct {
	State, Error, Code string
	ID                 int64
}

func extInput(t *testing.T, s *Server, bearer, target string, body map[string]any) (int, extReply) {
	t.Helper()
	r := ext(t, s, "POST", "/ext/sessions/"+target+"/input", bearer, body)
	var out extReply
	_ = json.Unmarshal(r.body, &out)
	if out.Error == "" && r.status != 200 {
		out.Error = string(r.body)
	}
	return r.status, out
}

// TestSenderAuth: /ext takes a registered sender's token and nothing else;
// a sender token opens nothing but /ext.
func TestSenderAuth(t *testing.T) {
	s, _, tok := newTestServer(t)
	poco := addSender(t, s, "poco", "ポコ", "#f97316")
	for _, bad := range []string{"", tok, "ccdx_" + strings.Repeat("0", 64), "Bearer"} {
		if r := ext(t, s, "GET", "/ext/sessions", bad, nil); r.status != http.StatusUnauthorized {
			t.Errorf("token %.10q = %d, want 401", bad, r.status)
		}
	}
	// The loopback header doesn't stand in for a sender.
	req := httptest.NewRequest("GET", "/ext/sessions", nil)
	req.Header.Set(auth.HeaderName, tok)
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("loopback token on /ext = %d", rec.Code)
	}
	if r := ext(t, s, "GET", "/ext/sessions", poco, nil); r.status != 200 {
		t.Errorf("sender token = %d %s", r.status, r.body)
	}
	// Beyond /ext a sender token opens only senderReadRoutes (sendermcp.go).
	for _, p := range []string{"/api/senders", "/pty/", "/api/settings", "/api/peers", "/api/tasks"} {
		if r := ext(t, s, "GET", p, poco, nil); r.status != http.StatusUnauthorized {
			t.Errorf("sender token on %s = %d, want 401", p, r.status)
		}
	}
	// Removed: the token stops at once.
	if err := s.db.RemoveSender(context.Background(), "poco"); err != nil {
		t.Fatal(err)
	}
	if r := ext(t, s, "GET", "/ext/sessions", poco, nil); r.status != http.StatusUnauthorized {
		t.Errorf("removed sender = %d", r.status)
	}
}

// TestExtInput: typed as the operator's input (no header), only on an idle
// prompt, once per ref; recorded with the sender's look and linked to the
// transcript entry it became.
func TestExtInput(t *testing.T) {
	msgFast(t)
	s, d, tok := newTestServer(t)
	ctx := context.Background()
	poco := addSender(t, s, "poco", "ポコ", "#f97316")
	dir := t.TempDir()
	out := filepath.Join(dir, "typed")
	childCmd(t, "cat > "+out)
	tr := filepath.Join(dir, "t.jsonl")
	if err := d.UpsertSession(ctx, &model.Session{SessionID: "s-1", Cwd: dir, Status: model.StatusIdle, TranscriptPath: tr}); err != nil {
		t.Fatal(err)
	}
	x, _, _ := d.GetSession(ctx, "s-1")

	// Not hosted yet.
	if code, r := extInput(t, s, poco, "s-1", map[string]any{"text": "hi"}); code != http.StatusConflict || r.Code != extNotHosted {
		t.Fatalf("not hosted = %d %+v", code, r)
	}
	host(t, s, tok, "s-1", dir)

	// Text rules.
	for _, bad := range []string{"", "/clear", "!ls", "# x", "-p", "a\x1b[Zb"} {
		if code, r := extInput(t, s, poco, "s-1", map[string]any{"text": bad}); code != http.StatusBadRequest {
			t.Errorf("text %.10q = %d %+v", bad, code, r)
		}
	}
	if code, _ := extInput(t, s, poco, "nobody", map[string]any{"text": "hi"}); code != http.StatusNotFound {
		t.Errorf("unknown target = %d", code)
	}
	// require_wait: nothing declared yet.
	if code, r := extInput(t, s, poco, "s-1", map[string]any{"text": "hi", "require_wait": []string{"answer"}}); code != http.StatusConflict || r.Code != extWait {
		t.Fatalf("no declared wait = %d %+v", code, r)
	}
	if err := d.SetWait(ctx, "s-1", model.WaitAnswer, "どちらにしますか"); err != nil {
		t.Fatal(err)
	}
	// A pending approval: never typed.
	if _, err := d.InsertApproval(ctx, &model.Approval{SessionID: "s-1", Tool: "Bash", ToolInput: json.RawMessage(`{}`), Status: model.ApprovalPending}); err != nil {
		t.Fatal(err)
	}
	if code, r := extInput(t, s, poco, "s-1", map[string]any{"text": "進めて", "require_wait": []string{"answer"}}); code != http.StatusConflict || r.Code != extApproval {
		t.Fatalf("during an approval = %d %+v", code, r)
	}
	_ = d.ResolveOldestPendingForTool(ctx, "s-1", "Bash", model.ApprovalApproved)
	// Mid-turn.
	_ = d.UpsertSession(ctx, &model.Session{SessionID: "s-1", Status: model.StatusActive})
	if code, r := extInput(t, s, poco, "s-1", map[string]any{"text": "進めて"}); code != http.StatusConflict || r.Code != extBusy {
		t.Fatalf("mid-turn = %d %+v", code, r)
	}
	_ = d.UpsertSession(ctx, &model.Session{SessionID: "s-1", Status: model.StatusIdle})
	if b, _ := os.ReadFile(out); len(b) > 0 {
		t.Fatalf("typed while blocked: %q", b)
	}

	// The listing says the same.
	var rows []extSession
	r := ext(t, s, "GET", "/ext/sessions?wait=answer,action", poco, nil)
	if err := json.Unmarshal(r.body, &rows); err != nil || len(rows) != 1 || !rows[0].Ready || !rows[0].Hosted || rows[0].Ref != x.Ref() {
		t.Fatalf("ext sessions = %s (%v)", r.body, err)
	}

	// Delivered: by ref, as is — no header, nothing added.
	secret := "ghp_" + strings.Repeat("a1B2", 9)
	text := "A で進めて " + secret
	code, got := extInput(t, s, poco, x.Ref(), map[string]any{"text": text, "require_wait": []string{"answer", "action"}, "ref": "slack:1.2"})
	if code != 200 || got.State != "delivered" {
		t.Fatalf("deliver = %d %+v", code, got)
	}
	typed := waitFile(t, out, secret)
	if strings.Contains(typed, model.MessageMark) || !strings.HasPrefix(typed, "A で進めて") {
		t.Errorf("typed = %q, want the text alone", typed)
	}
	// Retried with the same ref: not typed again.
	code, dup := extInput(t, s, poco, "s-1", map[string]any{"text": text, "ref": "slack:1.2"})
	if code != 200 || dup.State != "duplicate" || dup.ID != got.ID {
		t.Fatalf("retry = %d %+v", code, dup)
	}
	time.Sleep(200 * time.Millisecond)
	if b, _ := os.ReadFile(out); strings.Count(string(b), "A で進めて") != 1 {
		t.Errorf("typed twice: %q", b)
	}

	// The record: the sender's look, redacted text, not linked yet.
	var ins []model.ExtInput
	if r := do(t, s, "GET", "/api/sessions/s-1/inputs", tok, nil); json.Unmarshal(r.body, &ins) != nil || len(ins) != 1 {
		t.Fatalf("inputs = %d %s", r.status, r.body)
	}
	if in := ins[0]; in.Sender != "poco" || in.Label != "ポコ" || in.Color != "#f97316" || strings.Contains(in.Text, secret) || in.EntryUUID != "" {
		t.Errorf("record = %+v", in)
	}

	// Claude writes the prompt to its transcript; the inputs route finds it.
	// An earlier identical prompt (before delivery) is not it.
	before := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)
	after := time.Now().Add(time.Second).UTC().Format(time.RFC3339Nano)
	line := func(uuid, ts, txt string) string {
		b, _ := json.Marshal(map[string]any{"type": "user", "uuid": uuid, "timestamp": ts, "message": map[string]any{"role": "user", "content": txt}})
		return string(b) + "\n"
	}
	if err := os.WriteFile(tr, []byte(line("u-old", before, text)+line("u-other", after, "別のこと")+line("u-new", after, text)), 0o600); err != nil {
		t.Fatal(err)
	}
	if r := do(t, s, "GET", "/api/sessions/s-1/inputs", tok, nil); json.Unmarshal(r.body, &ins) != nil || len(ins) != 1 || ins[0].EntryUUID != "u-new" {
		t.Fatalf("linked = %s", r.body)
	}

	// A sender's look is the operator's edit; the old record keeps its copy.
	if r := do(t, s, "POST", "/api/senders/poco", tok, []byte(`{"color":"#22c55e"}`)); r.status != 200 {
		t.Fatalf("set color = %d %s", r.status, r.body)
	}
	for _, bad := range []string{`{"color":"red"}`, `{}`, `{"label":"` + strings.Repeat("あ", 25) + `"}`} {
		if r := do(t, s, "POST", "/api/senders/poco", tok, []byte(bad)); r.status != http.StatusBadRequest {
			t.Errorf("set %s = %d", bad, r.status)
		}
	}
	if r := do(t, s, "POST", "/api/senders/nobody", tok, []byte(`{"color":"#22c55e"}`)); r.status != http.StatusNotFound {
		t.Errorf("unknown sender = %d", r.status)
	}
	var ss []model.Sender
	if r := do(t, s, "GET", "/api/senders", tok, nil); json.Unmarshal(r.body, &ss) != nil || len(ss) != 1 || ss[0].Color != "#22c55e" || ss[0].LastUsedAt.IsZero() {
		t.Errorf("senders = %s", r.body)
	} else if strings.Contains(string(r.body), "hash") || strings.Contains(string(r.body), "ccdx_") {
		t.Errorf("senders list leaks the token: %s", r.body)
	}

	// Attach off: nothing typed.
	if err := d.SetSetting(ctx, "attach_enabled", "false"); err != nil {
		t.Fatal(err)
	}
	if code, r := extInput(t, s, poco, "s-1", map[string]any{"text": "more", "ref": fmt.Sprint(time.Now().UnixNano())}); code != http.StatusConflict || r.Code != extAttachOff {
		t.Errorf("attach off = %d %+v", code, r)
	}
}
