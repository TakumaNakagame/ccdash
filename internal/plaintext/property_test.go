package plaintext

import (
	"strings"
	"testing"
	"testing/quick"
	"unicode"
	"unicode/utf8"

	"github.com/TakumaNakagame/ccdash/internal/proptest"
)

// TestCheckPassesOnlyPlainText pins the rule behind messages between
// sessions and handoff-mcp (a keystroke must never answer a dialog, run a
// slash command or switch modes): anything Check lets through starts with
// none of / ! # -, has no control character but newline and tab, fits Max,
// and passes Check again unchanged.
func TestCheckPassesOnlyPlainText(t *testing.T) {
	f := func(in proptest.Tricky) bool {
		out, err := Check(string(in))
		if err != nil {
			return true
		}
		if out == "" || strings.ContainsAny(out[:1], "/!#-") || utf8.RuneCountInString(out) > Max {
			return false
		}
		for _, r := range out {
			if r != '\n' && r != '\t' && unicode.IsControl(r) {
				return false
			}
		}
		again, err := Check(out)
		return err == nil && again == out
	}
	if err := quick.Check(f, &quick.Config{MaxCount: 20000}); err != nil {
		t.Fatal(err)
	}
}
