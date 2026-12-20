package discovery

import (
	"os"
	"path/filepath"
	"testing"
)

func TestInterrupted(t *testing.T) {
	const (
		esc  = `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user for tool use]"}]}}`
		say  = `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"[Request interrupted by user] is what Esc writes"}]}}`
		next = `{"type":"user","message":{"role":"user","content":"go on"}}`
		meta = `{"type":"file-history-snapshot"}`
	)
	for _, c := range []struct {
		why, text string
		want      bool
	}{
		{"stopped", next + "\n" + esc + "\n" + meta + "\n", true},
		{"went on after it", esc + "\n" + next + "\n", false},
		{"claude quoting it", say + "\n", false},
		{"empty", "", false},
	} {
		p := filepath.Join(t.TempDir(), "t.jsonl")
		if err := os.WriteFile(p, []byte(c.text), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := Interrupted(p); got != c.want {
			t.Errorf("%s: %v", c.why, got)
		}
	}
	if Interrupted("/nope") {
		t.Error("a missing file")
	}
}
