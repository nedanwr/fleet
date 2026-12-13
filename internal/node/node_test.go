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
	b.reset(999 * time.Millisecond) // a flapping session keeps the delays
	if d := b.next(); d < 500*time.Millisecond {
		t.Fatalf("after short session: %v", d)
	}
	b.reset(time.Second)
	if d := b.next(); d > 100*time.Millisecond {
		t.Fatalf("after reset: %v", d)
	}
	unset := backoff{n: 5, max: -1} // an unset cap means a minute, not zero
	if unset.reset(time.Second); unset.n == 0 {
		t.Fatal("short session reset the backoff with an unset cap")
	}
}
