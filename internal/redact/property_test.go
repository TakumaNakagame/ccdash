package redact

import (
	"encoding/json"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"testing/quick"
	"unicode"
	"unicode/utf8"
)

// reference is String without the cheap pre-checks: every regexp, in
// order. String must always give the same text.
func reference(s string) string {
	if s == "" {
		return s
	}
	for _, p := range patterns {
		s = p.re.ReplaceAllString(s, p.repl)
	}
	return s
}

// secretish builds text from the pieces the patterns look for — names,
// prefixes, separators, token bodies — in random case, mixed with plain
// words, Japanese, and the two runes Unicode folds onto ASCII letters
// (K KELVIN SIGN, ſ LONG S), which a case-insensitive regexp matches but a
// plain lower-casing doesn't produce.
type secretish string

var pieces = []string{
	"AKIA", "aws", "secret", "access", "key", "_", "-", "=", ":", " ", "\"", "'", "\n", "\t",
	"ghp_", "gho_", "ghs_", "sk-", "bearer", "basic", "Authorization: ", "token", "password",
	"passwd", "api", "--", "https://", "user", "@", "host", "/", "export ", "GH_TOKEN",
	"ABCDEFGHIJKLMNOP", "0123456789abcdefghij", "abcdefghijklmnopqrstuvwxyz0123456789",
	"QWERTYUIOPASDFGHJKLZ", "xyz", "日本語の文", "テスト", "é", "K", "ſ", "<REDACTED>",
}

func (secretish) Generate(r *rand.Rand, size int) reflect.Value {
	var b strings.Builder
	n := r.Intn(size + 1)
	for i := 0; i < n; i++ {
		p := pieces[r.Intn(len(pieces))]
		switch r.Intn(4) {
		case 0:
			p = strings.ToUpper(p)
		case 1:
			// random case per letter, sometimes a fold rune for k / s
			var q []rune
			for _, c := range p {
				switch {
				case (c == 'k' || c == 'K') && r.Intn(4) == 0:
					c = 'K'
				case (c == 's' || c == 'S') && r.Intn(4) == 0:
					c = 'ſ'
				case r.Intn(2) == 0:
					c = unicode.ToUpper(c)
				}
				q = append(q, c)
			}
			p = string(q)
		}
		b.WriteString(p)
	}
	return reflect.ValueOf(secretish(b.String()))
}

// TestStringMatchesRegexps: the pre-checks never skip a pattern that would
// have changed the text.
func TestStringMatchesRegexps(t *testing.T) {
	f := func(s secretish) bool { return String(string(s)) == reference(string(s)) }
	if err := quick.Check(f, &quick.Config{MaxCount: 20000, MaxCountScale: 1}); err != nil {
		t.Fatal(err)
	}
	// Arbitrary strings too (quick's own generator).
	g := func(s string) bool { return String(s) == reference(s) }
	if err := quick.Check(g, &quick.Config{MaxCount: 5000}); err != nil {
		t.Fatal(err)
	}
}

// TestStringFoldRunes pins the case the pre-checks would get wrong without
// hasFoldRune: a (?i) pattern matching through K / ſ.
func TestStringFoldRunes(t *testing.T) {
	for _, in := range []string{
		"GH_TOKEN=abcdefgh",                // KELVIN SIGN as the K of TOKEN
		"MY_ſECRET=abcdefgh",               // LONG S as the S of SECRET
		"--paſſword hunter2",               // flag
		"Authorization: Bearer abcdefghij", // plain, for contrast
	} {
		if got, want := String(in), reference(in); got != want {
			t.Errorf("String(%q) = %q, want %q", in, got, want)
		}
		if String(in) == in {
			t.Errorf("String(%q) masked nothing", in)
		}
	}
}

// FuzzStringMatchesRegexps is the same property for `go test -fuzz`.
func FuzzStringMatchesRegexps(f *testing.F) {
	for _, s := range []string{"", "GH_TOKEN=ghp_abcdefghijklmnopqrstuvwxyz0123456789", "MY_ſECRET=abcdefgh",
		"https://u:p@h/", "--token=x", "Bearer abcdefghijk", "AKIAABCDEFGHIJKLMNOP", "日本語 key=value"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if got, want := String(s), reference(s); got != want {
			t.Fatalf("String(%q) = %q, reference %q", s, got, want)
		}
	})
}

// benchPayload is a PostToolUse-sized payload with no secret in it.
func benchPayload() []byte {
	out := strings.Repeat("drwxr-xr-x 2 user user 4096 Dec  4 16:00 internal/server/some_file.go\n", 90)
	return []byte(`{"session_id":"s","tool_name":"Bash","tool_input":{"command":"ls -la","description":"List files"},"tool_response":{"stdout":` +
		strconvQuote(out) + `,"stderr":"","interrupted":false}}`)
}

func strconvQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, c := range s {
		switch c {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteRune(c)
		case '\n':
			b.WriteString(`\n`)
		default:
			b.WriteRune(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func BenchmarkJSON(b *testing.B) {
	p := benchPayload()
	b.SetBytes(int64(len(p)))
	for i := 0; i < b.N; i++ {
		JSON(p)
	}
}

func BenchmarkJSONReference(b *testing.B) {
	p := benchPayload()
	b.SetBytes(int64(len(p)))
	saved := patterns
	defer func() { patterns = saved }()
	all := make([]pattern, len(saved))
	for i, x := range saved {
		x.may = func(*candidate) bool { return true }
		all[i] = x
	}
	patterns = all
	for i := 0; i < b.N; i++ {
		JSON(p)
	}
}

// TestJSONTrim: a trimmed payload is still JSON, no string in it is longer
// than the cap plus its note, short strings are untouched, a cut never
// splits a rune, and masking happened first.
func TestJSONTrim(t *testing.T) {
	long := strings.Repeat("あ", 1000) + " GH_TOKEN=ghp_abcdefghijklmnopqrstuvwxyz0123456789"
	in := []byte(`{"short":"hi","long":` + strconvQuote(long) + `,"n":[1,"x"],"token":"t"}`)
	out := JSONTrim(in, 100)
	var v map[string]any
	if err := json.Unmarshal(out, &v); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if v["short"] != "hi" || v["token"] != redacted {
		t.Errorf("short / sensitive key changed: %v", v)
	}
	l := v["long"].(string)
	if !utf8.ValidString(l) || !strings.Contains(l, "…[+") || len(l) > 100+20 {
		t.Errorf("long = %q", l)
	}
	f := func(s secretish, n uint8) bool {
		max := int(n)%200 + 1
		got := trim(String(string(s)), max)
		whole := String(string(s))
		if len(whole) <= max {
			return got == whole
		}
		return utf8.ValidString(got) == utf8.ValidString(whole) && strings.HasPrefix(whole, strings.SplitN(got, "…[+", 2)[0])
	}
	if err := quick.Check(f, &quick.Config{MaxCount: 5000}); err != nil {
		t.Fatal(err)
	}
}
