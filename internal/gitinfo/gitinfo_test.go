package gitinfo

import (
	"context"
	"testing"
	"time"
)

func TestCached(t *testing.T) {
	calls := 0
	lookup = func(_ context.Context, cwd string) Info {
		calls++
		return Info{Repo: cwd, Branch: "b" + string(rune('0'+calls))}
	}
	clock := time.Unix(1000, 0)
	now = func() time.Time { return clock }
	t.Cleanup(func() { lookup, now, cache = Lookup, time.Now, map[string]cached{} })

	if got := Cached(context.Background(), "/r"); got.Branch != "b1" {
		t.Fatalf("first = %+v", got)
	}
	clock = clock.Add(cacheTTL - time.Second)
	if got := Cached(context.Background(), "/r"); got.Branch != "b1" || calls != 1 {
		t.Fatalf("within the TTL: %+v, %d calls", got, calls)
	}
	clock = clock.Add(2 * time.Second)
	if got := Cached(context.Background(), "/r"); got.Branch != "b2" || calls != 2 {
		t.Fatalf("after the TTL: %+v, %d calls", got, calls)
	}
	if got := Cached(context.Background(), ""); got != (Info{}) || calls != 2 {
		t.Fatalf("empty cwd ran git: %+v", got)
	}
}
