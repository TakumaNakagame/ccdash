package server

import (
	"bytes"
	"math/rand"
	"testing"
	"testing/quick"
)

// TestStrFilterStreams pins 7b056ca (Claude Code's window title spilling
// onto the live pane): the filter keeps state across writes, so output cut
// into any chunks filters exactly as the whole does; it only ever drops
// bytes (>= 0x80), never adds or reorders; text with no escape passes
// unchanged.
func TestStrFilterStreams(t *testing.T) {
	alphabet := []byte{0x1b, ']', 'P', '_', '^', 'X', '\\', 0x07, 0x18, 0x1a, '[', '0', ';', 'a', 'Z', ' ',
		0xe2, 0x9c, 0xb3, 0xc3, 0xa9, 0x80, 0xff, '\n'}
	gen := func(r *rand.Rand) []byte {
		b := make([]byte, r.Intn(200))
		for i := range b {
			b[i] = alphabet[r.Intn(len(alphabet))]
		}
		return b
	}
	f := func(seed int64) bool {
		r := rand.New(rand.NewSource(seed))
		in := gen(r)
		var whole strFilter
		want := append([]byte(nil), whole.filter(in)...)
		var parts strFilter
		var got []byte
		for rest := in; len(rest) > 0; {
			n := 1 + r.Intn(len(rest))
			got = append(got, parts.filter(rest[:n])...)
			rest = rest[n:]
		}
		if !bytes.Equal(got, want) {
			return false
		}
		// a subsequence of the input, dropping only bytes >= 0x80
		i := 0
		for _, b := range in {
			if i < len(want) && want[i] == b {
				i++
			} else if b < 0x80 {
				return false
			}
		}
		if i != len(want) {
			return false
		}
		if bytes.IndexByte(in, 0x1b) < 0 && !bytes.Equal(want, in) {
			return false
		}
		return true
	}
	if err := quick.Check(f, &quick.Config{MaxCount: 20000}); err != nil {
		t.Fatal(err)
	}
}
