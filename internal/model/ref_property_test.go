package model

import (
	"strings"
	"testing"
	"testing/quick"
)

// TestRefRoundTrip pins 0f255f2 (refs shown and matched across machines):
// the ref a session is shown with always finds it — as shown, lower-cased,
// as "#N" or as "N" — and never finds another number.
func TestRefRoundTrip(t *testing.T) {
	f := func(l uint8, n uint32, other uint32) bool {
		letter := ""
		if l%3 != 0 {
			letter = string(rune('A' + int(l)%26))
		}
		num := int64(n%100000) + 1
		ref := RefOf(letter, num)
		if !MatchesRef(ref, letter, num) || !MatchesRef(strings.ToLower(ref), letter, num) ||
			!MatchesRef("#"+itoa(num), letter, num) || !MatchesRef(itoa(num), letter, num) {
			return false
		}
		m := int64(other%100000) + 1
		return m == num || !MatchesRef(ref, letter, m)
	}
	if err := quick.Check(f, &quick.Config{MaxCount: 20000}); err != nil {
		t.Fatal(err)
	}
}

// TestConsecutiveColorsDiffer pins the session colour stride: sessions
// numbered next to each other never get the same colour from the palette.
func TestConsecutiveColorsDiffer(t *testing.T) {
	f := func(n uint32) bool {
		a := Session{Num: int64(n%1000000) + 1}
		b := Session{Num: a.Num + 1}
		return a.Color() != b.Color()
	}
	if err := quick.Check(f, &quick.Config{MaxCount: 20000}); err != nil {
		t.Fatal(err)
	}
}

func itoa(n int64) string {
	return strings.TrimSpace(strings.Replace(RefOf("", n), "#", "", 1))
}
