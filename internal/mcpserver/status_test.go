package mcpserver

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A report written before set_status gets the "write nothing more" result;
// a call that comes first (or follows only a short note) gets "write it now".
func TestReportWritten(t *testing.T) {
	report := strings.Repeat("結果をまとめます。", 30)
	prompt := `{"type":"user","message":{"role":"user","content":"やって"}}`
	toolRes := `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}}`
	bash := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{}}]}}`
	text := func(s string) string {
		return `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"` + s + `"}]}}`
	}
	think := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"thinking","thinking":"hm"}]}}`
	status := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"t2","name":"mcp__ccdash__set_status","input":{}}]}}`
	cases := []struct {
		name  string
		lines []string
		want  bool
	}{
		{"report then call", []string{prompt, bash, toolRes, text(report), status}, true},
		{"report, thinking, call", []string{prompt, bash, toolRes, text(report), think, status}, true},
		{"report then call not on disk yet", []string{prompt, bash, toolRes, text(report)}, true},
		{"call first", []string{prompt, bash, toolRes, status}, false},
		{"short note then call", []string{prompt, bash, toolRes, text("再起動を予約します。"), status}, false},
		{"report before another tool", []string{prompt, text(report), bash, toolRes, status}, false},
		{"previous turn's report", []string{text(report), prompt, status}, false},
	}
	dir := t.TempDir()
	for i, c := range cases {
		p := filepath.Join(dir, string(rune('a'+i))+".jsonl")
		if err := os.WriteFile(p, []byte(strings.Join(c.lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := reportWritten(p); got != c.want {
			t.Errorf("%s: reportWritten = %v, want %v", c.name, got, c.want)
		}
	}
	if reportWritten("") || reportWritten(filepath.Join(dir, "missing.jsonl")) {
		t.Error("no transcript must read as not written")
	}
}
