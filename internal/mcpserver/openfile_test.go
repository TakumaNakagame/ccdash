package mcpserver

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TakumaNakagame/ccdash/internal/db"
	"github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/store"
)

// TestOpenFile: open_file records the view on the caller's own row (self or
// parent), refuses what the collector refuses, and stays in --read-only.
func TestOpenFile(t *testing.T) {
	ctx := context.Background()
	d, err := db.Open(filepath.Join(t.TempDir(), "t.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	work := t.TempDir()
	_ = os.MkdirAll(filepath.Join(work, "reports"), 0o755)
	_ = os.WriteFile(filepath.Join(work, "reports", "x.md"), []byte("# x\n"), 0o644)
	_ = os.WriteFile(filepath.Join(work, ".env"), []byte("A=1\n"), 0o644)
	for _, id := range []string{"boss", "kid"} {
		if err := d.UpsertSession(ctx, &model.Session{SessionID: id, Cwd: work, Status: model.StatusActive}); err != nil {
			t.Fatal(err)
		}
	}
	_ = d.SetParent(ctx, "kid", "boss", "")
	srv := New(store.NewLocal(d), "test", true).WithHubURL("https://hub.example")
	srv.self = func() string { return "kid" }

	out, err := srv.call(ctx, "open_file", json.RawMessage(`{"path":"reports/x.md","heading":"x"}`))
	if err != nil || !strings.Contains(out, `"target": "self"`) || !strings.Contains(out, `"url": "https://hub.example/s/kid"`) {
		t.Fatalf("self = %s %v", out, err)
	}
	out, err = srv.call(ctx, "open_file", json.RawMessage(`{"path":"`+filepath.Join(work, "reports", "x.md")+`","target":"parent","line":2}`))
	if err != nil || !strings.Contains(out, `"url": "https://hub.example/s/boss"`) {
		t.Fatalf("parent = %s %v", out, err)
	}
	x, _, _ := d.GetSession(ctx, "kid")
	if x.View == nil || x.View.Path != "reports/x.md" || x.View.Target != model.ViewParent || x.View.Line != 2 {
		t.Fatalf("row = %+v", x.View)
	}
	if b, _, _ := d.GetSession(ctx, "boss"); b.View != nil {
		t.Fatalf("parent's row written: %+v", b.View)
	}
	for _, bad := range []string{`{"path":".env"}`, `{"path":"../x.md"}`, `{"path":""}`, `{"path":"reports/x.md","target":"other"}`} {
		if _, err := srv.call(ctx, "open_file", json.RawMessage(bad)); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
	srv.self = func() string { return "boss" }
	if _, err := srv.call(ctx, "open_file", json.RawMessage(`{"path":"reports/x.md","target":"parent"}`)); err == nil {
		t.Error("parent without a parent accepted")
	}
}
