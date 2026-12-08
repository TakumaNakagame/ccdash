package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// webDir is the Playwright project (e2e/web).
func webDir() string {
	_, here, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(here), "..", "..", "e2e", "web")
}

// TestWebPortal runs the Playwright specs in e2e/web against a hub with
// this stack joined. Each spec starts its own sessions through the hub
// (fakeclaude scripts in the prompt) and acts like the operator in a
// browser.
// The sign-in spec gets a machine of its own — a second hub with a
// collector whose claude is logged out (FAKECLAUDE_LOGGED_OUT=1) — because
// signing in changes the machine's state for every other spec
// (CCDASH_LOGIN_HUB / CCDASH_LOGIN_DEV).
// Needs `npm ci` in e2e/web (and its browser); skipped without it unless
// CCDASH_E2E_WEB=1 (CI), where that is a failure.
//
// The web specs are sharded by Playwright itself (CCDASH_WEB_SHARD=i/n →
// --shard) and run with PW_WORKERS workers (default 4): every spec makes
// its own sessions, so they don't collide.
func TestWebPortal(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("e2e: skipped with -short")
	}
	if _, err := os.Stat(filepath.Join(webDir(), "node_modules", "@playwright", "test")); err != nil {
		if os.Getenv("CCDASH_E2E_WEB") == "1" {
			t.Fatal("e2e/web has no node_modules: run npm ci there")
		}
		t.Skip("e2e/web: run `npm ci` there (and `npx playwright install chromium`) to include the portal")
	}
	h := newHub(t)
	s := newStack(t, joined(h, "web-dev"))
	h.online(s.deviceID)
	lh := newHub(t)
	ls := newStack(t, joined(lh, "web-login"), withEnv("FAKECLAUDE_LOGGED_OUT=1"))
	lh.online(ls.deviceID)

	senderTok := senderToken(t, s, "poco", "ポコ", "#f97316")
	senderToken(t, s, "grok", "Grok", "#3b82f6") // edited by the senders dialog spec

	args := []string{"playwright", "test", "--reporter=line"}
	if sh := os.Getenv("CCDASH_WEB_SHARD"); sh != "" {
		args = append(args, "--shard="+sh)
	}
	cmd := exec.Command("npx", args...)
	cmd.Dir = webDir()
	cmd.Env = append(os.Environ(),
		"CCDASH_HUB="+h.url, "CCDASH_DEV="+s.deviceID, "CCDASH_WORK="+s.work(),
		"CCDASH_LOGIN_HUB="+lh.url, "CCDASH_LOGIN_DEV="+ls.deviceID,
		"CCDASH_COLLECTOR="+s.url(""), "CCDASH_SENDER_TOKEN="+senderTok,
	)
	out, err := cmd.CombinedOutput()
	t.Logf("playwright:\n%s", tail(string(out), 6000))
	if err != nil {
		t.Fatalf("playwright: %v", err)
	}
}

// senderToken registers an outside sender on the stack's machine
// (`ccdash sender add`) and returns its token.
func senderToken(t *testing.T, s *stack, name, label, color string) string {
	t.Helper()
	for _, line := range strings.Split(s.ccdash("sender", "add", name, "--label", label, "--color", color), "\n") {
		if strings.HasPrefix(line, "ccdx_") {
			return strings.TrimSpace(line)
		}
	}
	t.Fatal("ccdash sender add printed no token")
	return ""
}
