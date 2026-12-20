package views

import (
	"encoding/json"
	"math/rand"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/model"
)

func TestFixture(t *testing.T) {
	b, err := os.ReadFile("../hub/testdata/views.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx struct {
		Cases []struct {
			Why   string
			Views []View
			Rows  []model.Session
			Live  []string
			Want  map[string][]string
		}
	}
	if err := json.Unmarshal(b, &fx); err != nil || len(fx.Cases) == 0 {
		t.Fatal(err, len(fx.Cases))
	}
	for _, c := range fx.Cases {
		var live []string
		for _, v := range Live(c.Views) {
			live = append(live, v.ID)
		}
		if !slices.Equal(live, c.Live) {
			t.Errorf("%s: live %v, want %v", c.Why, live, c.Live)
		}
		ix := NewIndex(c.Views, c.Rows)
		for sel, want := range c.Want {
			var got []string
			for _, s := range c.Rows {
				if ix.Has(sel, s) {
					got = append(got, s.SessionID)
				}
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s: %s shows %v, want %v", c.Why, sel, got, want)
			}
		}
	}
}

func put(t *testing.T, vs []View, v View, ms int64) ([]View, View) {
	t.Helper()
	out, got, err := Put(vs, v, time.UnixMilli(ms))
	if err != nil {
		t.Fatal(err)
	}
	return out, got
}

func TestPut(t *testing.T) {
	vs, a := put(t, nil, View{Name: " work ", Projects: []string{"p", "p"}, Rest: true}, 100)
	if a.Name != "work" || !slices.Equal(a.Projects, []string{"p"}) || a.Color != Palette[0] {
		t.Fatalf("%+v", a)
	}
	vs, b := put(t, vs, View{Name: "home"}, 100)
	if b.Ord <= a.Ord || b.Color == a.Color {
		t.Fatalf("%+v after %+v", b, a)
	}
	// Rest moves even when this machine's clock is behind.
	b.Rest = true
	vs, b = put(t, vs, b, 50)
	if live := Live(vs); live[0].Rest || !live[1].Rest {
		t.Fatalf("%+v", live)
	}
	if _, _, err := Put(vs, View{Name: "work"}, time.Now()); err == nil {
		t.Error("a second view of the same name")
	}
	for _, bad := range []View{{}, {Name: "x\ny"}, {Name: "x", Color: "red"}, {Name: "x", Projects: []string{""}}, {ID: "nope", Name: "x"}, {ID: All, Name: "x"}} {
		if _, _, err := Put(vs, bad, time.Now()); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	old := slices.Clone(vs)
	b.Deleted = true
	vs, _ = put(t, vs, b, 60)
	if merged, _ := Merge(vs, old); len(Live(merged)) != 1 {
		t.Error("an old copy brought a deleted view back")
	}
	if _, err := Find(vs, "WORK"); err != nil {
		t.Error(err)
	}
	if _, err := Find(vs, "home"); err == nil {
		t.Error("found a deleted view")
	}
}

// Whatever the order copies meet in, every machine ends with the same list.
func TestMergeConverges(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for range 300 {
		var all []View
		for range 8 {
			all = append(all, View{ID: "v" + string(rune('a'+r.Intn(3))), Name: string(rune('a' + r.Intn(4))), Color: "#000000",
				Rest: r.Intn(2) == 0, Deleted: r.Intn(4) == 0, UpdatedAt: int64(r.Intn(4))})
		}
		a, _ := Merge(nil, all)
		r.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
		b, _ := Merge(nil, all[:4])
		b, _ = Merge(b, all[4:])
		if !reflect.DeepEqual(a, b) {
			t.Fatalf("%+v\n%+v", a, b)
		}
		if _, changed := Merge(a, b); changed {
			t.Fatal("merging the same list changed it")
		}
	}
}

func TestRename(t *testing.T) {
	now := time.UnixMilli(10)
	vs := []View{{ID: "a", Projects: []string{"x"}, UpdatedAt: 20}, {ID: "b", Projects: []string{"y"}, UpdatedAt: 1}}
	got, ok := Rename(vs, "x", "z", false, now)
	if !ok || !slices.Equal(got[0].Projects, []string{"x", "z"}) || got[0].UpdatedAt != 21 || !reflect.DeepEqual(got[1], vs[1]) {
		t.Fatalf("%+v", got)
	}
	if len(vs[0].Projects) != 1 {
		t.Error("changed its argument")
	}
	if _, ok := Rename(vs, "x", "y", true, now); ok {
		t.Error("a merge pulled y into x's view")
	}
	if got, ok := Rename(vs, "x", "free", true, now); !ok || len(got[0].Projects) != 2 {
		t.Error("a merge into a project in no view lost the view")
	}
	if _, ok := Rename(vs, "nowhere", "z", false, now); ok {
		t.Error("renamed a project no view names")
	}
}
