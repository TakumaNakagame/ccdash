package hub

import (
	"bytes"
	"os"
	"os/exec"
	"regexp"
	"testing"
)

const codexPromptRunner = `
const fs = require("fs");
const api = new Function(fs.readFileSync(0, "utf8") + "; return codexPrompt;")();
const cases = JSON.parse(fs.readFileSync(process.argv[1], "utf8"));
let bad = 0;
for (const c of cases) {
  const p = api(c.rows);
  const got = p && { kind: p.kind, labels: p.options.map((o) => o.label), keys: p.options.map((o) => o.keys) };
  const want = c.want && { kind: c.want.kind, labels: c.want.labels, keys: c.want.keys };
  if (JSON.stringify(got) !== JSON.stringify(want)) { bad++; console.log(c.name + "\n  got  " + JSON.stringify(got) + "\n  want " + JSON.stringify(want)); }
  else if (p && !p.context.includes(c.want.has)) { bad++; console.log(c.name + ": the card lacks " + c.want.has + "\n" + p.context); }
}
process.exit(bad ? 1 : 0);
`

// TestCodexPrompt runs app.js's reading of Codex's dialogs under node, on
// screens of Codex 0.179.0. The Android app runs the same cases.
func TestCodexPrompt(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("node is needed in CI")
		}
		t.Skip("node not installed")
	}
	app, err := webFS.ReadFile("web/app.js")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?s)// >>> codexprompt\n(.*?)// <<< codexprompt`).FindSubmatch(app)
	if m == nil {
		t.Fatal("app.js has no >>> codexprompt … <<< codexprompt block")
	}
	cmd := exec.Command(node, "-e", codexPromptRunner, "testdata/codexprompt.json")
	cmd.Stdin = bytes.NewReader(m[1])
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}
