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

// TestE2ERefsExist: the flows a feature names are real tests — a Go test
// in internal/e2e, or "web: <title>" for a Playwright test in e2e/web.
func TestE2ERefsExist(t *testing.T) {
	var goSrc, webSrc strings.Builder
	for _, g := range []struct {
		glob string
		into *strings.Builder
	}{{"internal/e2e/*_test.go", &goSrc}, {"e2e/web/tests/*.spec.ts", &webSrc}} {
		files, _ := filepath.Glob(filepath.Join(root(), g.glob))
		for _, f := range files {
			b, _ := os.ReadFile(f)
			g.into.Write(b)
		}
	}
	for _, f := range load(t) {
		for _, ref := range f.E2E {
			if title, ok := strings.CutPrefix(ref, "web: "); ok {
				if !strings.Contains(webSrc.String(), `test("`+title+`"`) {
					t.Errorf("%s: no Playwright test titled %q in e2e/web/tests", f.ID, title)
				}
				continue
			}
			if !strings.Contains(goSrc.String(), "func "+ref+"(t *testing.T)") {
				t.Errorf("%s: no e2e test %s in internal/e2e", f.ID, ref)
			}
		}
	}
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
	}
	for _, p := range Platforms {
		c := count[p]
		t.Logf("%-8s yes %2d  partial %2d  no %2d  n/a %2d", p, c[Yes], c[Partial], c[No], c[NA])
	}
	t.Logf("%d features, %d with an e2e flow", len(fs), withE2E)
}
