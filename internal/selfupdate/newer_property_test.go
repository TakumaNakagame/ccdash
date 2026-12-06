package selfupdate

import (
	"fmt"
	"testing"
	"testing/quick"
)

// TestNewerIsAnOrder pins e83aca1 (the update check offered older
// releases): Newer is a strict order over versions — never newer than
// itself, never both ways, transitive — and a release is newer than its
// own pre-releases.
func TestNewerIsAnOrder(t *testing.T) {
	ver := func(a, b, c, pre uint8) string {
		v := fmt.Sprintf("v%d.%d.%d", a%3, b%3, c%3)
		if pre%3 == 1 {
			v += fmt.Sprintf("-rc.%d", pre%5)
		}
		return v
	}
	f := func(a1, b1, c1, p1, a2, b2, c2, p2, a3, b3, c3, p3 uint8) bool {
		x, y, z := ver(a1, b1, c1, p1), ver(a2, b2, c2, p2), ver(a3, b3, c3, p3)
		if Newer(x, x) {
			return false
		}
		if Newer(x, y) && Newer(y, x) {
			return false
		}
		if Newer(x, y) && Newer(y, z) && !Newer(x, z) {
			return false
		}
		return true
	}
	if err := quick.Check(f, &quick.Config{MaxCount: 20000}); err != nil {
		t.Fatal(err)
	}
	if !Newer("v1.7.0-rc.2", "v1.7.0") || Newer("v1.7.0", "v1.7.0-rc.2") {
		t.Error("a release must be newer than its pre-release, not the other way")
	}
}
