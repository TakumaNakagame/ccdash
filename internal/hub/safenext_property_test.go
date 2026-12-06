package hub

import (
	"net/url"
	"strings"
	"testing"
	"testing/quick"

	"github.com/TakumaNakagame/ccdash/internal/proptest"
)

// TestSafeNextNeverLeaves pins baa9865 / 36dc6c8 (an open redirect after
// login): whatever `next` says, resolving the result against the hub stays
// on the hub — no scheme, no other host, no "//host" or "/\host" trick,
// no control character a browser might drop.
func TestSafeNextNeverLeaves(t *testing.T) {
	hubURL, _ := url.Parse("https://hub.example/")
	f := func(in proptest.Tricky) bool {
		out := safeNext(string(in))
		if out == "/" {
			return true
		}
		if out != string(in) || !strings.HasPrefix(out, "/") || strings.HasPrefix(out, "//") || strings.HasPrefix(out, "/\\") {
			return false
		}
		for _, r := range out {
			if r < 0x20 || r == 0x7f || r == '\\' {
				return false
			}
		}
		ref, err := url.Parse(out)
		return err == nil && hubURL.ResolveReference(ref).Host == "hub.example"
	}
	if err := quick.Check(f, &quick.Config{MaxCount: 20000}); err != nil {
		t.Fatal(err)
	}
}
