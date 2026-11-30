package cli

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/TakumaNakagame/ccdash/internal/db"
	"github.com/TakumaNakagame/ccdash/internal/hub"
	"github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/server"
	"github.com/TakumaNakagame/ccdash/internal/tunnel"
)

// TestFileViewThroughPortal runs the file pane's reads the way `ccdash web`
// wires them: the local portal (hub with Local) linked to a real collector
// over net.Pipe + yamux, a browser with the login cookie, the collector
// reading the session's cwd (docs/decisions/0012-file-viewer.md).
func TestFileViewThroughPortal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tmp := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
	work := filepath.Join(tmp, "work")
	_ = os.MkdirAll(filepath.Join(work, "reports"), 0o755)
	_ = os.WriteFile(filepath.Join(work, "reports", "draft.md"), []byte("# 下書き\n"), 0o644)
	_ = os.WriteFile(filepath.Join(work, ".env"), []byte("TOKEN=x\n"), 0o644)

	d, err := db.Open(filepath.Join(tmp, "c.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.UpsertSession(ctx, &model.Session{SessionID: "s1", Cwd: work, Status: model.StatusIdle}); err != nil {
		t.Fatal(err)
	}
	s := server.New(d, "127.0.0.1:0")

	login := filepath.Join(tmp, "web-login")
	h, err := hub.New(ctx, hub.Config{Listen: "127.0.0.1:9124", DataDir: filepath.Join(tmp, "web"), PublicURL: "http://127.0.0.1:9124",
		Local: &hub.LocalConfig{LoginFile: login, User: "me"}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	hubEnd, devEnd := net.Pipe()
	go func() { _ = s.ServeLocalPortal(ctx, devEnd) }()
	sess, err := yamux.Client(hubEnd, tunnel.YamuxConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	go func() { _ = h.ServeLocal(sess, "this-mac", "test") }()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h.Handler()}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	base := "http://" + ln.Addr().String()

	b, _ := os.ReadFile(login)
	u, _ := url.Parse(strings.TrimSpace(string(b)))
	resp, err := http.Get(base + "/auth/local?token=" + u.Query().Get("token"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	cookies := resp.Cookies()
	if len(cookies) == 0 {
		t.Fatal("no login cookie")
	}
	get := func(path string, hdr map[string]string) (int, http.Header, string) {
		t.Helper()
		var code int
		var head http.Header
		var body string
		deadline := time.Now().Add(3 * time.Second)
		for {
			req, _ := http.NewRequest("GET", base+path, nil)
			for _, c := range cookies {
				req.AddCookie(c)
			}
			for k, v := range hdr {
				req.Header.Set(k, v)
			}
			r, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			bb, _ := io.ReadAll(r.Body)
			r.Body.Close()
			code, head, body = r.StatusCode, r.Header, string(bb)
			if code != http.StatusServiceUnavailable || time.Now().After(deadline) { // the link comes up
				return code, head, body
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	code, _, body := get("/api/d/local/hub/fs/list?session=s1", nil)
	if code != 200 || !strings.Contains(body, `"name":"reports"`) || !strings.Contains(body, `"name":".env"`) || !strings.Contains(body, `"denied"`) {
		t.Fatalf("list = %d %s", code, body)
	}
	code, head, body := get("/api/d/local/hub/fs/read?session=s1&path=reports/draft.md", nil)
	if code != 200 || body != "# 下書き\n" || head.Get("X-File-Kind") != "md" || !strings.Contains(head.Get("Cache-Control"), "no-store") {
		t.Fatalf("read = %d %q %v", code, body, head)
	}
	if code, _, _ := get("/api/d/local/hub/fs/read?session=s1&path=reports/draft.md", map[string]string{"If-Modified-Since": head.Get("Last-Modified")}); code != http.StatusNotModified {
		t.Errorf("unchanged = %d, want 304", code)
	}
	for _, p := range []string{".env", "../web-login", "/etc/passwd"} {
		if code, _, _ := get("/api/d/local/hub/fs/read?session=s1&path="+url.QueryEscape(p), nil); code != http.StatusForbidden {
			t.Errorf("%s = %d, want 403", p, code)
		}
	}
	// The session row the chat polls carries the open_file record.
	_ = d.SetView(ctx, "s1", model.FileView{Path: "reports/draft.md", Target: model.ViewSelf, At: time.Now()})
	if code, _, body := get("/api/d/local/api/sessions", nil); code != 200 || !strings.Contains(body, `"view":{"path":"reports/draft.md"`) {
		t.Errorf("sessions = %d %s", code, body)
	}
	// open_file's route is the local MCP's, not the portal's.
	req, _ := http.NewRequest("POST", base+"/api/d/local/api/sessions/s1/view", strings.NewReader(`{"path":"reports/draft.md"}`))
	for _, c := range cookies {
		req.AddCookie(c)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", base)
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusForbidden {
		t.Errorf("portal POST view = %d, want 403", r.StatusCode)
	}
}
