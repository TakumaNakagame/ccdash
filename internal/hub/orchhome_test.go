package hub

import (
	"bytes"
	"os"
	"os/exec"
	"regexp"
	"testing"
)

// orchHomeRunner loads the ">>> orchhome" block of app.js (the 統括 page's
// pure functions) with the few globals it reads stubbed, and checks the
// folded それより前 group, the session search and the link rewrite.
const orchHomeRunner = `
const fs = require("fs");
const src = fs.readFileSync(0, "utf8");
const T = (s, ...a) => s.replace(/\{(\d)\}/g, (_, i) => a[i]);
const ROLE_ORCH = "orchestrator", ROLE_PROJECT_ORCH = "project_orchestrator";
const isProjectOrch = (s) => s.role === ROLE_PROJECT_ORCH;
const childGroup = () => "finished";
const api = new Function("T", "ROLE_ORCH", "isProjectOrch", "childGroup",
  src + "; return { railGroups, railSearch, orchLinkTarget, sessionLinkHash, orchTwin, keepPage, orchParts };")(T, ROLE_ORCH, isProjectOrch, childGroup);
let bad = 0;
const check = (why, got, want) => { if (JSON.stringify(got) !== JSON.stringify(want)) { bad++; console.log(why + "\n  got  " + JSON.stringify(got) + "\n  want " + JSON.stringify(want)); } };
const now = new Date(2026, 11, 21, 18, 0, 0).getTime();
const day = 86400000;
const old = (i) => ({ session_id: "o" + i, num: i, title: "old " + i, last_activity: new Date(now - (3 + i) * day).toISOString() });
const today = { session_id: "t1", num: 100, title: "today", last_activity: new Date(now - 60000).toISOString() };

// Only older sessions (the SLO project in the report): one group, open.
let g = api.railGroups([old(1), old(2), old(3), old(4), old(5)], "", "", now);
check("only それより前: one group", g.map((x) => x.key), ["earlier"]);
check("only それより前: not folded", g[0].folded, false);
check("only それより前: every row shown", g[0].peek, 5);

// Next to today's: folded, yet the newest three show.
g = api.railGroups([today, old(1), old(2), old(3), old(4), old(5)], "", "", now);
check("with 今日: two groups", g.map((x) => x.key), ["today", "earlier"]);
check("with 今日: それより前 folded", g[1].folded, true);
check("with 今日: peek 3", g[1].peek, 3);
check("with 今日: newest first", g[1].rows.slice(0, g[1].peek).map((s) => s.session_id), ["o1", "o2", "o3"]);
g = api.railGroups([today, old(1)], "", "", now);
check("peek never above the rows", g[1].peek, 1);

// Search: every word, newest first, by number too.
const rows = [old(1), old(2), { ...old(3), project: "SLO", title: "SLO アラート" }, today];
check("search by word", api.railSearch(rows, "old").map((s) => s.session_id), ["o1", "o2"]);
check("search two words", api.railSearch(rows, "slo アラート").map((s) => s.session_id), ["o3"]);
check("search by #number", api.railSearch(rows, "#100").map((s) => s.session_id), ["t1"]);
check("empty search", api.railSearch(rows, "  "), []);

// Links: a session's chat stays on the 統括 page; anything else is left alone.
const base = "http://127.0.0.1:9124/#/o/local/abc";
check("hash link", api.orchLinkTarget("#/d/local/s/x1", base), "#/o/local/x1");
check("portal URL", api.orchLinkTarget("http://127.0.0.1:9124/#/d/A/s/x2", base), "#/o/A/x2");
check("other site", api.orchLinkTarget("https://example.com/#/d/A/s/x2", base), "");
// The page in use stays: a chat's terminal and diff, and a fresh spawn, too.
check("diff", api.orchLinkTarget("#/d/local/s/x1/diff", base), "#/o/local/x1/diff");
check("terminal", api.orchLinkTarget("#/d/local/s/x1/term", base), "#/o/local/x1/term");
check("spawn", api.orchLinkTarget("#/d/local/p/pid-4", base), "#/o/local/p/pid-4");
check("spawn terminal", api.orchLinkTarget("#/d/local/p/pid-4/term", base), "#/o/local/p/pid-4/term");
check("spawn diff (none)", api.orchLinkTarget("#/d/local/p/pid-4/diff", base), "");
check("host page", api.orchLinkTarget("#/d/local", base), "");
check("session list", api.orchLinkTarget("#/s", base), "");
// keepPage: only while the 統括 page is the one in use.
check("keep on 統括", api.keepPage("#/d/A/s/x1/term", "o"), "#/o/A/x1/term");
check("keep on the list", api.keepPage("#/d/A/s/x1/term", "d"), "");
check("a tab switches", api.keepPage("#/s", "o"), "");
check("a host's list switches", api.keepPage("#/d/A", "o"), "");
check("already 統括", api.keepPage("#/o/A/x1", "o"), "");
// orchParts reads every 統括 address.
check("parts chat", api.orchParts(["o", "A", "x1"]), { id: "A", sid: "x1", key: "", sub: "" });
check("parts term", api.orchParts(["o", "A", "x1", "term"]), { id: "A", sid: "x1", key: "", sub: "term" });
check("parts spawn", api.orchParts(["o", "A", "p", "pid-4", "term"]), { id: "A", key: "pid-4", sid: "", sub: "term" });
check("parts rail", api.orchParts(["o"]), { id: "", sid: "", key: "", sub: "" });
// <hub>/s/<id> links (ccdash mcp's url) once the device is located.
check("/s/ link on 統括", api.sessionLinkHash("local", "x1", "#/o/local/abc"), "#/o/local/x1");
check("/s/ link on 統括 home", api.sessionLinkHash("local", "x1", "#/o"), "#/o/local/x1");
check("/s/ link elsewhere", api.sessionLinkHash("local", "x1", "#/"), "#/d/local/s/x1");
check("/s/ link, no hash", api.sessionLinkHash("local", "x1", ""), "#/d/local/s/x1");
// A notification / #/go / a fresh window: the page this browser used last.
check("go, 統括 used last", api.sessionLinkHash("A", "x1", "", "o"), "#/o/A/x1");
check("go, list used last", api.sessionLinkHash("A", "x1", "", "d"), "#/d/A/s/x1");
check("from home, 統括 used last", api.sessionLinkHash("A", "x1", "#/", "o"), "#/o/A/x1");
check("from tasks, 統括 used last", api.sessionLinkHash("A", "x1", "#/tasks", "o"), "#/o/A/x1");
check("from the list, 統括 used last", api.sessionLinkHash("A", "x1", "#/s", "o"), "#/d/A/s/x1");
check("from a chat, 統括 used last", api.sessionLinkHash("A", "x1", "#/d/A/s/y", "o"), "#/d/A/s/x1");
check("from 統括, list used last", api.sessionLinkHash("A", "x1", "#/o/A/y", "d"), "#/o/A/x1");
check("escaped", api.sessionLinkHash("A b", "x/1", "", "o"), "#/o/A%20b/x%2F1");
process.exit(bad ? 1 : 0);
`

func TestOrchHome(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("node is needed in CI")
		}
		t.Skip("node not installed")
	}
	app, _ := webFS.ReadFile("web/app.js")
	m := regexp.MustCompile(`(?s)// >>> orchhome\n(.*?)// <<< orchhome`).FindSubmatch(app)
	if m == nil {
		t.Fatal("app.js has no >>> orchhome … <<< orchhome block")
	}
	cmd := exec.Command(node, "-e", orchHomeRunner)
	cmd.Stdin = bytes.NewReader(m[1])
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}

// TestAnswerPath: the routes after which a chat marks its session seen
// (the operator answered from it) — and the ones it must not.
func TestAnswerPath(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("node is needed in CI")
		}
		t.Skip("node not installed")
	}
	app, _ := webFS.ReadFile("web/app.js")
	m := regexp.MustCompile(`(?m)^const ANSWER_PATH = .*$`).Find(app)
	if m == nil {
		t.Fatal("app.js has no ANSWER_PATH")
	}
	const runner = `
const fs = require("fs");
const ANSWER_PATH = new Function(fs.readFileSync(0, "utf8") + "; return ANSWER_PATH;")();
const yes = ["/pty/abc/input", "/approvals/12/decide"];
const no = ["/pty/abc/restart", "/pty/start", "/api/sessions/x/seen", "/pty/abc/input/x", "/approvals/12"];
let bad = 0;
for (const p of yes) if (!ANSWER_PATH.test(p)) { bad++; console.log("should match", p); }
for (const p of no) if (ANSWER_PATH.test(p)) { bad++; console.log("should not match", p); }
process.exit(bad ? 1 : 0);
`
	cmd := exec.Command(node, "-e", runner)
	cmd.Stdin = bytes.NewReader(m)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}
