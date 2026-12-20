package transcript

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Entries in the shape Claude Code writes them, with made-up contents.
func rec(typ string, kb int) string {
	return fmt.Sprintf(`{"type":%q,"message":{"role":"user","content":[{"type":"text","text":%q}]}}`, typ, padding(kb<<10))
}
func attachment(typ string, kb int) string {
	return fmt.Sprintf(`{"type":"attachment","isSidechain":false,"attachment":{"type":%q,"text":%q}}`, typ, padding(kb<<10))
}
func prompt(text string) string {
	return fmt.Sprintf(`{"type":"user","isSidechain":false,"message":{"role":"user","content":%q}}`, text)
}
func picture(text string, kb int) string {
	return fmt.Sprintf(`{"type":"user","isSidechain":false,"message":{"role":"user","content":[{"type":"text","text":%q},{"type":"image","source":{"type":"base64","media_type":"image/png","data":%q}}]}}`, text, padding(kb<<10))
}
func meta(text string) string {
	return fmt.Sprintf(`{"type":"user","isSidechain":false,"isMeta":true,"message":{"role":"user","content":%q}}`, text)
}
func reply(text string) string {
	return fmt.Sprintf(`{"type":"assistant","isSidechain":false,"message":{"role":"assistant","content":[{"type":"text","text":%q}]}}`, text)
}
func call(id string) string {
	return fmt.Sprintf(`{"type":"assistant","isSidechain":false,"message":{"role":"assistant","content":[{"type":"tool_use","id":%q,"name":"Read","input":{}}]}}`, id)
}
func result(id string, kb int) string {
	return fmt.Sprintf(`{"type":"user","isSidechain":false,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"content":%q}]}}`, id, padding(kb<<10))
}

func readTail(t *testing.T, budget int64, lines ...string) Tail {
	t.Helper()
	p := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tail, err := ReadTail(p, budget)
	if err != nil {
		t.Fatal(err)
	}
	return tail
}

const chatTail = 393216 // the portal's and the Android app's window

// TestReadTailAlwaysShowsSomething: the shapes that left the chat with "no
// messages" while claude worked.
func TestReadTailAlwaysShowsSomething(t *testing.T) {
	results := func(n, kb int) (out []string) {
		for i := range n {
			out = append(out, call(fmt.Sprint(i)), result(fmt.Sprint(i), kb))
		}
		return
	}
	cases := []struct {
		name  string
		lines []string
		want  string // in the returned data
	}{
		// The reported session: a prompt with a screenshot, then Claude
		// Code's records of the request, which repeat it.
		{"screenshot", []string{prompt("the request"), reply("earlier"), picture("look at this", 292), attachment("output_style", 1),
			meta("[Image: source: x]"), rec("api-request-blob", 293), rec("api-request", 2), `{"type":"mode","mode":"normal"}`}, "look at this"},
		{"records only", []string{prompt("the request"), rec("api-request-shape", 300), rec("api-request-blob", 400), attachment("instructions", 500)}, "the request"},
		{"a kind nobody knows yet", []string{prompt("the request"), rec("future-record", 3000)}, "the request"},
		{"one entry over the budget", []string{prompt("the request"), picture("huge", 2000)}, "huge"},
		{"large tool results", append([]string{prompt("the request")}, results(4, 200)...), "the request"},
		{"parallel results after their calls", []string{prompt("the request"), call("a"), call("b"), result("a", 1200), result("b", 1200)}, `"tool_use"`},
		{"subagent entries are not the chat", []string{prompt("the request"), strings.Replace(reply(padding(500<<10)), `"isSidechain":false`, `"isSidechain":true`, 1)}, "the request"},
		{"injected turns are not the chat", []string{prompt("the request"), prompt("<task-notification>" + padding(500<<10))}, "the request"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tail := readTail(t, chatTail, c.lines...)
			if !strings.Contains(string(tail.Data), c.want) {
				t.Errorf("%d bytes without %q", len(tail.Data), c.want)
			}
			if strings.Contains(string(tail.Data), "api-request") {
				t.Error("Claude Code's own records are in the tail")
			}
		})
	}
}

func TestReadTailWhole(t *testing.T) {
	if tail := readTail(t, chatTail, prompt("a"), rec("api-request-blob", 100), reply("b")); !tail.Whole {
		t.Error("everything fits: want Whole")
	}
	if tail := readTail(t, 200, prompt("a"), reply("b"), reply("c")); tail.Whole || strings.Contains(string(tail.Data), `"a"`) {
		t.Errorf("cut tail: whole=%v %s", tail.Whole, tail.Data)
	}
	if tail := readTail(t, chatTail, rec("mode", 0)); len(tail.Data) != 0 || !tail.Whole {
		t.Errorf("nothing was said: whole=%v %s", tail.Whole, tail.Data)
	}
}

// TestReadTailBounded: a long turn of tools doesn't pull the whole file.
func TestReadTailBounded(t *testing.T) {
	lines := []string{prompt("the request")}
	for i := range 100 {
		lines = append(lines, call(fmt.Sprint(i)), result(fmt.Sprint(i), 100))
	}
	if n := len(readTail(t, chatTail, lines...).Data); n > tailReach {
		t.Errorf("tail = %d bytes, want at most %d", n, tailReach)
	}
}
