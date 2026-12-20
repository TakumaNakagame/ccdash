package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Keys as the terminal sends them.
const (
	keyCtrlT    = "\x14"
	keyCtrlBrkt = "\x1d" // ctrl+]: focus / leave the live pane
	keyEsc      = "\x1b"
	focusIn     = "\x1b[I" // focus reporting (the TUI turns it on)
	focusOut    = "\x1b[O"
)

// seeWithin is see with a shorter wait, reporting instead of failing.
func (p *tuiProc) seeWithin(d time.Duration, what string) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if strings.Contains(p.screen(), what) {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

// settingsFooter is the settings page's key legend (its title scrolls away
// on a long page; the footer stays).
const settingsFooter = "space toggle · enter edit · esc back"

// settingsTo opens the settings page (`,`) and moves its cursor (▶) to the
// row labelled label (from the dashboard, or on the page already).
func (p *tuiProc) settingsTo(label string) {
	p.t.Helper()
	if !strings.Contains(p.screen(), settingsFooter) {
		p.press(",")
	}
	p.see(settingsFooter)
	// The system rows (Update / Restart ccdash) are at the end.
	p.press("G")
	for i := 0; i < 3; i++ {
		if strings.Contains(p.screen(), "▶ "+label) {
			return
		}
		p.press("k")
	}
	p.press("g")
	for i := 0; i < 80; i++ {
		if strings.Contains(p.screen(), "▶ "+label) {
			return
		}
		p.press("j")
	}
	p.t.Fatalf("settings row %q not reached", label)
}

// apiSettings is GET /api/settings: every key with its stored value.
func (s *stack) apiSettings() map[string]string {
	s.t.Helper()
	var out map[string]string
	s.getJSON("/api/settings", &out)
	return out
}

// TUI-7 (seen): a session that ended a turn is NEW until the operator has
// looked at it: the selected row becomes seen only after the dwell, and
// only while the terminal has focus.
func TestTUISeen(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	// Activity is kept in whole seconds: end the turn a second after the
	// row was made, or it counts as seen already.
	_, id := s.idleSession("tui seen me\n@sleep 1500ms\n@say looked at", nil)
	eventually(t, 10*time.Second, "unseen before the TUI", func() bool {
		r := s.rawSession(id)
		return r != nil && r["unseen"] == true
	})
	tui := s.openTUI()
	tui.press(focusOut) // the operator looks elsewhere
	tui.selectRow("tui seen me")
	time.Sleep(4500 * time.Millisecond) // past seenDwell (3 s)
	if r := s.rawSession(id); r == nil || r["unseen"] != true {
		t.Fatalf("became seen while the terminal had no focus: %v", r)
	}
	tui.press(focusIn)
	eventually(t, 15*time.Second, "seen after the dwell with focus", func() bool {
		r := s.rawSession(id)
		return r != nil && r["unseen"] != true
	})
}

// TUI-8 (screen-prompts): a question on a hosted claude's screen shows in
// the live right pane; focusing it (ctrl+]) and pressing the option's
// digit answers it.
func TestTUIScreenPrompt(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	key := s.start(map[string]any{"prompt": "tui ask\n@question Pick a fruit?|Apple|Banana\n@say picked in tui"})
	id := s.sessionOfPTY(key)
	eventually(t, 20*time.Second, "needs you from the screen", func() bool {
		r, _ := s.sessionByID(id)
		return r.Attention == "needs_you"
	})
	tui := s.openTUI()
	tui.selectRow("tui ask")
	tui.see("Pick a fruit?", "2. Banana")
	tui.press(keyCtrlBrkt)
	tui.press("2")
	eventually(t, 20*time.Second, "answered Banana", func() bool {
		tx := s.transcriptText(id)
		return strings.Contains(tx, "picked in tui") && strings.Contains(tx, `"Banana"`)
	})
	tui.see("answered Banana")
	tui.press(keyCtrlBrkt)
}

// TUI-9 (pty): `n` opens the directory picker; enter on a directory starts
// a hosted claude there whose live pane takes the keyboard, and what is
// typed becomes its first prompt and its row.
func TestTUINewSession(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	tui := s.openTUI()
	tui.press("n")
	tui.see("~/")
	tui.press("work/")
	tui.press("\r")
	eventually(t, 20*time.Second, "a hosted claude", func() bool {
		var list []ptyEntry
		s.getJSON("/pty/", &list)
		for _, e := range list {
			if e.Alive {
				return true
			}
		}
		return false
	})
	tui.see("fakeclaude ")         // its screen in the live pane
	tui.press("tui spawned via n") // the live pane has the keyboard
	tui.press("\r")
	var id string
	eventually(t, 20*time.Second, "the new session's row", func() bool {
		for _, r := range s.sessions() {
			if r.Title == "tui spawned via n" && r.Cwd == s.work() {
				id = r.SessionID
				return true
			}
		}
		return false
	})
	eventually(t, 20*time.Second, "claude answered", func() bool {
		return strings.Contains(s.transcriptText(id), "ok: tui spawned via n")
	})
	tui.press(keyCtrlBrkt)
	tui.see("tui spawned via n")
}

// TUI-10 (titles): ctrl+t, then y, titles the selected session with
// claude -p; the row shows the generated title.
func TestTUITitles(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	_, id := s.idleSession("tui title me", nil)
	r, _ := s.sessionByID(id)
	tui := s.openTUI()
	tui.selectRow("tui title me")
	tui.press(keyCtrlT)
	tui.see("generate titles with claude -p")
	tui.press("y")
	want := fmt.Sprintf("fake title %d", r.Num)
	eventually(t, 30*time.Second, "generated title stored", func() bool {
		raw := s.rawSession(id)
		return raw != nil && raw["gen_title"] == want
	})
	tui.press(keyEsc) // the search was for the old title
	tui.see(want)
}

// TUI-11 (common-brief): the TUI has no editor for the common notes; the
// operator writes them with `ccdash brief common` (the TUI's CLI), and the
// collector serves what was written (GET /api/brief-common, what the portal
// and the app read).
func TestTUICommonBrief(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	f := filepath.Join(s.home, "notes.md")
	note := "Run go vet before every commit.\nKeep PRs small."
	if err := os.WriteFile(f, []byte(note), 0o600); err != nil {
		t.Fatal(err)
	}
	s.ccdash("brief", "common", "--set-file", f)
	var got struct {
		Brief string `json:"brief"`
	}
	s.getJSON("/api/brief-common", &got)
	if got.Brief != note {
		t.Fatalf("GET /api/brief-common = %q, want %q", got.Brief, note)
	}
	if out := s.ccdash("brief", "common"); !strings.Contains(out, "Keep PRs small.") {
		t.Errorf("ccdash brief common printed %q", out)
	}
	s.ccdash("brief", "common", "--clear")
	s.getJSON("/api/brief-common", &got)
	if got.Brief != "" {
		t.Errorf("after --clear: %q", got.Brief)
	}
}

// openRestartWindow opens settings → Restart ccdash and waits for the
// window to offer the button labelled want (the TUI learns whether the
// collector can restart itself from a poll every 3 s).
func (p *tuiProc) openRestartWindow(want string) {
	p.t.Helper()
	p.settingsTo("Restart ccdash")
	for i := 0; i < 8; i++ {
		p.press("\r")
		if p.seeWithin(1500*time.Millisecond, want) {
			return
		}
		p.press("n") // close; the state comes with the next poll
		time.Sleep(time.Second)
	}
	p.t.Fatalf("restart window without %q", want)
}

// TUI-12 (restart): Restart ccdash → When idle with a busy hosted session
// schedules the restart (a word in the header; the window names what it waits for); Cancel
// schedule drops it; Restart now restarts this stack's collector, which
// resumes the hosted session, and the TUI comes back by itself.
func TestTUIRestart(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	key := s.start(map[string]any{"prompt": "tui busy one\n@sleep 50s\n@say woke"})
	id := s.sessionOfPTY(key)
	r, _ := s.sessionByID(id)
	tui := s.openTUI()
	tui.openRestartWindow("When idle")
	tui.press("w")
	tui.see("restart: 1 waiting")
	var st struct {
		Pending bool `json:"pending"`
	}
	s.getJSON("/api/restart", &st)
	if !st.Pending {
		t.Fatalf("GET /api/restart: not pending after When idle")
	}
	tui.openRestartWindow("Cancel schedule")
	tui.see(fmt.Sprintf("#%d Working", r.Num), "cut off mid-work") // the reason translated (i18n.Reason)
	tui.press("x")
	tui.see("scheduled restart cancelled")
	eventually(t, 10*time.Second, "mark gone", func() bool {
		return !strings.Contains(tui.screen(), "restart: 1 waiting")
	})
	s.getJSON("/api/restart", &st)
	if st.Pending {
		t.Fatalf("GET /api/restart: still pending after Cancel schedule")
	}

	// Restart now: the TUI quits, restarts the collector, re-execs itself.
	pid := s.srv.Process.Pid
	hostedPID := func() int {
		// The collector is away for a moment: no s.do, which fails the test.
		req, _ := http.NewRequest(http.MethodGet, s.url("/pty/"), nil)
		req.Header.Set("X-Ccdash-Token", s.token)
		resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		if err != nil {
			return 0
		}
		defer resp.Body.Close()
		var list []ptyEntry
		_ = json.NewDecoder(resp.Body).Decode(&list)
		for _, e := range list {
			if e.Key == id && e.Alive {
				return e.PID
			}
		}
		return 0
	}
	before := hostedPID()
	if before == 0 {
		t.Fatalf("session %s not hosted before the restart", id)
	}
	tui.openRestartWindow("Restart now")
	tui.press("y")
	eventually(t, 40*time.Second, "the hosted session resumed by the new collector", func() bool {
		p := hostedPID()
		return p != 0 && p != before
	})
	if s.srv.Process.Pid != pid {
		t.Fatalf("collector pid changed")
	}
	// The new PTY (its shell) shows before claude in it has logged its
	// arguments: wait for them.
	eventually(t, 10*time.Second, "claude --resume "+id, func() bool {
		a, _ := os.ReadFile(s.argsLog)
		return strings.Contains(string(a), `"--resume","`+id+`"`)
	})
	// The re-exec'd TUI draws again against the restarted collector: its
	// live pane mirrors the resumed claude, now at its prompt (❯) — the old
	// one was mid-turn and never drew it.
	tui.see("tui busy one", "help", "❯")
	if strings.Contains(tui.screen(), "restart: 1 waiting") {
		t.Errorf("restart band after the restart")
	}
}

// TUI-13 (update): the settings page shows the running version; Update
// channel cycles and is stored where the update check reads it; Update
// ccdash on this (dev) build says how to update instead of reaching
// GitHub.
func TestTUIUpdate(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	tui := s.openTUI()
	tui.settingsTo("Update channel")
	tui.press("\r")
	eventually(t, 10*time.Second, "update_channel = dev", func() bool {
		return s.apiSettings()["update_channel"] == "dev"
	})
	tui.settingsTo("Update ccdash")
	tui.see("Version", "dev")
	tui.press("\r")
	tui.see("dev build: update with git pull")
}

// TUI-14 (usage): the header shows today's API-price estimate once a
// session's transcript has token usage.
func TestTUIUsage(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	_, id := s.idleSession("tui usage\n@say some words for the usage count", map[string]any{"model": "claude-opus-5-5"})
	eventually(t, 20*time.Second, "usage counted", func() bool {
		code, b := s.do(http.MethodGet, "/api/sessions/"+id+"/usage", nil)
		return code == 200 && strings.Contains(string(b), "output")
	})
	tui := s.openTUI()
	tui.see("today $")
}

// TUI-15 (settings): `,` opens settings; enter on an enum cycles it, and
// the value is stored where every client reads it (GET /api/settings).
func TestTUISettings(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	if v := s.apiSettings()["default_effort"]; v != "" {
		t.Fatalf("default_effort starts as %q", v)
	}
	tui := s.openTUI()
	tui.settingsTo("Default effort")
	tui.press("\r")
	eventually(t, 10*time.Second, "default_effort = low", func() bool {
		return s.apiSettings()["default_effort"] == "low"
	})
	tui.see("low")
	tui.press(keyEsc)
	tui.see("help")
}
