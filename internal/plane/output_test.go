package plane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/nedanwr/fleet/internal/mcp"
	"github.com/nedanwr/fleet/internal/store"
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
	// A tool error carrying the value is redacted, in the reply and in every
	// audit entry, the per-node ones included.
	fail := p.audited("t", func(_ context.Context, a *audit, _ json.RawMessage) (*mcp.Result, error) {
		a.extra = []store.AuditEntry{{Hostname: "n1", Error: "n1: " + value}}
		return nil, errors.New("token is " + value)
	})
	_, err := fail(ctx, nil)
	if err == nil || strings.Contains(err.Error(), value) || !strings.Contains(err.Error(), "[redacted secret://api]") {
		t.Fatalf("error not redacted: %v", err)
	}
	p.audited("t", func(context.Context, *audit, json.RawMessage) (*mcp.Result, error) {
		return nil, errors.New("token is " + value)
	})(ctx, nil)
	entries, err := st.Audit(ctx, store.AuditQuery{Limit: 10})
	if err != nil || len(entries) != 2 {
		t.Fatalf("audit %d entries (%v)", len(entries), err)
	}
	for _, e := range entries {
		if strings.Contains(e.Error, value) || !strings.Contains(e.Error, "[redacted secret://api]") {
			t.Fatalf("audit error not redacted: %q", e.Error)
		}
	}
	// A secret the vault key cannot open withholds output too: its value may
	// already be on a node.
	sec, err := st.Secret(ctx, "api")
	if err != nil {
		t.Fatal(err)
	}
	sec.Name, sec.Sealed = "broken", append([]byte{^sec.Sealed[0]}, sec.Sealed[1:]...)
	if err := st.PutSecret(ctx, sec, time.Now()); err != nil {
		t.Fatal(err)
	}
	p.secretsChanged()
	if out := p.scrubString(ctx, "token is "+value); strings.Contains(out, value) || !strings.Contains(out, "withheld") {
		t.Fatalf("output with an unreadable secret: %q", out)
	}
	st.Close() // every read now fails
	if out := p.scrubString(ctx, "token is "+value); strings.Contains(out, value) {
		t.Fatalf("value leaked: %q", out)
	}
	if _, err := fail(ctx, nil); err == nil || strings.Contains(err.Error(), value) {
		t.Fatalf("error leaked: %v", err)
	}
}
