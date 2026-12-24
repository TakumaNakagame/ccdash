package e2e

import (
	"encoding/json"
	"net/http"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// H4: sessions on two machines talk to each other (0021). Neither started
// the other; the answer goes back to the ref the message named; and a
// message to a machine that is off is kept by the sender's collector and
// arrives once it is back.
func TestFlowTellAcrossHosts(t *testing.T) {
	t.Parallel()
	h := newHub(t)
	a := newStack(t, joined(h, "host-a"))
	b := newStack(t, joined(h, "host-b"))
	for _, s := range []*stack{a, b} {
		h.online(s.deviceID)
		if code, body := h.do(http.MethodPost, "/api/devices/"+s.deviceID+"/peer", map[string]any{"access": "control"}); code/100 != 2 {
			t.Fatalf("peer access: %d %s", code, body)
		}
	}
	var devs []struct{ ID, Letter string }
	h.getJSON("/api/devices", &devs)
	letter := map[string]string{}
	for _, d := range devs {
		letter[d.ID] = d.Letter
	}
	aKey, bKey := a.start(map[string]any{"prompt": "on a"}), b.start(map[string]any{"prompt": "on b"})
	aID, bID := a.sessionOfPTY(aKey), b.sessionOfPTY(bKey)
	ref := func(s *stack, id string) string {
		x, ok := s.sessionByID(id)
		if !ok {
			t.Fatalf("no session %s", id)
		}
		return letter[s.deviceID] + itoa(x.Num)
	}
	aRef, bRef := ref(a, aID), ref(b, bID)
	tell := func(s *stack, key, to, text string) {
		args, _ := json.Marshal(map[string]any{"session": to, "text": text})
		s.input(key, map[string]any{"text": "@mcp tell_session " + string(args), "submit": true})
	}

	tell(a, aKey, bRef, "how is b\n@say b is fine")
	eventually(t, 40*time.Second, "B gets A's message", func() bool {
		tx := b.transcriptText(bID)
		return strings.Contains(tx, "ccdash 伝言") && strings.Contains(tx, "host-a の "+aRef) && strings.Contains(tx, "b is fine")
	})
	tell(b, bKey, aRef, "an answer from b")
	eventually(t, 40*time.Second, "A gets the answer", func() bool {
		tx := a.transcriptText(aID)
		return strings.Contains(tx, "host-b の "+bRef) && strings.Contains(tx, "an answer from b")
	})

	// B's collector goes away; its claude ends with it.
	_ = syscall.Kill(-b.srv.Process.Pid, syscall.SIGTERM)
	_ = b.srv.Wait()
	eventually(t, 20*time.Second, "B offline", func() bool {
		var ds []struct {
			ID     string
			Online bool
		}
		h.getJSON("/api/devices", &ds)
		for _, d := range ds {
			if d.ID == b.deviceID {
				return !d.Online
			}
		}
		return false
	})
	tell(a, aKey, bRef, "read this later")
	eventually(t, 40*time.Second, "A keeps the message", func() bool {
		x, _ := a.sessionByID(aID)
		return x.Undelivered == 1
	})
	srv := exec.Command(b.bin, "server")
	srv.Env, srv.Dir, srv.Stdout, srv.Stderr, srv.SysProcAttr = b.env, b.srv.Dir, b.srvLog, b.srvLog, &syscall.SysProcAttr{Setpgid: true}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	b.srv = srv
	b.waitHealthy()
	eventually(t, 60*time.Second, "B gets it once it is back", func() bool {
		return strings.Contains(b.transcriptText(bID), "read this later")
	})
	eventually(t, 20*time.Second, "A's mark goes", func() bool {
		x, _ := a.sessionByID(aID)
		return x.Undelivered == 0
	})
	if n := strings.Count(b.transcriptText(bID), "read this later"); n != 1 {
		t.Errorf("arrived %d times", n)
	}
}
