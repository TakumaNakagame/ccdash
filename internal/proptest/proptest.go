// Package proptest has the generators the property tests share: random
// text made from pieces that tend to break input handling (separators,
// escapes, control characters, non-ASCII, URL and shell syntax), mixed
// with plain random runes. Tests use it with testing/quick.
package proptest

import (
	"math/rand"
	"reflect"
	"strings"
)

// Tricky is text built from tricky pieces; quick.Check generates it.
type Tricky string

var pieces = []string{
	"/", "//", "\\", "..", ".", "-", "--", "~", " ", "\t", "\n", "\r", "\x00", "\x1b", "\x7f", "\u0085", " ",
	"http:", "https://evil.example", "@", "%2f", "%5c", "%00", "?", "#", "&", ";", "|", "$(", "`", "'", "\"",
	"*", "!", "<", ">", "{", "}", "[", "]", "=", ":", ",",
	"a", "Z", "0", "9", "_", "abc", "file.png", ".env", "日本語", "é", "😀", "K", "ſ",
}

// Generate implements quick.Generator.
func (Tricky) Generate(r *rand.Rand, size int) reflect.Value {
	var b strings.Builder
	n := r.Intn(size + 1)
	for i := 0; i < n; i++ {
		if r.Intn(5) == 0 {
			b.WriteRune(rune(r.Intn(0x3000)))
			continue
		}
		b.WriteString(pieces[r.Intn(len(pieces))])
	}
	return reflect.ValueOf(Tricky(b.String()))
}
