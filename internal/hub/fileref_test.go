package hub

import (
	"bytes"
	"os"
	"os/exec"
	"regexp"
	"testing"
)

const fileRefRunner = `
const fs = require("fs");
const src = fs.readFileSync(0, "utf8");
const cases = JSON.parse(fs.readFileSync(process.argv[1], "utf8"));
const api = new Function(src + "; return { refLike, proseRefs };")();
let bad = 0;
for (const [s, want] of Object.entries(cases.like)) {
  if (api.refLike(s) !== want) { bad++; console.log("refLike(" + JSON.stringify(s) + ") is not " + want); }
}
for (const c of cases.prose) {
  const got = JSON.stringify(api.proseRefs(c.text).map((f) => [f.at, f.ref]));
  if (got !== JSON.stringify(c.refs)) { bad++; console.log(c.text + " → " + got); }
}
process.exit(bad ? 1 : 0);
`

// TestFileRef: what in a reply the portal asks the session's machine about
// as a possible path. The Android app pins the same cases.
func TestFileRef(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("node is needed in CI to test the portal's file links")
		}
		t.Skip("node not installed")
	}
	app, err := webFS.ReadFile("web/app.js")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?s)// >>> fileref\n(.*?)// <<< fileref`).FindSubmatch(app)
	if m == nil {
		t.Fatal("app.js has no >>> fileref … <<< fileref block")
	}
	cmd := exec.Command(node, "-e", fileRefRunner, "testdata/fileref.json")
	cmd.Stdin = bytes.NewReader(m[1])
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}
