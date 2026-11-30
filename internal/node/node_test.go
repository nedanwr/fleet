package node

import (
	"testing"
	"time"
)

func TestNormalizeURL(t *testing.T) {
	cases := map[string]string{
		"fleet":                            "http://fleet",
		"fleet.tail1234.ts.net":            "http://fleet.tail1234.ts.net",
		"https://fleet.tail1234.ts.net/":   "https://fleet.tail1234.ts.net",
		"http://100.64.0.1:8080/some/path": "http://100.64.0.1:8080",
	}
	for in, want := range cases {
		got, err := NormalizeURL(in)
		if err != nil || got != want {
			t.Errorf("NormalizeURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "ftp://fleet", "http://"} {
		if _, err := NormalizeURL(bad); err == nil {
			t.Errorf("NormalizeURL(%q): expected error", bad)
		}
	}
}

func TestBackoff(t *testing.T) {
	b := backoff{min: 100 * time.Millisecond, max: time.Second}
	for i := range 10 {
		d := b.next()
		if d > time.Second || d < 50*time.Millisecond {
			t.Fatalf("step %d: %v out of range", i, d)
		}
		if i > 5 && d < 500*time.Millisecond {
			t.Fatalf("step %d: %v did not reach the cap", i, d)
		}
	}
	b.reset()
	if d := b.next(); d > 100*time.Millisecond {
		t.Fatalf("after reset: %v", d)
	}
}
