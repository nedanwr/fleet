package plane_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/node"
	"github.com/nedanwr/fleet/internal/plane"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/tools"
	"github.com/nedanwr/fleet/internal/xfer"
)

// link is a node's way to the plane, as a device of its own. wrap changes
// its connections after the first, which carries the session.
type link struct {
	*http.Client
	parts atomic.Int64 // requests for parts
	conns atomic.Int64
}

func (l *link) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasPrefix(r.URL.Path, gateway.PartsPath) {
		l.parts.Add(1)
	}
	return l.Client.Transport.(*http.Transport).RoundTrip(r)
}

func (h *harness) link(device string, wrap func(n int64, c net.Conn) net.Conn) *link {
	l := &link{}
	l.Client = &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: gateway.PartWorkers,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := new(net.Dialer).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			h.dev.conns.Store(c.LocalAddr().String(), device)
			if n := l.conns.Add(1); n > 1 && wrap != nil {
				c = wrap(n, c)
			}
			return c, nil
		}}}
	h.t.Cleanup(l.CloseIdleConnections)
	return l
}

// linkedNode starts a node on a link.
func (h *harness) linkedNode(name string, wrap func(int64, net.Conn) net.Conn, tweak func(*node.Client)) (string, *link) {
	h.dev.set("ts-" + name)
	l := h.link("ts-"+name, wrap)
	return h.startNodeWith(name, func(c *node.Client) {
		c.HTTPClient = &http.Client{Transport: l}
		if tweak != nil {
			tweak(c)
		}
	}), l
}

// badConn takes perMB for each MiB, and ends after left bytes: closed, or
// silent if hangs.
type badConn struct {
	net.Conn
	perMB time.Duration
	left  atomic.Int64
	hangs bool
}

func (c *badConn) use(n int) error {
	time.Sleep(time.Duration(n) * c.perMB >> 20)
	if c.left.Add(-int64(n)) > 0 {
		return nil
	}
	if !c.hangs {
		c.Conn.Close()
	}
	return net.ErrClosed
}

func (c *badConn) Write(b []byte) (int, error) {
	if err := c.use(len(b)); err != nil && c.hangs {
		return len(b), nil // lost on the way
	} else if err != nil {
		return 0, err
	}
	return c.Conn.Write(b)
}

func (c *badConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	for c.use(n) != nil && c.hangs && err == nil {
		n, err = c.Conn.Read(b)
	}
	return n, err
}

// bad breaks a node's first connections, the one numbered silent by hanging:
// four, as a part that meets five has failed. They end in the middle of a part.
func bad(perMB time.Duration, silent int64) func(int64, net.Conn) net.Conn {
	return func(n int64, c net.Conn) net.Conn {
		b := &badConn{Conn: c, perMB: perMB, hangs: n == silent}
		switch {
		case b.hangs:
			b.left.Store(1 << 20)
		case n < 6:
			b.left.Store((2*n-3)<<20 + 1<<19)
		default:
			b.left.Store(1 << 40)
		}
		return b
	}
}

func random(n int) string {
	b := make([]byte, n)
	rand.NewChaCha8([32]byte{byte(n)}).Read(b)
	return string(b)
}

// noTemp fails if a partial file is left in dir.
func noTemp(t *testing.T, dir string) {
	t.Helper()
	filepath.WalkDir(dir, func(p string, _ fs.DirEntry, _ error) error {
		if strings.Contains(p, ".fleet-part") {
			t.Errorf("left behind: %s", p)
		}
		return nil
	})
}

// Big files arrive whole over connections that break or hang, while the
// call's own stream is silent for longer than StallTimeout, with files of more
// than fits its buffers around them, or the rest of one that was cut off.
func TestBigFiles(t *testing.T) {
	old := gateway.StallTimeout
	gateway.StallTimeout = 250 * time.Millisecond
	t.Cleanup(func() { gateway.StallTimeout = old }) // after the harness ends
	testBigFiles(t, true)
}

// With a node that can't do parts they go in the stream. A busy machine may
// need more than 250 ms for a frame there, as it can hold all of 3.log.
func TestBigFilesInStream(t *testing.T) { testBigFiles(t, false) }

func testBigFiles(t *testing.T, inParts bool) {
	h := newHarness(t)
	wsA, a := h.linkedNode("node-a", bad(300*time.Millisecond, 5), nil)
	wsB, b := h.linkedNode("node-b", bad(500*time.Millisecond, 0), nil)
	files := map[string]string{
		"1.bin": random(24<<20 + 5), "2.bin": random(12 << 20), "3.log": strings.Repeat("a line of a log\n", 2<<20), "4.bin": random(xfer.PartsFrom),
	}
	src, down := filepath.Join(t.TempDir(), "src"), t.TempDir()
	for name, content := range files {
		writeFile(t, src, name, content)
	}
	if !inParts {
		h.p.DropFeatures(mustNodeID(t, h, "node-a"))
	}
	for _, step := range []struct {
		tool  string
		args  map[string]any
		dir   string
		links []*link
	}{
		{"fleet_sync", map[string]any{"source": src, "node": "node-a", "dest": "all"}, filepath.Join(wsA, "all"), []*link{a}},
		{"fleet_download", map[string]any{"node": "node-a", "path": "all", "dest": filepath.Join(down, "all")}, filepath.Join(down, "all"), []*link{a}},
		{"fleet_copy", map[string]any{"from": "node-a", "path": "all", "to": "node-b", "dest": "all"}, filepath.Join(wsB, "all"), []*link{a, b}},
	} {
		before := []int64{a.parts.Load(), b.parts.Load()}
		h.mustTool(step.tool, step.args)
		for name, content := range files {
			if got, _ := os.ReadFile(filepath.Join(step.dir, name)); string(got) != content {
				t.Fatalf("%s: %s arrived wrong (%d bytes)", step.tool, name, len(got))
			}
		}
		noTemp(t, step.dir)
		for i, l := range step.links {
			if used := l.parts.Load() > before[i]; used != inParts {
				t.Fatalf("%s: parts used %v, want %v", step.tool, used, inParts)
			}
		}
	}
	if !inParts {
		return
	}

	// 2.bin goes last by its size, but its rest is less than that.
	rest := t.TempDir()
	writeFile(t, rest, "1.bin", files["1.bin"])
	writeFile(t, rest, "2.bin", files["4.bin"]+files["2.bin"])
	os.MkdirAll(filepath.Join(wsB, "rest", xfer.Parts), 0o700)
	sum := sha256.Sum256([]byte(files["4.bin"] + files["2.bin"]))
	part := xfer.PartPath(filepath.Join(wsB, "rest"), "2.bin", xfer.HashString(sum[:]))
	writeFile(t, filepath.Dir(part), filepath.Base(part), files["4.bin"])
	h.mustTool("fleet_sync", map[string]any{"source": rest, "node": "node-b", "dest": "rest"}, "sent: 2.bin, 1.bin", "resumed: 2.bin")
}

// A call that is cancelled in the middle of a big file ends soon and leaves
// no partial file, but a sync keeps the start for the next one.
func TestCancelBigFile(t *testing.T) {
	h := newHarness(t)
	wrap := func(_ int64, c net.Conn) net.Conn {
		b := &badConn{Conn: c, perMB: 50 * time.Millisecond}
		b.left.Store(1 << 40)
		return b
	}
	wsA, a := h.linkedNode("node-a", wrap, nil)
	wsB, _ := h.linkedNode("node-b", wrap, nil)
	src, down := t.TempDir(), t.TempDir()
	content := random(60 << 20)
	writeFile(t, src, "big", content)
	writeFile(t, wsA, "sent", content)
	cancelled := func(tool string, args map[string]any) {
		t.Helper()
		ctx, cancel := context.WithCancel(plane.WithVia(context.Background(), "local"))
		go func(from int64) {
			for a.parts.Load() < from+40 && ctx.Err() == nil {
				time.Sleep(time.Millisecond)
			}
			cancel()
		}(a.parts.Load())
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": tool, "arguments": args}})
		start := time.Now()
		h.p.MCP().Handle(ctx, body)
		if ctx.Err() == nil || time.Since(start) > 10*time.Second {
			t.Fatalf("%s was not cancelled, or late", tool)
		}
	}
	cancelled("fleet_download", map[string]any{"node": "node-a", "path": "sent", "dest": filepath.Join(down, "got")})
	noTemp(t, down)
	cancelled("fleet_copy", map[string]any{"from": "node-a", "path": "sent", "to": "node-b", "dest": "got"})
	empty := func(dir string) bool { es, _ := os.ReadDir(dir); return len(es) == 0 }
	waitFor(t, "node-b to clean up", func() bool { return empty(wsB) })
	if !empty(down) {
		t.Fatal("a cancelled download left something")
	}

	sync := map[string]any{"source": filepath.Join(src, "big"), "node": "node-a"}
	cancelled("fleet_sync", sync)
	waitFor(t, "node-a to keep the start", func() bool { return exists(filepath.Join(wsA, xfer.Parts)) && !empty(filepath.Join(wsA, xfer.Parts)) })
	h.mustTool("fleet_sync", sync, "resumed: big")
	if got, _ := os.ReadFile(filepath.Join(wsA, "big")); string(got) != content {
		t.Fatalf("resumed to %d wrong bytes", len(got))
	}
	noTemp(t, wsA)
}

// A compromised node gets nowhere with parts other than those of its own
// running transfer, and a file it announces but does not send ends with its
// call.
func TestPartsRefused(t *testing.T) {
	h := newHarness(t)
	const size = 20<<20 + 5
	src := t.TempDir()
	writeFile(t, src, "big", random(size))
	writeFile(t, src, "other", random(size))
	put := func(l *link, path string, body []byte, gz bool) int {
		req, _ := http.NewRequest(http.MethodPut, h.url()+gateway.PartsPath+path, bytes.NewReader(body))
		if gz {
			req.Header.Set("Content-Encoding", "gzip")
		}
		res, err := l.Do(req)
		if err != nil {
			return 0
		}
		res.Body.Close()
		return res.StatusCode
	}
	get := func(l *link, path string) int {
		res, err := l.Get(h.url() + gateway.PartsPath + path)
		if err != nil {
			return 0
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		return res.StatusCode
	}
	var bomb bytes.Buffer
	zw := gzip.NewWriter(&bomb)
	zw.Write(make([]byte, 100<<20))
	zw.Close()
	part := make([]byte, xfer.PartSize)

	other := h.link("ts-node-b", nil)
	var own *link
	var ticket atomic.Value
	refused := func(what string, got int) {
		if got < 400 {
			t.Errorf("%s: answered %d", what, got)
		}
	}
	h.linkedNode("node-a", nil, func(c *node.Client) {
		own = h.link("ts-node-a", nil)
		inner := c.Handler
		c.Handler = func(ctx context.Context, call *node.Call) (any, error) {
			var req tools.DownloadRequest
			var sreq tools.SyncRequest
			if call.Method == tools.Sync && call.Decode(&sreq) == nil && sreq.Action == tools.SyncApply {
				refused("sync: another node's ticket", get(other, sreq.Ticket+"/1/0?got=-1"))
				refused("sync: PUT", put(own, sreq.Ticket+"/1/0", part, false))
				refused("sync: a part past the end", get(own, sreq.Ticket+"/1/99?got=-1"))
				if got := get(own, sreq.Ticket+"/1/0?got=-1"); got != http.StatusOK {
					t.Errorf("sync: its own part: %d", got)
				}
				res, err := inner(ctx, call)
				waitFor(t, "the source file to be replaced", func() bool { return os.Rename(filepath.Join(src, "other"), filepath.Join(src, "big")) == nil })
				refused("sync: another file by now", get(own, sreq.Ticket+"/1/0?got=-1"))
				return res, err
			}
			if call.Method != tools.Download || call.Decode(&req) != nil {
				return inner(ctx, call)
			}
			ticket.Store(req.Ticket)
			pk, _ := xfer.NewPacker(call.Writer(ctx, proto.ChannelData), tools.DownloadHeader{Path: "x"})
			pk.Parts = func(*os.File, int64, int64) error {
				t1 := req.Ticket + "/1/"
				refused("another node's ticket", put(other, t1+"0", part, false))
				refused("GET", get(own, t1+"0?got=-1"))
				refused("no ticket", put(own, "x/1/0", part, false))
				refused("a part past the end", put(own, t1+"20480", part, false))
				refused("a negative part", put(own, t1+"-1", part, false))
				refused("a part too long", put(own, t1+"0", append(part, 0), false))
				refused("a last part too long", put(own, t1+"20", part, false))
				refused("a part too short", put(own, t1+"0", part[1:], false))
				refused("a gzip bomb", put(own, t1+"0", bomb.Bytes(), true))
				if got := put(own, t1+"3", part, false); got != http.StatusOK {
					t.Errorf("its own part: %d", got)
				}
				return nil // the rest never comes
			}
			f := filepath.Join(t.TempDir(), "f")
			os.WriteFile(f, make([]byte, size), 0o600)
			_, err := pk.Add("f", f)
			return tools.DownloadResult{Path: "x", Files: 1}, err
		}
	})
	h.linkedNode("node-b", nil, nil)
	down := t.TempDir()
	h.mustTool("fleet_sync", map[string]any{"source": filepath.Join(src, "big"), "node": "node-a"})

	if r := h.tool("fleet_download", map[string]any{"node": "node-a", "path": "x", "dest": filepath.Join(down, "got")}); !r.isError {
		t.Fatalf("incomplete download: %s", r.text)
	}
	refused("a ticket after the call", put(own, fmt.Sprint(ticket.Load(), "/1/0"), part, false))
	if es, _ := os.ReadDir(down); len(es) != 0 {
		t.Fatalf("left behind: %v", es)
	}
}

// Revoking a node ends its download, also while the plane waits for parts it
// holds back and is stuck on what it sent after them.
func TestRevokeDuringDownload(t *testing.T) {
	h := newHarness(t)
	own := h.link("ts-node-a", nil)
	sent := make(chan string, 1)
	h.linkedNode("node-a", nil, func(c *node.Client) {
		c.Handler = func(ctx context.Context, call *node.Call) (any, error) {
			var req tools.DownloadRequest
			if call.Method != tools.Download || call.Decode(&req) != nil {
				return nil, errors.New("no")
			}
			w := call.Writer(ctx, proto.ChannelData)
			pk, _ := xfer.NewPacker(w, tools.DownloadHeader{Path: "x"})
			pk.Parts = func(*os.File, int64, int64) error { return nil }
			f := filepath.Join(t.TempDir(), "f")
			os.WriteFile(f, make([]byte, xfer.PartSize), 0o600)
			pk.Add("f", f)
			w.Write([]byte(random(400 << 10)))
			sent <- req.Ticket
			<-ctx.Done()
			return nil, ctx.Err()
		}
	})
	down, done := t.TempDir(), make(chan toolResult, 1)
	go func() {
		done <- h.tool("fleet_download", map[string]any{"node": "node-a", "path": "x", "dest": filepath.Join(down, "got")})
	}()
	ticket := <-sent
	time.Sleep(200 * time.Millisecond) // for the plane to get stuck
	if err := h.p.Revoke(context.Background(), mustNodeID(t, h, "node-a")); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-done:
		if !r.isError || !strings.Contains(r.text, "offline") && !strings.Contains(r.text, "disconnected") {
			t.Errorf("the download says: %s", r.text)
		}
	case <-time.After(5 * time.Second):
		t.Error("the download goes on")
	}
	req, _ := http.NewRequest(http.MethodPut, h.url()+gateway.PartsPath+ticket+"/1/0", bytes.NewReader(make([]byte, xfer.PartSize)))
	if res, err := own.Do(req); err != nil || res.StatusCode != http.StatusNotFound {
		t.Errorf("a part after the revocation: %v, %v", res, err)
	}
	if es, _ := os.ReadDir(down); len(es) != 0 {
		t.Errorf("left behind: %v", es)
	}
}
