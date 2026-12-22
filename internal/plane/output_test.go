package plane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/nedanwr/fleet/internal/mcp"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/store"
	"github.com/nedanwr/fleet/internal/tools"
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

// Overlapping values are redacted as one, and a value cut at an edge of the
// output leaves no fragment there. Large inputs check that scrubbing stays
// linear for dense and near-miss repetitive values.
func TestScrubOverlapsAndCuts(t *testing.T) {
	p, _ := newTestPlane(t, Config{})
	ctx := context.Background()
	zz, qx := strings.Repeat("z", 32<<10), strings.Repeat("q", 32<<10)+"x"
	for name, v := range map[string]string{"long": "sk-live-ABCDEFGH-xyz", "short": "ABCDEFGH", "ov1": "1111-2222", "ov2": "2222-3333",
		"rep": "abcdeabcde", "zz": zz, "zz2": zz, "qx": qx} {
		if err := p.SetSecret(ctx, name, []byte(v), []string{"*"}); err != nil {
			t.Fatal(err)
		}
	}
	manyQ := strings.Repeat("q", 1<<20) + "y"
	manyCuts := strings.Repeat("…", 1<<20)
	for _, c := range []struct {
		in   string
		cut  int
		want string
	}{
		{"x sk-live-ABCDEFGH-xyz y ABCDEFGH", 0, "x [redacted secret://long] y [redacted secret://short]"},
		{"1111-2222-3333 or 2222-3333", 0, "[redacted secret://ov1] or [redacted secret://ov2]"},
		{"abcdeabcdeabcde!", 0, "[redacted secret://rep]!"}, // matches overlap themselves
		{"out sk-live-ABC", execCut(&tools.ExecResult{State: tools.JobTimedOut}), "out [redacted secret://long]"},
		{"-3333 tail", cutStart, "[redacted secret://ov2] tail"},
		{"live-AB", cutStart | cutEnd, "[redacted secret://long]"}, // a byte range inside a value
		{"out sk-live-ABC", 0, "out sk-live-ABC"},                  // not cut: ordinary text
		{"out sk-", cutEnd | cutStart, "out sk-"},                  // too short to matter
		{strings.Repeat("z", 4<<20), 0, "[redacted secret://zz]"},  // dense matches, one value per byte
		{manyQ, cutEnd | cutStart, manyQ},                          // near misses at both cuts
		{manyCuts, 0, manyCuts},                                    // bounded work per cut
	} {
		if got := string(p.scrubCut(ctx, []byte(c.in), c.cut)); got != c.want {
			t.Errorf("scrubCut(%.80q, %d)\n got %.200q\nwant %.200q", c.in, c.cut, got, c.want)
		}
	}
	// A node's gap that splits a value is no hiding place for its pieces.
	for in, gap := range map[string][]int{"x sk-live-ABCDEFGH-xyz": {6, 14}, "ABCDEFGH": {3, 6}} {
		var w strings.Builder
		p.renderStreamLimit(ctx, &w, "n", "", []byte(in), false, 1<<10, 0, gap)
		if strings.Contains(w.String(), "ABCD") {
			t.Errorf("value split by gap %v: %q", gap, w.String())
		}
	}
	// More values than a 16-bit index holds.
	for i := range 1 << 16 {
		p.redact.values = append(p.redact.values, newSecretValue(fmt.Sprint("n", i), fmt.Appendf(nil, "value-%06d", i)))
	}
	if got := p.scrubString(ctx, "x value-065535 y"); got != "x [redacted secret://n65535] y" {
		t.Errorf("last of many values: %q", got)
	}
}

func TestLockStateIsExclusive(t *testing.T) {
	dir := t.TempDir()
	first, err := lockState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := lockState(dir); err == nil {
		second.Close()
		t.Fatal("a second plane got the lock on the same state folder")
	}
	first.Close()
	again, err := lockState(dir)
	if err != nil {
		t.Fatalf("after the first plane stopped: %v", err)
	}
	again.Close()
}

// A node's samples are checked at the boundary, at most one per
// metricsEvery, dropped rather than block the reader when the queue is
// full, and those queued are stored when the plane closes.
func TestPutMetrics(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "plane.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	tok := []byte("t")
	if err := errors.Join(st.AddToken(ctx, tok, time.Now(), time.Now().Add(time.Hour)),
		st.PairNode(ctx, tok, store.Node{ID: "n", PublicKey: tok, TailscaleID: "ts"}, time.Now())); err != nil {
		t.Fatal(err)
	}
	p := &Plane{store: st, log: slog.New(slog.DiscardHandler), now: time.Now, samples: make(chan sample, 1), metricsDone: make(chan struct{})}
	s := &session{plane: p, nodeID: "n"}
	put := func(body string, want proto.Code) {
		t.Helper()
		var pe *proto.Error
		if err := s.putMetrics(json.RawMessage(body)); want == "" && err != nil || want != "" && (!errors.As(err, &pe) || pe.Code != want) {
			t.Fatalf("%s: %v, want %q", body, err, want)
		}
	}
	for _, bad := range []string{`{"cpu":101}`, `{"load":[1]}`, `{"mem_used":2,"mem_total":1}`,
		`{"disks":[{"path":"/","used":2,"total":1}]}`, `{"disks":[{"path":"` + strings.Repeat("a", maxDiskPath+1) + `"}]}`,
		`{"mem_used":9223372036854775808,"mem_total":9223372036854775808}`, `{"uptime":-1}`,
		`{"net_in":1e13}`, `{"load":[1e7,0,0]}`, `{"uptime":4000000000}`} {
		put(bad, proto.CodeBadRequest)
	}
	ok := `{"cpu":5,"load":[1,2,3],"mem_used":1,"mem_total":2,"disks":[{"path":"/","used":1,"total":2}]}`
	put(ok, "")
	put(ok, proto.CodeBadRequest) // too soon
	s.lastMetrics = time.Time{}
	put(ok, proto.CodeUnavailable) // queue full
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	p.keepMetrics(cctx)
	if _, _, err := st.LatestMetrics(ctx, "n"); err != nil {
		t.Fatalf("queued sample not stored on close: %v", err)
	}
}
