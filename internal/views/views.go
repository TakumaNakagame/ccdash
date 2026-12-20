// Package views holds the rules of a View (docs/decisions/0017-views.md): a
// named set of projects the operator narrows every screen to. A View names
// projects by name, so one covers that project on every machine.
//
// The same list lives on the hub and on every collector, and Merge brings
// two copies together: per View, the newer edit wins, and a deleted View
// stays as a tombstone so an old copy can't bring it back.
//
// Which View a session belongs to (Index) has twins in the portal (the
// ">>> views" block of internal/hub/web/app.js) and the Android app
// (logic/Views.kt); all run internal/hub/testdata/views.json.
package views

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/TakumaNakagame/ccdash/internal/model"
)

// The two selections that are no View of their own: everything, and — while
// no View takes the rest — what no View names. They are also what the
// portal's URL says (?view=all).
const (
	All     = "all"
	Unfiled = "unfiled"
)

// View is one named set of projects.
type View struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Color string `json:"color"`
	// Projects by name, on whatever machine they are.
	Projects []string `json:"projects"`
	// Rest also takes every project no View names and every session in no
	// project. Only one View has it (the newest edit wins).
	Rest bool `json:"rest,omitempty"`
	// Ord is the place in the switcher (lowest first).
	Ord int `json:"ord"`
	// UpdatedAt is Unix ms, the clock Merge decides by.
	UpdatedAt int64 `json:"updated_at"`
	Deleted   bool  `json:"deleted,omitempty"`
}

const (
	maxViews    = 200 // tombstones included
	maxName     = 60
	maxProjects = 500
	maxProject  = 200
)

var (
	idRe    = regexp.MustCompile(`^[a-z0-9]{1,32}$`)
	colorRe = regexp.MustCompile(`^#[0-9a-f]{6}$`)
)

// Palette are the colors a View can be given in one tap; NextColor hands
// out the first unused one.
var Palette = []string{"#6366f1", "#d946ef", "#10b981", "#0ea5e9", "#f59e0b", "#ef4444"}

func NextColor(vs []View) string {
	for _, c := range Palette {
		if !slices.ContainsFunc(vs, func(v View) bool { return !v.Deleted && v.Color == c }) {
			return c
		}
	}
	return Palette[len(Live(vs))%len(Palette)]
}

func newID() string {
	b := make([]byte, 5)
	_, _ = rand.Read(b)
	return "v" + hex.EncodeToString(b)
}

func clean(s string) string { return strings.TrimSpace(s) }

func badText(s string, limit int) bool {
	return s == "" || utf8.RuneCountInString(s) > limit || strings.ContainsFunc(s, unicode.IsControl)
}

// Check normalises v and refuses what no client could show.
func (v *View) Check() error {
	v.Name, v.Color = clean(v.Name), strings.ToLower(v.Color)
	if !idRe.MatchString(v.ID) || v.ID == All || v.ID == Unfiled {
		return errors.New("bad view id")
	}
	if badText(v.Name, maxName) {
		return fmt.Errorf("a view needs a name of at most %d characters", maxName)
	}
	if !colorRe.MatchString(v.Color) {
		return errors.New("color must be #rrggbb")
	}
	if len(v.Projects) > maxProjects {
		return fmt.Errorf("at most %d projects in a view", maxProjects)
	}
	ps := []string{}
	for _, p := range v.Projects {
		if badText(p, maxProject) {
			return errors.New("bad project name in the view")
		}
		if !slices.Contains(ps, p) {
			ps = append(ps, p)
		}
	}
	v.Projects = ps
	return nil
}

// newer reports whether a replaces b. Equal clocks fall back to the content,
// so every machine picks the same one.
func newer(a, b View) bool {
	if a.UpdatedAt != b.UpdatedAt {
		return a.UpdatedAt > b.UpdatedAt
	}
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) > string(y)
}

// Merge brings in into cur and reports whether cur changed. Rows that fail
// Check are left out.
func Merge(cur, in []View) ([]View, bool) {
	out := slices.Clone(cur)
	changed := false
	for _, v := range in {
		v.Projects = slices.Clone(v.Projects)
		if v.Check() != nil {
			continue
		}
		i := slices.IndexFunc(out, func(x View) bool { return x.ID == v.ID })
		switch {
		case i < 0 && len(out) < maxViews:
			out = append(out, v)
			changed = true
		case i >= 0 && newer(v, out[i]):
			out[i] = v
			changed = true
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, changed
}

// Live is the list people see: no tombstones, in order, at most one Rest.
func Live(vs []View) []View {
	out := []View{}
	rest := -1
	for _, v := range vs {
		if v.Deleted {
			continue
		}
		out = append(out, v)
		if i := len(out) - 1; v.Rest && (rest < 0 || newer(v, out[rest])) {
			rest = i
		}
	}
	for i := range out {
		out[i].Rest = i == rest
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Ord != out[j].Ord {
			return out[i].Ord < out[j].Ord
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Put applies one edit: v replaces the View of its id, or becomes a new one
// when it has none. The clock is set here, always past the old row's.
func Put(vs []View, v View, now time.Time) ([]View, View, error) {
	i := -1
	if v.ID == "" {
		v.ID = newID()
		for _, x := range Live(vs) {
			v.Ord = max(v.Ord, x.Ord+1)
		}
		if v.Color == "" {
			v.Color = NextColor(vs)
		}
		if len(vs) >= maxViews {
			return vs, v, errors.New("too many views")
		}
	} else if i = slices.IndexFunc(vs, func(x View) bool { return x.ID == v.ID }); i < 0 || vs[i].Deleted {
		return vs, v, ErrNoView
	}
	if err := v.Check(); err != nil {
		return vs, v, err
	}
	for _, x := range vs {
		if !v.Deleted && !x.Deleted && x.ID != v.ID && x.Name == v.Name {
			return vs, v, fmt.Errorf("a view named %q already exists", v.Name)
		}
	}
	v.UpdatedAt = now.UnixMilli()
	out := slices.Clone(vs)
	if i < 0 {
		return append(out, v), v, nil
	}
	v.UpdatedAt = max(v.UpdatedAt, vs[i].UpdatedAt+1)
	// Rest has one holder: take it clearly from the one that has it.
	for _, x := range vs {
		if v.Rest && x.Rest {
			v.UpdatedAt = max(v.UpdatedAt, x.UpdatedAt+1)
		}
	}
	out[i] = v
	return out, v, nil
}

var ErrNoView = errors.New("no such view")

// Find names a View by id or name among the live ones.
func Find(vs []View, ref string) (View, error) {
	live := Live(vs)
	for _, v := range live {
		if v.ID == ref || v.Name == ref {
			return v, nil
		}
	}
	for _, v := range live {
		if strings.EqualFold(v.Name, clean(ref)) {
			return v, nil
		}
	}
	return View{}, fmt.Errorf("%w: %q", ErrNoView, ref)
}

// Rename follows a project's new name on one machine. The old name stays:
// other machines may still have a project called that. merged says a
// project named to existed before — then to joins from's Views only if no
// View names it yet, so merging never pulls a project into another View.
func Rename(vs []View, from, to string, merged bool, now time.Time) ([]View, bool) {
	named := func(v View, p string) bool { return !v.Deleted && slices.Contains(v.Projects, p) }
	if merged && slices.ContainsFunc(vs, func(v View) bool { return named(v, to) }) {
		return vs, false
	}
	out, changed := slices.Clone(vs), false
	for i, v := range out {
		if !named(v, from) || named(v, to) {
			continue
		}
		v.Projects = append(slices.Clone(v.Projects), to)
		v.UpdatedAt = max(now.UnixMilli(), v.UpdatedAt+1)
		out[i], changed = v, true
	}
	return out, changed
}

// Index answers which View a session is in. A session in no project counts
// as its nearest ancestor's project.
type Index struct {
	views  []View
	parent map[string]model.Session
}

func NewIndex(vs []View, rows []model.Session) *Index {
	ix := &Index{views: Live(vs), parent: make(map[string]model.Session, len(rows))}
	for _, s := range rows {
		ix.parent[s.SessionID] = s
	}
	return ix
}

// Project is the project s counts as: its own, else the nearest ancestor's.
func (ix *Index) Project(s model.Session) string {
	seen := map[string]bool{}
	for s.Project == "" && s.Parent != "" && !seen[s.SessionID] {
		seen[s.SessionID] = true
		p, ok := ix.parent[s.Parent]
		if !ok {
			return ""
		}
		s = p
	}
	return s.Project
}

// HasProject reports whether the selection (a View's id, All, Unfiled) shows
// a project ("" = none). A selection that no longer exists shows everything.
func (ix *Index) HasProject(sel, project string) bool {
	if sel == Unfiled {
		return !ix.named(project)
	}
	for _, v := range ix.views {
		if v.ID == sel {
			return project != "" && slices.Contains(v.Projects, project) || v.Rest && !ix.named(project)
		}
	}
	return true
}

func (ix *Index) Has(sel string, s model.Session) bool { return ix.HasProject(sel, ix.Project(s)) }

func (ix *Index) named(project string) bool {
	return project != "" && slices.ContainsFunc(ix.views, func(v View) bool { return slices.Contains(v.Projects, project) })
}
