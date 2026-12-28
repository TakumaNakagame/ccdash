package server

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/attach"
	"github.com/TakumaNakagame/ccdash/internal/model"
)

// liveEntry runs a shell one-liner that draws screen and then records what is
// typed into it, raw, in the returned file.
func liveEntry(t *testing.T, agent, screen string) (*ptyEntry, string) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "typed")
	sess := attach.New(exec.Command("sh", "-c", `stty raw -echo; printf '`+screen+`'; exec cat > "$0"`, log))
	e := newPTYEntry(sess, "test", 60, 8)
	e.agent = agent
	if err := sess.Start(); err != nil {
		t.Fatal(err)
	}
	e.startPumps()
	t.Cleanup(func() { _ = sess.Close() })
	time.Sleep(300 * time.Millisecond) // the screen drawn, the tty raw
	return e, log
}

func typed(t *testing.T, path string, want string) string {
	t.Helper()
	var got string
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		b, _ := os.ReadFile(path)
		if got = string(b); got == want {
			break
		}
	}
	return got
}

func shortChecks(t *testing.T) {
	c, r := unsentCheck, unsentRetry
	unsentCheck, unsentRetry = 100*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { unsentCheck, unsentRetry = c, r })
}

// Codex takes a quick burst of keys and Enter for a paste and keeps the text
// (2026-12-28): ccdash pastes, presses Enter again on a composer that still
// holds it, then flags the session.
func TestCodexSendStuck(t *testing.T) {
	shortChecks(t)
	e, log := liveEntry(t, model.AgentCodex, `\n› hello world\n\n  gpt default · ~/w\n`)
	flagged := make(chan string, 1)
	e.unsent = func(text string) { flagged <- text }
	if !e.typeInto("", "hello world", false, true) {
		t.Fatal("typeInto: child gone")
	}
	want := "\x1b[200~hello world\x1b[201~\r\r"
	if got := typed(t, log, want); got != want {
		t.Errorf("typed %q, want %q (a paste, Enter, one more Enter)", got, want)
	}
	select {
	case text := <-flagged:
		if text != "hello world" {
			t.Errorf("flagged %q", text)
		}
	case <-time.After(3 * time.Second):
		t.Error("a composer that kept the text wasn't flagged")
	}
}

func TestCodexSendWent(t *testing.T) {
	shortChecks(t)
	e, log := liveEntry(t, model.AgentCodex, `\n› Ask Codex to do anything\n\n  gpt default · ~/w\n`)
	e.unsent = func(string) { t.Error("flagged a prompt that went") }
	e.typeInto("", "hello world", false, true)
	time.Sleep(500 * time.Millisecond)
	if got := typed(t, log, "\x1b[200~hello world\x1b[201~\r"); got != "\x1b[200~hello world\x1b[201~\r" {
		t.Errorf("typed %q: one paste and one Enter", got)
	}
}

// Claude Code is typed into as before: one line raw, then Enter.
func TestClaudeTypeUnchanged(t *testing.T) {
	e, log := liveEntry(t, "", `❯ \n`)
	e.typeInto("", "hello world", false, true)
	if got := typed(t, log, "hello world\r"); got != "hello world\r" {
		t.Errorf("typed %q", got)
	}
}

// The flag goes on every session id the PTY is registered under.
func TestFlagUnsent(t *testing.T) {
	s, d, _ := newTestServer(t)
	ctx := context.Background()
	if err := d.UpsertSession(ctx, &model.Session{SessionID: "cx-1", Status: model.StatusIdle, Agent: model.AgentCodex}); err != nil {
		t.Fatal(err)
	}
	e := &ptyEntry{}
	s.ptyMu.Lock()
	s.ptyMap["pid-1"], s.ptyMap["cx-1"] = e, e
	s.ptyMu.Unlock()
	s.flagUnsent(e, "  B1460への連絡はもうしなくていいよ\naaa")
	x, _, _ := d.GetSession(ctx, "cx-1")
	if x.Attention != model.AttentionNeedsYou || x.AttentionReason != "未送信: B1460への連絡はもうしなくていいよ" {
		t.Errorf("attention %q %q", x.Attention, x.AttentionReason)
	}
}
