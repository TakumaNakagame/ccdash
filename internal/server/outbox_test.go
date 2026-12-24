package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/hubcfg"
	"github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/store"
)

// TestMessageOnceAndCap: a message sent again under the same uid is taken
// once, and one session can't write another without end.
func TestMessageOnceAndCap(t *testing.T) {
	msgFast(t)
	s, d, tok := newTestServer(t)
	family(t, d, model.StatusIdle)
	post := func(uid string) (int, told) {
		b, _ := json.Marshal(map[string]string{"text": "hi", "from_session": "other-1", "uid": uid})
		r := do(t, s, "POST", "/api/sessions/kid-1/message", tok, b)
		var out told
		_ = json.Unmarshal(r.body, &out)
		return r.status, out
	}
	_, a := post("uid-00000001")
	code, b := post("uid-00000001")
	if code != 200 || a.ID == 0 || b.ID != a.ID || b.State != model.MessageQueued {
		t.Fatalf("sent twice: %+v then %d %+v", a, code, b)
	}
	for i := 1; i < messageMax; i++ {
		if code, _ := post(""); code != 200 {
			t.Fatalf("message %d = %d", i+1, code)
		}
	}
	if code, _ := post(""); code != http.StatusTooManyRequests {
		t.Errorf("message %d = %d, want 429", messageMax+1, code)
	}
	// Somebody else still gets through.
	if code, _ := tell(t, s, tok, "kid-1", "boss-1", "hi"); code != 200 {
		t.Errorf("another sender = %d", code)
	}
}

// TestMailForOutsideSession: a session running outside ccdash collects its
// messages with its own set_status, once; a hosted one gets them typed.
func TestMailForOutsideSession(t *testing.T) {
	msgFast(t)
	s, d, tok := newTestServer(t)
	ctx := context.Background()
	dir := family(t, d, model.StatusIdle)
	_, m := tell(t, s, tok, "kid-1", "boss-1", "外のセッションへ")
	mail := func(id string) store.Mail {
		t.Helper()
		var out store.Mail
		r := do(t, s, "POST", "/api/sessions/"+id+"/mail", tok, nil)
		if r.status != 200 || json.Unmarshal(r.body, &out) != nil {
			t.Fatalf("mail = %d %s", r.status, r.body)
		}
		return out
	}
	got := mail("kid-1")
	if len(got.Messages) != 1 || !strings.HasPrefix(got.Messages[0], model.MessageMark) || !strings.HasSuffix(got.Messages[0], "外のセッションへ") {
		t.Fatalf("mail = %+v", got)
	}
	if delivered(t, d, m.ID) != model.MessageRead || len(mail("kid-1").Messages) != 0 {
		t.Error("handed over twice")
	}
	childCmd(t, "cat > "+filepath.Join(dir, "typed"))
	host(t, s, tok, "kid-1", dir)
	_ = d.UpsertSession(ctx, &model.Session{SessionID: "kid-1", Status: model.StatusActive})
	_, m = tell(t, s, tok, "kid-1", "boss-1", "ターンの途中")
	if len(mail("kid-1").Messages) != 0 || delivered(t, d, m.ID) != "" {
		t.Error("a hosted session's message was taken from its inbox")
	}
}

// TestOutbox: what can't go out waits — while the hub is down, the machine
// is off, or the answer is a gateway error — then goes out once, as the
// session that wrote it; a refusal and a week without luck end it, and the
// sender hears of it once.
func TestOutbox(t *testing.T) {
	s, d, tok := newTestServer(t)
	ctx := context.Background()
	family(t, d, model.StatusIdle)
	online, status := false, http.StatusBadGateway
	var got []map[string]string
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch p := r.URL.Path; {
		case p == "/api/devices":
			_ = json.NewEncoder(w).Encode([]store.HubDevice{{ID: "dev-E", Name: "far", Letter: "E", Online: online}})
		case p == "/api/d/dev-E/api/sessions":
			_ = json.NewEncoder(w).Encode([]model.Session{{SessionID: "far-20", Num: 20}})
		case strings.HasSuffix(p, "/message"):
			if status != 200 {
				http.Error(w, "nope", status)
				return
			}
			var b map[string]string
			_ = json.NewDecoder(r.Body).Decode(&b)
			b["path"] = p
			got = append(got, b)
			_, _ = w.Write([]byte(`{"id":1,"state":"queued"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer hub.Close()
	put := func(ref string) {
		t.Helper()
		b, _ := json.Marshal(store.Outgoing{Tell: store.Tell{Text: "報告です", FromSession: "kid-1", FromRef: "B2", UID: "uid-" + ref + "-0000"}, ToRef: ref})
		if r := do(t, s, "POST", "/api/outbox", tok, b); r.status != 200 {
			t.Fatalf("outbox = %d %s", r.status, r.body)
		}
	}
	waiting := func() int {
		ms, err := d.PendingOutMessages(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return len(ms)
	}
	b, _ := json.Marshal(store.Outgoing{Tell: store.Tell{Text: "x", FromSession: "ghost", UID: "uid-00000000"}, ToRef: "E20"})
	if r := do(t, s, "POST", "/api/outbox", tok, b); r.status != http.StatusForbidden {
		t.Errorf("an unknown sender = %d", r.status)
	}

	put("E20")
	s.sendOutbox(ctx) // not joined
	if err := hubcfg.Save(hubcfg.Config{URL: hub.URL, Token: "ccdh_x"}); err != nil {
		t.Fatal(err)
	}
	s.sendOutbox(ctx) // offline
	online = true
	s.sendOutbox(ctx) // 502
	if waiting() != 1 || len(got) != 0 {
		t.Fatalf("waiting %d, sent %v", waiting(), got)
	}
	ss, _ := d.ListSessions(ctx, false)
	for _, x := range ss {
		if want := map[string]int{"kid-1": 1}[x.SessionID]; x.Undelivered != want {
			t.Errorf("%s: undelivered %d, want %d", x.SessionID, x.Undelivered, want)
		}
	}
	status = 200
	s.sendOutbox(ctx)
	s.sendOutbox(ctx)
	if waiting() != 0 || len(got) != 1 || got[0]["path"] != "/api/d/dev-E/api/sessions/far-20/message" ||
		got[0]["from_session"] != "kid-1" || got[0]["uid"] != "uid-E20-0000" || got[0]["text"] != "報告です" {
		t.Fatalf("waiting %d, sent %v", waiting(), got)
	}

	put("E99")
	put("Z1")
	if _, err := d.InsertOutMessage(ctx, model.OutMessage{UID: "uid-old-0000", FromSession: "kid-1", ToRef: "E20", Text: "x", CreatedAt: time.Now().Add(-outboxKeep - time.Hour)}); err != nil {
		t.Fatal(err)
	}
	s.sendOutbox(ctx)
	var mail store.Mail
	_ = json.Unmarshal(do(t, s, "POST", "/api/sessions/kid-1/mail", tok, nil).body, &mail)
	why := ""
	for _, m := range mail.Failed {
		why += m.ToRef + ": " + m.Error + "\n"
	}
	if len(mail.Failed) != 3 || !strings.Contains(why, "no session E99") || !strings.Contains(why, `no machine "Z"`) || !strings.Contains(why, "a week") {
		t.Errorf("failed = %s", why)
	}
	mail = store.Mail{}
	_ = json.Unmarshal(do(t, s, "POST", "/api/sessions/kid-1/mail", tok, nil).body, &mail)
	if len(mail.Failed) != 0 || len(got) != 1 {
		t.Errorf("told twice: %+v, sent %v", mail.Failed, got)
	}
}
