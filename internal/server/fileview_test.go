package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/settings"
	"github.com/TakumaNakagame/ccdash/internal/tunnel"
)

func fileFixture(t *testing.T) (*Server, string) {
	t.Helper()
	s, d, _ := newTestServer(t)
	tmp := t.TempDir()
	work := filepath.Join(tmp, "work")
	for p, body := range map[string]string{
		"reports/draft.md": "# 下書き\n",
		"main.go":          "package main\n",
		".env":             "TOKEN=x\n",
	} {
		_ = os.MkdirAll(filepath.Dir(filepath.Join(work, p)), 0o755)
		_ = os.WriteFile(filepath.Join(work, p), []byte(body), 0o644)
	}
	_ = os.WriteFile(filepath.Join(tmp, "outside.md"), []byte("no"), 0o644)
	ctx := context.Background()
	if err := d.UpsertSession(ctx, &model.Session{SessionID: "fv1", Cwd: work, Status: model.StatusIdle}); err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertSession(ctx, &model.Session{SessionID: "fv2", Cwd: work, Status: model.StatusIdle}); err != nil {
		t.Fatal(err)
	}
	_ = d.SetParent(ctx, "fv2", "fv1", "")
	return s, tmp
}

func tunnelGet(h http.Handler, path string, hdr map[string]string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", path, nil)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	h.ServeHTTP(w, r)
	return w
}

// TestFileViewRead: the pane reads only what fileview allows, from the
// session's own cwd, as text that is never cached.
func TestFileViewRead(t *testing.T) {
	s, tmp := fileFixture(t)
	for _, local := range []bool{false, true} {
		h := s.tunnelHandler(local)
		read := func(p string) *httptest.ResponseRecorder {
			return tunnelGet(h, "/hub/fs/read?session=fv1&path="+url.QueryEscape(p), nil)
		}
		w := read("reports/draft.md")
		if w.Code != 200 || w.Body.String() != "# 下書き\n" || w.Header().Get("X-File-Kind") != "md" ||
			!strings.Contains(w.Header().Get("Cache-Control"), "no-store") || w.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
			t.Fatalf("local=%v draft = %d %q %v", local, w.Code, w.Body, w.Header())
		}
		lm := w.Header().Get("Last-Modified")
		if w := tunnelGet(h, "/hub/fs/read?session=fv1&path=reports/draft.md", map[string]string{"If-Modified-Since": lm}); w.Code != http.StatusNotModified {
			t.Errorf("unchanged = %d, want 304", w.Code)
		}
		for p, want := range map[string]int{
			".env":                           403,
			"../outside.md":                  403,
			filepath.Join(tmp, "outside.md"): 403,
			"/etc/passwd":                    403,
			"nope.md":                        404,
		} {
			if w := read(p); w.Code != want {
				t.Errorf("local=%v %s = %d, want %d", local, p, w.Code, want)
			}
		}
		if w := tunnelGet(h, "/hub/fs/read?session=nobody&path=main.go", nil); w.Code != 404 {
			t.Errorf("unknown session = %d", w.Code)
		}
	}
}

// TestFileViewGates: a peer never reads files; file_view = local keeps the
// tree to the local portal and lets the hub see only the file open_file
// showed; off closes it all.
func TestFileViewGates(t *testing.T) {
	s, _ := fileFixture(t)
	ctx := context.Background()
	hub, local := s.tunnelHandler(false), s.tunnelHandler(true)
	peer := map[string]string{tunnel.HeaderPeerID: "dev2"}
	if w := tunnelGet(hub, "/hub/fs/read?session=fv1&path=main.go", peer); w.Code != 403 {
		t.Errorf("peer read = %d", w.Code)
	}
	if w := tunnelGet(hub, "/hub/fs/list?session=fv1", peer); w.Code != 403 {
		t.Errorf("peer list = %d", w.Code)
	}
	if w := tunnelGet(hub, "/hub/fs/list?session=fv1", nil); w.Code != 200 {
		t.Fatalf("list = %d %s", w.Code, w.Body)
	}

	cfg, _ := settings.Load(ctx, s.db)
	cfg, _ = settings.Set(ctx, s.db, cfg, "file_view", "local")
	if w := tunnelGet(hub, "/hub/fs/list?session=fv1", nil); w.Code != 403 {
		t.Errorf("hub list with local = %d", w.Code)
	}
	if w := tunnelGet(local, "/hub/fs/list?session=fv1", nil); w.Code != 200 {
		t.Errorf("local list with local = %d", w.Code)
	}
	if w := tunnelGet(hub, "/hub/fs/read?session=fv1&path=main.go", nil); w.Code != 403 {
		t.Errorf("hub read with local = %d", w.Code)
	}
	if err := s.db.SetView(ctx, "fv1", model.FileView{Path: "main.go", Target: model.ViewSelf, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if w := tunnelGet(hub, "/hub/fs/read?session=fv1&path=main.go", nil); w.Code != 200 {
		t.Errorf("hub read of the shown file = %d", w.Code)
	}
	if w := tunnelGet(hub, "/hub/fs/read?session=fv1&path=reports/draft.md", nil); w.Code != 403 {
		t.Errorf("hub read of another file = %d", w.Code)
	}

	_, _ = settings.Set(ctx, s.db, cfg, "file_view", "off")
	if w := tunnelGet(local, "/hub/fs/read?session=fv1&path=main.go", nil); w.Code != 403 {
		t.Errorf("off read = %d", w.Code)
	}
}

// TestFileResolve: the pane asks which paths of a reply exist; the gates
// are the tree's.
func TestFileResolve(t *testing.T) {
	s, _ := fileFixture(t)
	hub, local := s.tunnelHandler(false), s.tunnelHandler(true)
	ask := func(h http.Handler, hdr string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/hub/fs/resolve", strings.NewReader(`{"session":"fv1","refs":["reports/","main.go:1",".env","nope.md","../outside.md"]}`))
		if hdr != "" {
			r.Header.Set(tunnel.HeaderPeerID, hdr)
		}
		h.ServeHTTP(w, r)
		return w
	}
	if w := ask(hub, ""); w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"refs":[{"ref":"reports/","path":"reports","dir":true},{"ref":"main.go:1","path":"main.go","line":1}]}` {
		t.Errorf("resolve = %d %s", w.Code, w.Body)
	}
	if w := ask(hub, "dev2"); w.Code != 403 {
		t.Errorf("peer resolve = %d", w.Code)
	}
	if w := tunnelGet(hub, "/hub/fs/session?session=fv1", map[string]string{tunnel.HeaderPeerID: "dev2"}); w.Code != 403 {
		t.Errorf("peer session files = %d", w.Code)
	}
	if w := tunnelGet(hub, "/hub/fs/session?session=fv1", nil); w.Code != 200 || !strings.Contains(w.Body.String(), `"files":[]`) {
		t.Errorf("session files = %d %s", w.Code, w.Body)
	}
	cfg, _ := settings.Load(context.Background(), s.db)
	_, _ = settings.Set(context.Background(), s.db, cfg, "file_view", "local")
	if a, b := ask(hub, "").Code, ask(local, "").Code; a != 403 || b != 200 {
		t.Errorf("file_view=local: hub %d local %d", a, b)
	}
}

// TestAPIView: open_file's route checks the file and the target, and the
// session row carries the record.
func TestAPIView(t *testing.T) {
	s, _ := fileFixture(t)
	post := func(id, body string) recorded {
		return do(t, s, "POST", "/api/sessions/"+id+"/view", s.token, []byte(body))
	}
	if r := post("fv1", `{"path":"reports/draft.md","heading":"## 下書き"}`); r.status != 200 {
		t.Fatalf("view = %d %s", r.status, r.body)
	}
	x, _, _ := s.db.GetSession(context.Background(), "fv1")
	if x.View == nil || x.View.Path != "reports/draft.md" || x.View.Heading != "下書き" || x.View.Target != "self" || x.View.At.IsZero() {
		t.Fatalf("row view = %+v", x.View)
	}
	b, _ := json.Marshal(x)
	if !strings.Contains(string(b), `"view":{"path":"reports/draft.md"`) {
		t.Errorf("json: %s", b)
	}
	for body, want := range map[string]int{
		`{"path":".env"}`:                      403,
		`{"path":"../outside.md"}`:             403,
		`{"path":"nope.md"}`:                   404,
		`{"path":"main.go","target":"parent"}`: 400, // fv1 has no parent
		`{"path":"main.go","target":"x"}`:      400,
	} {
		if r := post("fv1", body); r.status != want {
			t.Errorf("%s = %d, want %d (%s)", body, r.status, want, r.body)
		}
	}
	if r := post("fv2", `{"path":"main.go","target":"parent","line":3}`); r.status != 200 {
		t.Errorf("parent = %d %s", r.status, r.body)
	}
	if r := do(t, s, "POST", "/api/sessions/fv1/view", "", []byte(`{"path":"main.go"}`)); r.status != 401 && r.status != 403 {
		t.Errorf("no token = %d", r.status)
	}
}
