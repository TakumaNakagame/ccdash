package mcpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/TakumaNakagame/ccdash/internal/model"
)

// A tool that names a project uses an existing one — of any host, under any
// spelling — and makes a new one only when told to.
func TestPickProject(t *testing.T) {
	ctx := context.Background()
	s, hub, d := multiHostServer(t, true)
	hub.projects = []model.Project{{Name: "ka-nabell"}}
	if err := d.SetProjectColor(ctx, "home-labo", "#112233"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		new  bool
		want string // "" = refused
	}{
		{"home-labo", false, "home-labo"},
		{" home-labo ", false, "home-labo"},
		{"ka-nabell", false, "ka-nabell"}, // only the other host has it
		{"KaNabell", false, "ka-nabell"},
		{"ｋａ＿ｎａｂｅｌｌ", true, "ka-nabell"}, // a respelling is never a new one
		{"カーナベル", false, ""},
		{"カーナベル", true, "カーナベル"},
	} {
		got, err := s.pickProject(ctx, c.name, c.new)
		if got != c.want || (err != nil) != (c.want == "") {
			t.Errorf("%q new=%v: %q, %v; want %q", c.name, c.new, got, err, c.want)
		}
		if err != nil && (!strings.Contains(err.Error(), "home-labo, ka-nabell") || !strings.Contains(err.Error(), "new_project: true")) {
			t.Errorf("%q: the refusal doesn't list the projects: %v", c.name, err)
		}
	}
	if got, err := s.pickProject(ctx, "", false); got != "" || err != nil {
		t.Errorf("empty: %q, %v", got, err)
	}

	// Through the tools: refused = nothing written.
	if e := callErr(t, s, "add_task", `{"title":"x","project":"home lab"}`); !strings.Contains(e, "nothing was done") {
		t.Errorf("add_task: %s", e)
	}
	if e := callErr(t, s, "start_session", `{"cwd":"/w","project":"カーナベル","prompt":"x"}`); !strings.Contains(e, "nothing was done") || len(hub.started) != 0 {
		t.Errorf("start_session: %s, started %v", e, hub.started)
	}
	if out := call(t, s, "add_task", `{"title":"x","project":"Home Labo"}`); !strings.Contains(out, `"home-labo"`) {
		t.Errorf("add_task: %s", out)
	}
	ps, err := d.ListProjects(ctx)
	if err != nil || len(ps) != 1 {
		t.Errorf("projects: %v, %v", ps, err)
	}
}
