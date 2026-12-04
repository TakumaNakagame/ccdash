package features

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"testing"
)

func root() string {
	_, here, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(here), "..", "..")
}

// sourceRoutes is every route the collector and the hub register
// (HandleFunc patterns in non-test files).
func sourceRoutes(t *testing.T) map[string]string {
	t.Helper()
	re := regexp.MustCompile(`HandleFunc\("((?:[A-Z]+ )?/[^"]*)"`)
	out := map[string]string{}
	for _, dir := range []string{"internal/server", "internal/hub"} {
		files, _ := filepath.Glob(filepath.Join(root(), dir, "*.go"))
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range re.FindAllStringSubmatch(string(b), -1) {
				out[m[1]] = filepath.Base(f)
			}
		}
	}
	return out
}

func load(t *testing.T) []Feature {
	t.Helper()
	fs, err := All()
	if err != nil {
		t.Fatalf("features.json: %v", err)
	}
	return fs
}

// TestEveryRouteHasAFeature: a new route needs an entry in features.json —
// that is where you say which clients offer it. A route the registry names
// that no longer exists fails too.
func TestEveryRouteHasAFeature(t *testing.T) {
	src := sourceRoutes(t)
	claimed := map[string]string{}
	for _, f := range load(t) {
		for _, r := range f.Routes {
			if prev, ok := claimed[r]; ok {
				t.Errorf("route %q is in both %s and %s", r, prev, f.ID)
			}
			claimed[r] = f.ID
		}
	}
	var missing []string
	for r, file := range src {
		if _, ok := claimed[r]; !ok {
			missing = append(missing, fmt.Sprintf("%s (%s)", r, file))
		}
	}
	sort.Strings(missing)
	for _, m := range missing {
		t.Errorf("route %s belongs to no feature: add it to internal/features/features.json with where each client offers it", m)
	}
	for r, id := range claimed {
		if _, ok := src[r]; !ok {
			t.Errorf("feature %s names route %q, which nothing registers", id, r)
		}
	}
}

// TestEntriesComplete: every platform has a state, and anything short of
// yes says why.
func TestEntriesComplete(t *testing.T) {
	ids := map[string]bool{}
	for _, f := range load(t) {
		if f.ID == "" || ids[f.ID] {
			t.Errorf("empty or duplicate id %q", f.ID)
		}
		ids[f.ID] = true
		for _, p := range Platforms {
			st := f.Platforms[p]
			switch st {
			case Yes:
			case Partial, No, NA:
				if strings.TrimSpace(f.Notes[p]) == "" {
					t.Errorf("%s: %s is %q but notes.%s says nothing", f.ID, p, st, p)
				}
			default:
				t.Errorf("%s: platform %s has state %q (want yes / partial / no / n/a)", f.ID, p, st)
			}
		}
	}
}

// TestE2ERefsExist: the flows a feature names are real tests.
func TestE2ERefsExist(t *testing.T) {
	src := func(globs ...string) string {
		var b strings.Builder
		for _, g := range globs {
			files, _ := filepath.Glob(filepath.Join(root(), g))
			for _, f := range files {
				x, _ := os.ReadFile(f)
				b.Write(x)
			}
		}
		return b.String()
	}
	goSrc := src("internal/e2e/*_test.go")
	webSrc := src("e2e/web/tests/*.spec.ts")
	tuiSrc := src("internal/e2e/*_test.go", "internal/tui/*_test.go")
	android := androidTests()
	for _, f := range load(t) {
		for drv, refs := range f.E2E {
			for _, ref := range refs {
				ok := true
				switch drv {
				case "core", "mcp":
					ok = strings.Contains(goSrc, "func "+ref+"(t *testing.T)")
				case "tui":
					ok = strings.Contains(tuiSrc, "func "+ref+"(t *testing.T)")
				case "web":
					ok = strings.Contains(webSrc, `test("`+ref+`"`)
				case "android":
					if android == "" {
						continue // checked where ccdash-android is at hand
					}
					ok = strings.Contains(android, "fun "+ref+"(") || strings.Contains(android, "fun `"+ref+"`(")
				default:
					t.Errorf("%s: unknown e2e driver %q", f.ID, drv)
				}
				if !ok {
					t.Errorf("%s: %s e2e %q does not exist", f.ID, drv, ref)
				}
			}
		}
	}
}

// androidTests is the ccdash-android test sources under
// $CCDASH_ANDROID_DIR ("" when unset).
func androidTests() string {
	dir := os.Getenv("CCDASH_ANDROID_DIR")
	if dir == "" {
		return ""
	}
	var b strings.Builder
	_ = filepath.Walk(filepath.Join(dir, "app/src"), func(p string, info os.FileInfo, err error) error {
		if err == nil && strings.HasSuffix(p, ".kt") && (strings.Contains(p, "/test/") || strings.Contains(p, "/androidTest/")) {
			x, _ := os.ReadFile(p)
			b.Write(x)
		}
		return nil
	})
	return b.String()
}

// TestE2EDebt is the ratchet: every driver a feature needs (Needs) has a
// flow, or is listed in e2e_todo; a listed driver that has a flow fails
// too, so the debt list only shrinks. The count is the yardstick.
func TestE2EDebt(t *testing.T) {
	need, debt := 0, 0
	for _, f := range load(t) {
		todo := map[string]bool{}
		for _, d := range f.E2ETodo {
			todo[d] = true
		}
		for _, d := range f.Needs() {
			need++
			has := len(f.E2E[d]) > 0
			switch {
			case has && todo[d]:
				t.Errorf("%s: %s has e2e flows now — take it out of e2e_todo", f.ID, d)
			case !has && !todo[d]:
				t.Errorf("%s: needs a %s e2e flow (or, for now, \"%s\" in e2e_todo)", f.ID, d, d)
			case !has:
				debt++
			}
			delete(todo, d)
		}
		for d := range todo {
			t.Errorf("%s: e2e_todo lists %s, which it doesn't need", f.ID, d)
		}
	}
	t.Logf("e2e: %d of %d required feature × driver cells covered, %d to go", need-debt, need, debt)
}

// TestMarksPresent: a client claimed to offer a feature contains its mark
// (a route, function or tool name). Android's code lives in its own
// repository: set CCDASH_ANDROID_DIR to check it too.
func TestMarksPresent(t *testing.T) {
	read := func(globs ...string) string {
		var b strings.Builder
		for _, g := range globs {
			files, _ := filepath.Glob(g)
			for _, f := range files {
				if strings.HasSuffix(f, "_test.go") {
					continue
				}
				x, _ := os.ReadFile(f)
				b.Write(x)
			}
		}
		return b.String()
	}
	src := map[string]string{
		"web": read(filepath.Join(root(), "internal/hub/web/*.js")),
		"tui": read(filepath.Join(root(), "internal/tui/*.go"), filepath.Join(root(), "internal/store/*.go")),
		"mcp": read(filepath.Join(root(), "internal/mcpserver/*.go")),
	}
	if dir := os.Getenv("CCDASH_ANDROID_DIR"); dir != "" {
		var b strings.Builder
		_ = filepath.Walk(filepath.Join(dir, "app/src/main"), func(p string, info os.FileInfo, err error) error {
			if err == nil && strings.HasSuffix(p, ".kt") {
				x, _ := os.ReadFile(p)
				b.Write(x)
			}
			return nil
		})
		src["android"] = b.String()
	}
	for _, f := range load(t) {
		for p, mark := range f.Marks {
			body, ok := src[p]
			if !ok {
				continue
			}
			st := f.Platforms[p]
			if st != Yes && st != Partial {
				t.Errorf("%s: a mark for %s, which is %q", f.ID, p, st)
				continue
			}
			if !strings.Contains(body, mark) {
				t.Errorf("%s: %s is %q but its code has no %q", f.ID, p, st, mark)
			}
		}
	}
}

// TestCoverageSummary logs the yardstick (go test -v): features per state
// per platform, and how many name an e2e flow.
func TestCoverageSummary(t *testing.T) {
	fs := load(t)
	count := map[string]map[string]int{}
	withE2E := 0
	for _, f := range fs {
		for _, p := range Platforms {
			if count[p] == nil {
				count[p] = map[string]int{}
			}
			count[p][f.Platforms[p]]++
		}
		if len(f.E2E) > 0 {
			withE2E++
		}
		_ = f.Needs()
	}
	for _, p := range Platforms {
		c := count[p]
		t.Logf("%-8s yes %2d  partial %2d  no %2d  n/a %2d", p, c[Yes], c[Partial], c[No], c[NA])
	}
	t.Logf("%d features, %d with an e2e flow", len(fs), withE2E)
}
