package plane

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCutHeadTail(t *testing.T) {
	b := []byte("line one\nline two\nline three\n")
	if got := string(cutHead(b, 14)); got != "line one\n" {
		t.Errorf("head %q", got)
	}
	if got := string(cutTail(b, 14)); got != "line three\n" {
		t.Errorf("tail %q", got)
	}
	u := []byte(strings.Repeat("é", 20)) // no newlines, 2-byte runes
	if h := cutHead(u, 7); !utf8.Valid(h) || len(h) != 6 {
		t.Errorf("head splits a rune: %q", h)
	}
	if tl := cutTail(u, 7); !utf8.Valid(tl) || len(tl) != 6 {
		t.Errorf("tail splits a rune: %q", tl)
	}
}

func TestClean(t *testing.T) {
	if got := string(clean([]byte("\x1b[1;31merror\x1b[0m: x\x1b]0;title\x07"))); got != "error: x" {
		t.Errorf("clean %q", got)
	}
}

func TestOutputQuery(t *testing.T) {
	var b strings.Builder
	for i := 1; i <= 100; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	data := []byte(b.String())
	run := func(q outputQuery) string {
		t.Helper()
		s, err := q.apply(data, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if s := run(outputQuery{StartLine: 99}); s != "[lines 99-100 of 100]\nline 99\nline 100\n" {
		t.Errorf("tail lines %q", s)
	}
	if s := run(outputQuery{StartLine: -1}); !strings.HasSuffix(s, "line 100\n") || strings.Contains(s, "line 99\n") {
		t.Errorf("negative start %q", s)
	}
	off := int64(0)
	if s := run(outputQuery{Offset: &off, Length: 7}); !strings.Contains(s, "line 1\n") || !strings.Contains(s, "[more: offset=7]") {
		t.Errorf("bytes %q", s)
	}
	s := run(outputQuery{Grep: `^line 5\d$`, Context: 1, MaxMatches: 3})
	if !strings.HasPrefix(s, "[10 matching lines of 100; showing the first 3]") ||
		!strings.Contains(s, "49- line 49\n50: line 50\n") || strings.Contains(s, "line 54") {
		t.Errorf("grep %q", s)
	}
	if s, _ := (outputQuery{StartLine: 1}).apply(data, 30); !strings.Contains(s, "[more: start_line=") {
		t.Errorf("limit %q", s)
	}
	if _, err := (outputQuery{Grep: "("}).apply(data, 100); err == nil {
		t.Error("bad regexp accepted")
	}
}

func TestNum(t *testing.T) {
	for in, want := range map[int]string{0: "0", 999: "999", 1000: "1,000", 1234567: "1,234,567"} {
		if got := num(in); got != want {
			t.Errorf("num(%d) = %q", in, got)
		}
	}
}

// A vault that cannot be read withholds output instead of passing a secret
// through unredacted.
func TestScrubWithheldWhenVaultUnreadable(t *testing.T) {
	p, st := newTestPlane(t, Config{})
	ctx := context.Background()
	const value = "hunter2-very-secret"
	if err := p.SetSecret(ctx, "api", []byte(value), []string{"*"}); err != nil {
		t.Fatal(err)
	}
	st.Close() // every read now fails
	if out := p.scrubString(ctx, "token is "+value); strings.Contains(out, value) {
		t.Fatalf("value leaked: %q", out)
	}
}
