package paths

import "testing"

func TestPortFromEnv(t *testing.T) {
	for _, c := range []struct {
		in   string
		want int
	}{{"", 9123}, {"19123", 19123}, {"0", 9123}, {"65536", 9123}, {"x", 9123}, {"-1", 9123}, {"65535", 65535}} {
		if got := portFromEnv(c.in, 9123); got != c.want {
			t.Errorf("portFromEnv(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}
