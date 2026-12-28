package codex

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const fixture = "testdata/rollout-2026-12-19T16-11-56-01a28d24-9d59-7582-b7b6-c479a2ff4a6b.jsonl"

const (
	rule     = "──────────────────────────────────"
	approval = `› RUNCMD
    ▸ Running touch /tmp/x
  Would you like to run the following command?
  Environment: local
  $ touch /tmp/x
› 1. Yes, proceed (y)
  2. Yes, and don't ask again for commands that start with ` + "`touch /tmp/x`" + ` (p)
  3. No, and tell Codex what to do differently (esc)
  Press enter to confirm or esc to cancel`
	question = `› ASKME
  Question 1/1 (1 unanswered)
  Which color?
  › 1. Red                r
    2. Blue               b
  tab to add notes | enter to submit answer | esc to interrupt`
	hooksReview = `  Hooks need review
  7 hooks are new or changed.
  Hooks can run outside the sandbox after you trust them.
› 1. Review hooks
  2. Trust all and continue
  3. Continue without trusting (hooks won't run)
  enter confirm · esc skip`
	folderTrust = `  Folder access
  /w/web
  Trust this folder? Codex can read, edit, and run files here, subject to your permission settings. Folder
  settings can run code automatically, even without a model request. Continue only if you trust these files.
  Your trust decision will be saved.
› 1. Trust and continue
  2. Back to Agent Command Center
  enter continue · esc back · ^c quit`
	shaded = "▸ Worked for <1s\n• mock reply 1\n\n› Ask Codex to do anything\n\n  gpt-6.3-astra default · /w/web · カットを選んで\n  ← for agents · ? for shortcuts      ⚠ 1 warning · f2 to view"
	idle   = "• done\n  Worked for <1s\n" + rule + "\n› Ask Codex to do anything\n" + rule + "\n  ? for shortcuts"
)

// TestScreens: the screens are Codex 0.179.0's own. Typing is allowed on the
// empty prompt and nothing else — known dialog or not.
func TestScreens(t *testing.T) {
	for name, c := range map[string]struct {
		screen, dialog string
		empty          bool
	}{
		"idle":         {idle, "", true},
		"idle, shaded": {shaded, "", true},
		"no key hint":  {rule + "\n› Ask Codex to do anything\n" + rule, "", false},
		"approval":     {approval, "Would you like to run the following command?", false},
		"question":     {question, "Which color?", false},
		"folder":       {folderTrust, "Trust this folder?", false},
		"hooks":        {hooksReview, "Hooks need review", false},
		"working":      {"• Working (0s • esc to interrupt)\n" + idle, "", false},
		"draft":        {rule + "\n› half a thought\n" + rule, "", false},
		"unknown":      {"Something new\n› 1. Yes\n  2. No", "", false},
		"blank":        {"", "", false},
		"quoted hint":  {"› Ask Codex to do anything\n• you said that\n" + approval, "Would you like to run the following command?", false},
	} {
		rows := strings.Split(c.screen, "\n")
		if got := ComposerEmpty(rows); got != c.empty {
			t.Errorf("%s: ComposerEmpty = %v", name, got)
		}
		if got := Dialog(rows); got != c.dialog {
			t.Errorf("%s: Dialog = %q, want %q", name, got, c.dialog)
		}
	}
}

func TestArgs(t *testing.T) {
	if got, want := Args("", "gpt-6.3-astra", "low", "", "", "hi"), []string{"--no-daemon", "--model", "gpt-6.3-astra", "-c", "model_reasoning_effort=low", "hi"}; !reflect.DeepEqual(got, want) {
		t.Errorf("new: %q", got)
	}
	if got, want := Args("id-1", "", "", `/w/a "b"`, "", "go on"), []string{"resume", "--no-daemon", "-c", `projects={"/w/a \"b\""={trust_level="trusted"}}`, "id-1", "go on"}; !reflect.DeepEqual(got, want) {
		t.Errorf("resume: %q", got)
	}
}

// TestScan: what the list shows, read incrementally — a second scan after
// the file grew sees the new turn, and a subagent's record is no session.
func TestScan(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "sessions", "2026", "12", "19")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, filepath.Base(fixture))
	write := func(p string, b []byte) {
		t.Helper()
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(path, data)
	write(filepath.Join(dir, "rollout-2026-12-19T16-12-00-01a28d24-0000-7582-b7b6-c479a2ff4a6b.jsonl"),
		[]byte(`{"timestamp":"2026-12-19T07:12:13Z","type":"session_meta","payload":{"id":"sub","cwd":"/w","source":{"subagent":{}}}}`+"\n"))
	got, err := Scan(context.Background(), home)
	if err != nil || len(got) != 1 {
		t.Fatalf("scan = %+v, %v", got, err)
	}
	d := got[0]
	prompt, _ := time.Parse(time.RFC3339Nano, "2026-12-19T07:12:13.445Z")
	if d.SessionID != RolloutID(path) || d.Cwd != "/w/web" || d.Title != "カットを選んで" || d.Model != "gpt-6.3-astra" ||
		d.Busy || d.Exec || d.Prompts != 1 || !d.LastPrompt.Equal(prompt) {
		t.Errorf("discovered %+v", d)
	}
	more := `{"timestamp":"2026-12-19T08:00:00Z","type":"event_msg","payload":{"type":"task_started"}}` + "\n"
	write(path, append(data, more+`{"half a line`...))
	if got, _ = Scan(context.Background(), home); len(got) != 1 || !got[0].Busy || got[0].Title != "カットを選んで" {
		t.Errorf("after a new turn: %+v", got)
	}
	if got, err := Scan(context.Background(), t.TempDir()); err != nil || got != nil {
		t.Errorf("no Codex here: %v, %v", got, err)
	}
}

// Screens as x/vt drew them (v0.179.0, 120 columns): a draft Codex took as a
// paste, so the Enter after it only began a new line (the bug of
// 2026-12-28), and the same session once a prompt went.
func TestComposerHolds(t *testing.T) {
	hint := "  GPT-6.3-Astra high · ~/work/w"
	held := []string{"  >_ OpenAI Codex (v0.179.0)", "", rule, "› B1460への連絡はもうしなくていいよ", "aaa", "", rule, hint}
	shaded := []string{"  >_ OpenAI Codex (v0.179.0)", "", "", "› please summarize what you did so far", "in one line", "", hint, "  ← for agents"}
	sent := []string{"", "› hello there", "", "• mock reply 0", "", "  Worked for <1s • 11:56 AM", "", rule, "› Ask Codex to do anything", rule, hint + " · hello there", "  ← for agents · ? for shortcuts"}
	behindDialog := []string{"", "› B1460への連絡はもうしなくていいよ", "", "  Would you like to run the following command?", "  $ touch /tmp/x", "› 1. Yes, proceed (y)", "  2. No (esc)", "  Press enter to confirm or esc to cancel", "", ""}
	for _, c := range []struct {
		name string
		rows []string
		text string
		want bool
	}{
		{"held", held, "B1460への連絡はもうしなくていいよ", true},
		{"held, text with its newline", held, "B1460への連絡はもうしなくていいよ\naaa", true},
		{"held, another text", held, "something else", false},
		{"wrapped draft", shaded, "please summarize what you did so far in one line", true},
		{"sent", sent, "hello there", false},
		{"placeholder", sent, "Ask Codex", false},
		{"history behind a dialog", behindDialog, "B1460への連絡はもうしなくていいよ", false},
		{"empty text", held, "  ", false},
	} {
		if got := ComposerHolds(c.rows, c.text); got != c.want {
			t.Errorf("%s: ComposerHolds = %v, want %v", c.name, got, c.want)
		}
	}
}
