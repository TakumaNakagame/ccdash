package mcpserver

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/views"
)

// Views (docs/decisions/0017-views.md): the operator's named sets of
// projects. Edits go to this machine's copy; the hub carries them to the
// others within seconds. Which View a screen shows is that screen's own
// choice, so no tool sets it.

var viewArg = map[string]any{"type": "string", "description": `only what is in this View (its name or id from list_views; "unfiled" = in no View)`}

var viewReadTools = []map[string]any{{
	"name": "list_views",
	"description": "The operator's Views: named sets of projects they narrow every ccdash screen to (one client, one side job…), with their projects and session counts. A project counts by name, on every host. " +
		"rest: true marks the one View that also takes every project no View names and the sessions in no project. unfiled_projects are the projects no View names.",
	"inputSchema": schema(map[string]any{}),
	"annotations": readOnlyHint,
}}

var viewWriteTools = []map[string]any{{
	"name": "set_view",
	"description": "Create or change a View when the operator asks for it. view names an existing one; without it a new one called name is made. add_projects / remove_projects change its set (a project may be in several Views); " +
		"rest: true also gives it everything no View names (taken from the View that had it). It changes only what the operator's screens can be narrowed to, never a session.",
	"inputSchema": schema(map[string]any{
		"view":            map[string]any{"type": "string", "description": "the View to change (name or id); leave out to create one"},
		"name":            map[string]any{"type": "string", "description": "its (new) name"},
		"color":           map[string]any{"type": "string", "description": "#rrggbb"},
		"add_projects":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"remove_projects": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"rest":            map[string]any{"type": "boolean"},
	}),
	"annotations": writeHint,
}, {
	"name":        "remove_view",
	"description": "Delete a View when the operator asks for it. Its projects and sessions stay as they are.",
	"inputSchema": required(map[string]any{"view": map[string]any{"type": "string", "description": "its name or id"}}, "view"),
	"annotations": writeHint,
}}

func init() {
	readTools = append(readTools, viewReadTools...)
	writeTools = append(writeTools, viewWriteTools...)
	for _, list := range [][]map[string]any{readTools, taskReadTools} {
		for _, t := range list {
			switch t["name"] {
			case "overview", "list_projects", "list_sessions", "list_tasks":
				t["inputSchema"].(map[string]any)["properties"].(map[string]any)["view"] = viewArg
			}
		}
	}
}

// viewFilter answers "is it in the View named ref"; rows are the sessions
// whose parents it may follow. An empty ref lets everything through.
type viewFilter struct {
	ix  *views.Index
	sel string
}

func (s *Server) viewFilter(ctx context.Context, ref string, ls []located) (viewFilter, error) {
	if ref == "" || ref == views.All {
		return viewFilter{}, nil
	}
	vs, err := s.st.Views(ctx)
	if err != nil {
		return viewFilter{}, err
	}
	f := viewFilter{sel: ref}
	if ref != views.Unfiled {
		v, err := views.Find(vs, ref)
		if err != nil {
			return f, fmt.Errorf("%w (list_views shows them)", err)
		}
		f.sel = v.ID
	}
	rows := make([]model.Session, len(ls))
	for i, l := range ls {
		rows[i] = l.x
	}
	f.ix = views.NewIndex(vs, rows)
	return f, nil
}

func (f viewFilter) session(x model.Session) bool { return f.ix == nil || f.ix.Has(f.sel, x) }
func (f viewFilter) project(p string) bool        { return f.ix == nil || f.ix.HasProject(f.sel, p) }

// inView keeps the rows in the View.
func (s *Server) inView(ctx context.Context, ref string, ls []located) ([]located, error) {
	f, err := s.viewFilter(ctx, ref, ls)
	if err != nil || f.ix == nil {
		return ls, err
	}
	return slices.DeleteFunc(slices.Clone(ls), func(l located) bool { return !f.session(l.x) }), nil
}

type viewRow struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Color    string   `json:"color"`
	Projects []string `json:"projects"`
	Rest     bool     `json:"rest,omitempty"`
	Sessions int      `json:"sessions"`
	Running  int      `json:"running"`
	NeedsYou int      `json:"needs_you"`
}

func (s *Server) listViews(ctx context.Context) (any, error) {
	vs, err := s.st.Views(ctx)
	if err != nil {
		return nil, err
	}
	hs, offline, err := s.hostsFor(ctx, "")
	if err != nil {
		return nil, err
	}
	ls, errs, err := s.sessionsOn(ctx, hs, false)
	if err != nil {
		return nil, err
	}
	rows := make([]model.Session, len(ls))
	for i, l := range ls {
		rows[i] = l.x
	}
	ix := views.NewIndex(vs, rows)
	out := []viewRow{}
	for _, v := range views.Live(vs) {
		r := viewRow{ID: v.ID, Name: v.Name, Color: v.Color, Projects: v.Projects, Rest: v.Rest}
		for _, x := range rows {
			if !ix.Has(v.ID, x) {
				continue
			}
			r.Sessions++
			if running(x) {
				r.Running++
			}
			if x.Attention == model.AttentionNeedsYou {
				r.NeedsYou++
			}
		}
		out = append(out, r)
	}
	unfiled := []string{}
	for _, h := range hs {
		ps, err := h.st.ListProjects(ctx)
		if err != nil {
			errs[hostLabel(h)] = h.explain(err).Error()
			continue
		}
		for _, p := range ps {
			if ix.HasProject(views.Unfiled, p.Name) && !slices.Contains(unfiled, p.Name) {
				unfiled = append(unfiled, p.Name)
			}
		}
	}
	res := map[string]any{"views": out, "unfiled_projects": unfiled}
	noteHosts(res, offline, errs)
	return res, nil
}

type viewEdit struct {
	View, Name, Color string
	Add, Remove       []string
	Rest              *bool
}

func (s *Server) setView(ctx context.Context, e viewEdit) (any, error) {
	var v views.View
	if e.View != "" {
		vs, err := s.st.Views(ctx)
		if err != nil {
			return nil, err
		}
		if v, err = views.Find(vs, e.View); err != nil {
			return nil, fmt.Errorf("%w (list_views shows them)", err)
		}
	} else if strings.TrimSpace(e.Name) == "" {
		return nil, fmt.Errorf("name a new view (name), or the one to change (view)")
	}
	if e.Name != "" {
		v.Name = e.Name
	}
	if e.Color != "" {
		v.Color = e.Color
	}
	if e.Rest != nil {
		v.Rest = *e.Rest
	}
	v.Projects = slices.DeleteFunc(append(slices.Clone(v.Projects), e.Add...), func(p string) bool { return slices.Contains(e.Remove, p) })
	v, err := s.st.PutView(ctx, v)
	if err != nil {
		return nil, err
	}
	return viewResult(v), nil
}

func (s *Server) removeView(ctx context.Context, ref string) (any, error) {
	vs, err := s.st.Views(ctx)
	if err != nil {
		return nil, err
	}
	v, err := views.Find(vs, ref)
	if err != nil {
		return nil, err
	}
	v.Deleted = true
	if _, err := s.st.PutView(ctx, v); err != nil {
		return nil, err
	}
	return map[string]any{"removed": v.Name}, nil
}

func viewResult(v views.View) any {
	return map[string]any{"id": v.ID, "name": v.Name, "color": v.Color, "projects": v.Projects, "rest": v.Rest}
}
