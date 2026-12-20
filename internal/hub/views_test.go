package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/views"
)

const viewsRunner = `
const fs = require("fs");
const src = fs.readFileSync(0, "utf8");
const fx = JSON.parse(fs.readFileSync(process.argv[1], "utf8"));
const api = new Function(src + "; return { liveViews, viewIndex };")();
let bad = 0;
const check = (why, got, want) => { if (JSON.stringify(got) !== JSON.stringify(want)) { bad++; console.log(why + "\n  got  " + JSON.stringify(got) + "\n  want " + JSON.stringify(want)); } };
for (const c of fx.cases) {
  check(c.why, api.liveViews(c.views).map((v) => v.id), c.live);
  const ix = api.viewIndex(c.views, c.rows);
  for (const [sel, want] of Object.entries(c.want)) check(c.why + ": " + sel, c.rows.filter((s) => ix.has(sel, s)).map((s) => s.session_id), want);
}
process.exit(bad ? 1 : 0);
`

// TestViews runs the portal's ">>> views" block against testdata/views.json,
// the cases internal/views and the Android app run.
func TestViews(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("node is needed in CI")
		}
		t.Skip("node not installed")
	}
	app, _ := webFS.ReadFile("web/app.js")
	m := regexp.MustCompile(`(?s)// >>> views\n(.*?)// <<< views`).FindSubmatch(app)
	if m == nil {
		t.Fatal("app.js has no >>> views … <<< views block")
	}
	cmd := exec.Command(node, "-e", viewsRunner, "testdata/views.json")
	cmd.Stdin = bytes.NewReader(m[1])
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}

// viewsDevice is a collector that only knows /api/views.
type viewsDevice struct {
	mu   sync.Mutex
	vs   []views.View
	puts int
}

func (d *viewsDevice) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if r.Method == http.MethodPut {
		var b viewsBody
		_ = json.NewDecoder(r.Body).Decode(&b)
		d.vs, _ = views.Merge(d.vs, b.Views)
		d.puts++
	}
	writeJSON(w, viewsBody{d.vs})
}

// TestViewsSync: an edit on the hub or on any device reaches the others,
// and a quiet list is not written again.
func TestViewsSync(t *testing.T) {
	hub := newTestHub(t, true)
	ctx := context.Background()
	a, b := &viewsDevice{}, &viewsDevice{}
	sync := func() {
		t.Helper()
		for range 2 {
			for _, d := range []*viewsDevice{a, b} {
				srv := httptest.NewServer(d)
				err := hub.syncViews(ctx, &http.Client{Transport: rewrite{srv.URL}})
				srv.Close()
				if err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	w := serve(hub.Handler(), "POST", "/api/views", `{"name":"work","projects":["alpha"]}`, nil)
	var v views.View
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &v) != nil || v.ID == "" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	sync()
	if len(views.Live(b.vs)) != 1 {
		t.Fatalf("b has %+v", b.vs)
	}
	puts := a.puts + b.puts
	sync()
	if a.puts+b.puts != puts {
		t.Error("an unchanged list was sent again")
	}
	// A device renames a project: the hub and the other device follow.
	a.vs, _ = views.Rename(a.vs, "alpha", "alpha2", false, time.UnixMilli(v.UpdatedAt+1))
	sync()
	for name, vs := range map[string][]views.View{"hub": hub.views(ctx), "b": b.vs} {
		if got := views.Live(vs)[0].Projects; len(got) != 2 || got[1] != "alpha2" {
			t.Errorf("%s: %v", name, got)
		}
	}
	// Deleting on the hub is not undone by the devices' copies.
	v.Deleted = true
	body, _ := json.Marshal(v)
	if w := serve(hub.Handler(), "POST", "/api/views", string(body), nil); w.Code != http.StatusOK {
		t.Fatal(w.Body)
	}
	sync()
	if len(views.Live(hub.views(ctx)))+len(views.Live(a.vs))+len(views.Live(b.vs)) != 0 {
		t.Error("the deleted view came back")
	}
	if w := serve(hub.Handler(), "POST", "/api/views", `{"name":""}`, nil); w.Code != http.StatusBadRequest {
		t.Errorf("a nameless view: %d", w.Code)
	}
}

// TestPushScope: a subscription rings for its View (or everything), always
// for a machine's own news, and its badge still counts hidden waits.
func TestPushScope(t *testing.T) {
	hub := newTestHub(t, true)
	ctx := context.Background()
	w := serve(hub.Handler(), "POST", "/api/views", `{"name":"work","projects":["alpha"]}`, nil)
	var v views.View
	_ = json.Unmarshal(w.Body.Bytes(), &v)
	rows := []model.Session{
		{SessionID: "w", Project: "alpha", Attention: model.AttentionDone},
		{SessionID: "kid", Parent: "w", Attention: model.AttentionNeedsYou},
		{SessionID: "h1", Project: "beta", Attention: model.AttentionNeedsYou},
		{SessionID: "h2", Project: "beta", Attention: model.AttentionDone},
	}
	hub.storeSnapshot(Device{ID: "d1"}, rows, nil, nil, nil)
	p := hub.pushScope(ctx)
	in, out := notification{session: &rows[1]}, notification{session: &rows[2]}
	for _, c := range []struct {
		sub  pushSub
		n    notification
		want bool
	}{
		{pushSub{View: v.ID}, in, true}, {pushSub{View: v.ID}, out, false}, {pushSub{View: v.ID, All: true}, out, true},
		{pushSub{}, out, true}, {pushSub{View: views.All}, out, true}, {pushSub{View: "gone"}, out, true}, {pushSub{View: v.ID}, notification{}, true},
	} {
		if got := p.wants(c.sub, c.n); got != c.want {
			t.Errorf("%+v for %v: %v", c.sub, c.n.session, got)
		}
	}
	if got := p.badge(v.ID); got != 3 {
		t.Errorf("badge %d, want 3 (w, kid and the hidden wait h1)", got)
	}
	if got := p.badge(""); got != 4 {
		t.Errorf("badge of everything %d, want 4", got)
	}
	if b := serve(hub.Handler(), "GET", "/api/board", "", nil).Body.String(); !strings.Contains(b, `"session_id":"kid"`) || strings.Count(b, `"view_project":"alpha"`) != 2 {
		t.Errorf("board: %s", b)
	}
	// The subscription keeps what it follows.
	w = serve(hub.Handler(), "POST", "/api/push/subscribe", `{"endpoint":"https://push.example/1","keys":{"p256dh":"p","auth":"a"},"view":"`+v.ID+`","notify_all":true}`, nil)
	if s, err := hub.st.subByEndpoint(ctx, "https://push.example/1"); w.Code != http.StatusNoContent || err != nil || s.View != v.ID || !s.All {
		t.Errorf("%d %+v %v", w.Code, s, err)
	}
}
