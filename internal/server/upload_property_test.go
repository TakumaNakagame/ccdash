package server

import (
	"strings"
	"testing"
	"testing/quick"
	"unicode"

	"github.com/TakumaNakagame/ccdash/internal/proptest"
)

// TestUploadNameIsOneSafeWord pins the upload naming rule (the chat pastes
// the path into claude, which reads it as one word): whatever name and
// content type the browser sends, the name part is letters, digits, - _ .
// only — no separator, space, quote or shell syntax — never "." or "..",
// and it starts with "-" or "." (it follows "<time>-<rand>").
func TestUploadNameIsOneSafeWord(t *testing.T) {
	cts := []string{"", "image/png", "image/jpeg", "application/pdf", "text/plain", "x/y"}
	f := func(name proptest.Tricky, ct uint8) bool {
		out := uploadName(string(name), cts[int(ct)%len(cts)])
		if out == "" || (out[0] != '-' && out[0] != '.') {
			return false
		}
		for _, r := range out {
			if !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' || r == '.') {
				return false
			}
		}
		return !strings.Contains(out, "/") && out != "." && out != ".."
	}
	if err := quick.Check(f, &quick.Config{MaxCount: 20000}); err != nil {
		t.Fatal(err)
	}
}
