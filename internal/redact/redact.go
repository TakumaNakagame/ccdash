// Package redact masks common secret patterns out of strings before they
// land in the SQLite database. We can't know every possible secret format,
// but the well-known token shapes are easy wins and dramatically lower the
// chance of an operator's API key showing up in a transcript view or in
// `ccdash sessions` output.
package redact

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// String runs every redaction pattern over s and returns the masked text.
// Pure function — safe to apply multiple times.
//
// Each pattern first asks a cheap question — could it match at all? — and
// the regexp runs only when the answer is yes (hook payloads are mostly
// text with no secret-shaped part, and the regexps cost most of a hook's
// handling). The answer must never be a wrong "no": TestStringMatchesRegexps
// checks the result against running every regexp.
func String(s string) string {
	if s == "" {
		return s
	}
	c := candidate{s: s}
	for _, p := range patterns {
		if !p.may(&c) {
			continue
		}
		if out := p.re.ReplaceAllString(c.s, p.repl); out != c.s {
			c = candidate{s: out}
		}
	}
	return c.s
}

// candidate is the text being masked with its ASCII-lowered copy, made on
// first use.
type candidate struct {
	s        string
	lower    string
	lowered  bool
	foldRune int8 // 0 unknown, 1 yes, -1 no
}

// low is s with ASCII letters lowered — what a (?i) pattern's ASCII
// letters match, except for the two non-ASCII runes Unicode folds onto
// ASCII letters (K KELVIN SIGN ~ k, ſ LONG S ~ s), which hasFoldRune
// covers.
func (c *candidate) low() string {
	if !c.lowered {
		b := []byte(c.s)
		for i, x := range b {
			if 'A' <= x && x <= 'Z' {
				b[i] = x + 'a' - 'A'
			}
		}
		c.lower, c.lowered = string(b), true
	}
	return c.lower
}

// hasFoldRune reports whether s holds a rune a (?i) regexp matches as an
// ASCII letter. Then every case-insensitive pattern must run.
func (c *candidate) hasFoldRune() bool {
	if c.foldRune == 0 {
		c.foldRune = -1
		if strings.ContainsRune(c.s, '\u212A') || strings.ContainsRune(c.s, '\u017F') {
			c.foldRune = 1
		}
	}
	return c.foldRune == 1
}

// has: s contains needle as is.
func has(needle string) func(*candidate) bool {
	return func(c *candidate) bool { return strings.Contains(c.s, needle) }
}

// hasFold: s contains one of the lower-case ASCII needles, ignoring ASCII
// case (or holds a fold rune, when the answer can't be known cheaply).
func hasFold(needles ...string) func(*candidate) bool {
	return func(c *candidate) bool {
		if c.hasFoldRune() {
			return true
		}
		l := c.low()
		for _, n := range needles {
			if strings.Contains(l, n) {
				return true
			}
		}
		return false
	}
}

func both(a, b func(*candidate) bool) func(*candidate) bool {
	return func(c *candidate) bool { return a(c) && b(c) }
}

// JSON parses raw as JSON, redacts every string value, and re-marshals.
// Falls back to running String over the raw bytes if parsing fails so we
// never leave un-masked content because of an unexpected shape.
func JSON(raw []byte) []byte { return JSONTrim(raw, 0) }

// JSONTrim is JSON that also cuts every string value longer than max bytes
// (0 = no limit) to its first max bytes, on a rune boundary, plus a
// "…[+N bytes]" note — for logs where a tool's whole output isn't wanted.
// Masking comes first, so a cut never splits a secret out of its pattern.
func JSONTrim(raw []byte, max int) []byte {
	if len(raw) == 0 {
		return raw
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return []byte(trim(String(string(raw)), max))
	}
	walk(&v, max)
	out, err := json.Marshal(v)
	if err != nil {
		return []byte(trim(String(string(raw)), max))
	}
	return out
}

// trim cuts s to max bytes (see JSONTrim); max 0 keeps it whole.
func trim(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…[+" + strconv.Itoa(len(s)-cut) + " bytes]"
}

func walk(v *any, max int) {
	switch t := (*v).(type) {
	case string:
		*v = trim(String(t), max)
	case map[string]any:
		for k, vv := range t {
			// Mask keys that scream "secret" entirely, regardless of value
			// shape (some shells store creds in nested objects).
			if isSensitiveKey(k) {
				t[k] = redacted
				continue
			}
			walk(&vv, max)
			t[k] = vv
		}
	case []any:
		for i := range t {
			walk(&t[i], max)
		}
	}
}

const redacted = "<REDACTED>"

var sensitiveKeys = map[string]struct{}{
	"password": {}, "passwd": {}, "secret": {}, "token": {},
	"api_key": {}, "apikey": {}, "auth": {}, "authorization": {},
	"access_key": {}, "access_token": {}, "private_key": {},
	"client_secret": {}, "session_key": {},
}

func isSensitiveKey(k string) bool {
	lower := strings.ToLower(k)
	if _, ok := sensitiveKeys[lower]; ok {
		return true
	}
	// Heuristic: any key containing both a "secret-ish" word and ending in
	// _key / _token / _secret. e.g. "github_token", "openai_api_key".
	for _, suffix := range []string{"_token", "_key", "_secret", "_password", "_passwd"} {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

type pattern struct {
	re   *regexp.Regexp
	repl string
	// may is false only when re cannot match (see String).
	may func(*candidate) bool
}

// patterns intentionally err on the side of redacting too much rather than
// too little. The cost of a false positive (slightly less readable log) is
// way lower than the cost of a missed secret.
var patterns = []pattern{
	// AWS access key id (deterministic prefix + 16 base32-ish chars).
	{regexp.MustCompile(`AKIA[0-9A-Z]{16}`), "AKIA<REDACTED>", has("AKIA")},
	// AWS secret access key (40 base64-ish chars after a likely-name).
	{regexp.MustCompile(`(?i)aws[_-]?secret[_-]?access[_-]?key["'\s:=]+["']?[A-Za-z0-9/+=]{40}["']?`),
		"aws_secret_access_key=<REDACTED>", hasFold("secret")},
	// GitHub personal access tokens.
	{regexp.MustCompile(`ghp_[A-Za-z0-9]{36,}`), "ghp_<REDACTED>", has("ghp_")},
	{regexp.MustCompile(`gho_[A-Za-z0-9]{36,}`), "gho_<REDACTED>", has("gho_")},
	{regexp.MustCompile(`ghs_[A-Za-z0-9]{36,}`), "ghs_<REDACTED>", has("ghs_")},
	// Anthropic / OpenAI / generic sk- keys.
	{regexp.MustCompile(`sk-[A-Za-z0-9_\-]{20,}`), "sk-<REDACTED>", has("sk-")},
	// Generic Bearer / Basic auth headers.
	{regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._\-+/=]{8,}`), "Bearer <REDACTED>", hasFold("bearer")},
	{regexp.MustCompile(`(?i)basic\s+[A-Za-z0-9+/=]{8,}`), "Basic <REDACTED>", hasFold("basic")},
	// URL credentials: scheme://user:pass@host
	{regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.\-]*://)[^/\s@]+:[^/\s@]+@`), "${1}<REDACTED>@", both(has("://"), has("@"))},
	// KEY=VALUE in shell-ish strings where KEY screams "secret".
	{regexp.MustCompile(`(?i)\b([A-Z][A-Z0-9_]*?(?:TOKEN|KEY|SECRET|PASSWORD|PASSWD)[A-Z0-9_]*)\s*=\s*['"]?([^\s'"]{4,})['"]?`),
		"${1}=<REDACTED>", both(has("="), hasFold("token", "key", "secret", "passw"))},
	// --password=... / --token=... command line flags.
	{regexp.MustCompile(`(?i)(--?(?:password|token|api[_-]?key|secret)[\s=])([^\s]+)`),
		"${1}<REDACTED>", both(has("-"), hasFold("password", "token", "api", "secret"))},
}
