package e2e

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

// TestServeStack is not a check: it stands up the e2e stack — a --no-auth
// hub with one collector joined and fakeclaude as claude — for a client
// tested from outside Go (the Android app's e2e tests), and keeps it up.
// It runs only with CCDASH_E2E_SERVE=<file>: once the stack is up it writes
//
//	{"hub": "http://127.0.0.1:…", "device": "<id>", "work": "<dir sessions start in>"}
//
// to that file, then waits until <file>.stop exists (or 60 minutes pass).
//
//	CCDASH_E2E_SERVE=/tmp/stack.json go test ./internal/e2e/ -run '^TestServeStack$' -timeout 70m &
//	until [ -s /tmp/stack.json ]; do sleep 1; done
//	… run the client's tests against it …
//	touch /tmp/stack.json.stop
//
// With FAKECLAUDE_LOGGED_OUT set, the collector's Claude Code reports
// logged out (until a sign-in through the API goes through).
//
// Each test the client runs starts its own sessions through the hub
// (fakeclaude scripts in the prompt, see docs/e2e.md), as the Playwright
// specs do.
func TestServeStack(t *testing.T) {
	out := os.Getenv("CCDASH_E2E_SERVE")
	if out == "" {
		t.Skip("set CCDASH_E2E_SERVE=<file> to stand the stack up for an outside client")
	}
	h := newHub(t)
	var opts []stackOpt
	if os.Getenv("FAKECLAUDE_LOGGED_OUT") != "" {
		// A logged-out machine, for a client's sign-in-again tests.
		opts = append(opts, withEnv("FAKECLAUDE_LOGGED_OUT=1"))
	}
	s := newStack(t, append(opts, joined(h, "e2e-device"))...)
	h.online(s.deviceID)
	// collector + sender_token: an outside sender ("poco", label ポコ) for
	// a client's test of how a relayed input looks (0013).
	b, _ := json.Marshal(map[string]string{"hub": h.url, "device": s.deviceID, "work": s.work(),
		"collector": s.url(""), "sender_token": senderToken(t, s, "poco", "ポコ", "#f97316")})
	if err := os.WriteFile(out+".tmp", b, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(out+".tmp", out); err != nil {
		t.Fatal(err)
	}
	t.Logf("stack up: %s", b)
	deadline := time.Now().Add(60 * time.Minute)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(out + ".stop"); err == nil {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
}
