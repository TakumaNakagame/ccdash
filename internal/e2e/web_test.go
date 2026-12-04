package e2e

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// webDir is the Playwright project (e2e/web).
func webDir() string {
	_, here, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(here), "..", "..", "e2e", "web")
}

// TestWebPortal sets sessions up in the states the portal has to handle,
// then runs the Playwright specs in e2e/web against the hub, which act like
// the operator in a browser; afterwards the collector side is checked.
// Needs `npm ci` in e2e/web (and its browser); skipped without it unless
// CCDASH_E2E_WEB=1 (CI), where that is a failure.
func TestWebPortal(t *testing.T) {
	t.Parallel()
	if _, err := os.Stat(filepath.Join(webDir(), "node_modules", "@playwright", "test")); err != nil {
		if os.Getenv("CCDASH_E2E_WEB") == "1" {
			t.Fatal("e2e/web has no node_modules: run npm ci there")
		}
		t.Skip("e2e/web: run `npm ci` there (and `npx playwright install chromium`) to include the portal")
	}
	h := newHub(t)
	s := newStack(t, joined(h, "web-dev"))
	h.online(s.deviceID)

	ap := s.sessionOfPTY(s.start(map[string]any{"prompt": "needs approval\n@perm Bash {\"command\":\"make deploy\",\"description\":\"本番に出す\"}\n@say deploy finished"}))
	askKey := s.start(map[string]any{"prompt": "needs an answer\n@question Which color?|Red|Blue\n@say got the answer"})
	ask := s.sessionOfPTY(askKey)
	chatKey := s.start(map[string]any{"prompt": "plain chat\n@say hello from claude", "project": "web-e2e"})
	chat := s.sessionOfPTY(chatKey)

	eventually(t, 20*time.Second, "approval pending", func() bool {
		r, _ := s.sessionByID(ap)
		return r.PendingCount > 0 || r.Attention == "needs_you"
	})
	eventually(t, 20*time.Second, "question on screen", func() bool {
		_, b := s.do(http.MethodGet, "/pty/"+askKey+"/text", nil)
		return strings.Contains(string(b), "Which color?")
	})
	eventually(t, 20*time.Second, "chat idle", func() bool {
		r, _ := s.sessionByID(chat)
		return r.Status == "idle"
	})

	cmd := exec.Command("npx", "playwright", "test", "--reporter=line")
	cmd.Dir = webDir()
	cmd.Env = append(os.Environ(),
		"CCDASH_HUB="+h.url, "CCDASH_DEV="+s.deviceID,
		"CCDASH_S_APPROVE="+ap, "CCDASH_S_ASK="+ask, "CCDASH_S_CHAT="+chat,
	)
	out, err := cmd.CombinedOutput()
	t.Logf("playwright:\n%s", tail(string(out), 6000))
	if err != nil {
		t.Fatalf("playwright: %v", err)
	}

	// What the clicks did on the collector's side.
	for _, c := range []struct{ id, want string }{
		{ap, "deploy finished"}, {ask, "got the answer"}, {chat, "typed from the browser"},
	} {
		if tx := s.transcriptText(c.id); !strings.Contains(tx, c.want) {
			t.Errorf("session %s: transcript lacks %q", c.id, c.want)
		}
	}
	if tx := s.transcriptText(ask); !strings.Contains(tx, `"Blue"`) {
		t.Errorf("the question was not answered Blue")
	}
}
