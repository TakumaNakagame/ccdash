package mcpserver

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/db"
	"github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/store"
)

func TestViews(t *testing.T) {
	ctx := context.Background()
	d, err := db.Open(filepath.Join(t.TempDir(), "x.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for id, p := range map[string]string{"s-work": "alpha", "s-home": "beta", "s-none": ""} {
		if err := d.UpsertSession(ctx, &model.Session{SessionID: id, Title: id, Cwd: "/w", Status: model.StatusIdle, FirstSeen: time.Now(), LastSeen: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if p != "" {
			if err := d.SetProject(ctx, id, p); err != nil {
				t.Fatal(err)
			}
		}
	}
	s := New(store.NewLocal(d), "test", false)
	do := func(name, args string) string {
		t.Helper()
		out, err := s.call(ctx, name, json.RawMessage(args))
		if err != nil {
			t.Fatalf("%s %s: %v", name, args, err)
		}
		return out
	}
	do("set_view", `{"name":"Work","add_projects":["alpha"]}`)
	do("set_view", `{"name":"Home","rest":true}`)
	if out := do("list_sessions", `{"view":"work"}`); !strings.Contains(out, "s-work") || strings.Contains(out, "s-home") || strings.Contains(out, "s-none") {
		t.Error(out)
	}
	if out := do("list_sessions", `{"view":"Home"}`); strings.Contains(out, "s-work") || !strings.Contains(out, "s-home") || !strings.Contains(out, "s-none") {
		t.Error(out)
	}
	if out := do("list_projects", `{"view":"Work"}`); !strings.Contains(out, "alpha") || strings.Contains(out, "beta") {
		t.Error(out)
	}
	if out := do("overview", `{"view":"Work"}`); !strings.Contains(out, `"running": 1`) {
		t.Error(out)
	}
	// A renamed project stays in its View.
	do("rename_project", `{"from":"alpha","to":"alpha2"}`)
	if out := do("list_sessions", `{"view":"Work"}`); !strings.Contains(out, "s-work") {
		t.Error(out)
	}
	if out := do("list_views", `{}`); !strings.Contains(out, "alpha2") || !strings.Contains(out, `"unfiled_projects": [
  "beta"
 ]`) {
		t.Error(out)
	}
	do("set_view", `{"view":"Work","remove_projects":["alpha2"],"name":"Job"}`)
	if out := do("list_sessions", `{"view":"Job"}`); !strings.Contains(out, `"matched": 0`) {
		t.Error(out)
	}
	do("remove_view", `{"view":"Job"}`)
	if _, err := s.call(ctx, "list_sessions", json.RawMessage(`{"view":"Job"}`)); err == nil {
		t.Error("a removed view still filters")
	}
	if _, err := New(store.NewLocal(d), "test", true).call(ctx, "set_view", json.RawMessage(`{"name":"x"}`)); err == nil {
		t.Error("--read-only made a view")
	}
}
