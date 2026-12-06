package settings

import (
	"strings"
	"testing"
	"testing/quick"
	"unicode"

	"github.com/TakumaNakagame/ccdash/internal/proptest"
)

// TestValidModelIsOneSafeArgument: a model name becomes `claude --model
// <name>`, so whatever is accepted is one plain argument — never a flag
// (leading "-"), no space, quote, shell or control character.
func TestValidModelIsOneSafeArgument(t *testing.T) {
	f := func(in proptest.Tricky) bool {
		m := string(in)
		if !ValidModel(m) || m == "" {
			return true
		}
		if strings.HasPrefix(m, "-") || len(m) > 64 {
			return false
		}
		for _, r := range m {
			if r > unicode.MaxASCII || unicode.IsSpace(r) || unicode.IsControl(r) || strings.ContainsRune("'\"`$;|&<>()*?!~\\/", r) {
				return false
			}
		}
		return true
	}
	if err := quick.Check(f, &quick.Config{MaxCount: 20000}); err != nil {
		t.Fatal(err)
	}
}
