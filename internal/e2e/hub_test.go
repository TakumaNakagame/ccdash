package e2e

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// H1: everything the portal and the Android app do to a session goes
// browser → hub → tunnel → collector → claude: start it, see it in the
// device's list and on the board, approve its tool call, type into it,
// mark it seen.
func TestFlowThroughHub(t *testing.T) {
	t.Parallel()
	h := newHub(t)
	s := newStack(t, joined(h, "dev-a"))
	h.online(s.deviceID)
	dev := "/api/d/" + s.deviceID

	code, b := h.do(http.MethodPost, dev+"/pty/start", map[string]any{
		"cwd":    s.work(),
		"prompt": "via hub\n@perm Bash {\"command\":\"make deploy\",\"description\":\"deploy\"}\n@say deployed",
	})
	if code != 200 {
		t.Fatalf("start through hub: %d %s", code, b)
	}
	var started struct {
		PtyKey string `json:"ptyKey"`
	}
	_ = json.Unmarshal(b, &started)
	id := s.sessionOfPTY(started.PtyKey)

	// The approval is held and shows on the hub's board as needing you.
	var apID int64
	eventually(t, 20*time.Second, "approval visible through the hub", func() bool {
		var aps []struct {
			ID        int64  `json:"id"`
			SessionID string `json:"session_id"`
		}
		h.getJSON(dev+"/api/approvals", &aps)
		for _, a := range aps {
			if a.SessionID == id {
				apID = a.ID
				return true
			}
		}
		return false
	})
	eventually(t, 20*time.Second, "board lists it under needs_you", func() bool {
		var board map[string][]struct {
			Session struct {
				SessionID string `json:"session_id"`
			} `json:"session"`
		}
		h.getJSON("/api/board", &board)
		for _, c := range board["needs_you"] {
			if c.Session.SessionID == id {
				return true
			}
		}
		return false
	})
	if code, b := h.do(http.MethodPost, dev+"/approvals/"+itoa(apID)+"/decide", map[string]any{"behavior": "allow"}); code/100 != 2 {
		t.Fatalf("decide through hub: %d %s", code, b)
	}
	eventually(t, 15*time.Second, "claude goes on", func() bool {
		return strings.Contains(s.transcriptText(id), "deployed")
	})

	// Typing (the chat's composer) through the hub.
	if code, b := h.do(http.MethodPost, dev+"/pty/"+started.PtyKey+"/input", map[string]any{"text": "next\n@say typed via hub", "submit": true}); code/100 != 2 {
		t.Fatalf("input through hub: %d %s", code, b)
	}
	eventually(t, 15*time.Second, "typed prompt answered", func() bool {
		return strings.Contains(s.transcriptText(id), "typed via hub")
	})

	// The device's session list through the hub, and seen.
	eventually(t, 10*time.Second, "unread in the hub's list", func() bool {
		var rows []session
		h.getJSON(dev+"/api/sessions", &rows)
		for _, r := range rows {
			if r.SessionID == id {
				return r.Unseen
			}
		}
		return false
	})
	if code, b := h.do(http.MethodPost, dev+"/api/sessions/"+id+"/seen", map[string]any{}); code/100 != 2 {
		t.Fatalf("seen through hub: %d %s", code, b)
	}
	eventually(t, 10*time.Second, "seen through the hub", func() bool {
		r, _ := s.sessionByID(id)
		return !r.Unseen
	})
}

// H2: two machines on one hub. A session on A reads B's sessions through
// `ccdash mcp` once the operator gives A peer access, and the rows name
// their host.
func TestFlowMultiHost(t *testing.T) {
	t.Parallel()
	h := newHub(t)
	a := newStack(t, joined(h, "host-a"))
	b := newStack(t, joined(h, "host-b"))
	h.online(a.deviceID)
	h.online(b.deviceID)
	if code, body := h.do(http.MethodPost, "/api/devices/"+a.deviceID+"/peer", map[string]any{"access": "read"}); code/100 != 2 {
		t.Fatalf("peer access: %d %s", code, body)
	}

	bKey := b.start(map[string]any{"prompt": "work on b\n@say b here"})
	bID := b.sessionOfPTY(bKey)

	aKey := a.start(map[string]any{"prompt": "look around\n@mcp list_sessions {}"})
	aID := a.sessionOfPTY(aKey)
	eventually(t, 30*time.Second, "A's list_sessions shows B's session", func() bool {
		return strings.Contains(a.transcriptText(aID), bID)
	})
	tx := a.transcriptText(aID)
	if !strings.Contains(tx, "host-b") {
		t.Errorf("B's rows don't name their host:\n%s", tail(tx, 2000))
	}
}

// H3: a newly joined collector keeps its tunnel: no drop once the hub's
// letter and name are written into hub.json (it used to close ~10 s after
// the first connection).
func TestFlowTunnelStaysUp(t *testing.T) {
	t.Parallel()
	h := newHub(t)
	s := newStack(t, joined(h, "steady"))
	h.online(s.deviceID)
	time.Sleep(13 * time.Second) // past hubWatch's 10 s check
	if strings.Contains(s.srvLog.String(), "hub: disconnected") {
		t.Errorf("the tunnel dropped after joining:\n%s", tail(s.srvLog.String(), 1000))
	}
	if code, _ := h.do(http.MethodGet, "/api/d/"+s.deviceID+"/api/sessions", nil); code != 200 {
		t.Errorf("device unreachable through the hub: %d", code)
	}
}
