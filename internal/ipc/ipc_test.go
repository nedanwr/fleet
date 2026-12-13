package ipc_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nedanwr/fleet/internal/ipc"
	"github.com/nedanwr/fleet/internal/proto"
)

// testAddr returns a socket address short enough for macOS's 104-byte limit.
func testAddr(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return fmt.Sprintf(`\\.\pipe\fleet-ipc-test-%d-%d`, os.Getpid(), time.Now().UnixNano())
	}
	dir, err := os.MkdirTemp("", "fipc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "s.sock")
}

// listen opens a listener at a fresh address that admits the current user.
func listen(t *testing.T) (string, net.Listener) {
	t.Helper()
	addr := testAddr(t)
	u, _ := user.Current() // SID only matters on Windows; Unix ignores it.
	ln, err := ipc.Listen(addr, ipc.Access{GID: -1, SID: u.Uid})
	if err != nil {
		t.Fatal(err)
	}
	return addr, ln
}

func serve(t *testing.T, h ipc.Handler) (string, <-chan ipc.Peer) {
	t.Helper()
	addr, ln := listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	peers := make(chan ipc.Peer, 8)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			peer, err := ipc.PeerOf(nc)
			if err != nil {
				t.Errorf("PeerOf: %v", err)
				nc.Close()
				continue
			}
			peers <- peer
			go ipc.Serve(ctx, nc, peer, proto.LocalHello(proto.RoleSupervisor, "test"), h)
		}
	}()
	t.Cleanup(func() {
		cancel()
		ln.Close()
		<-done
	})
	return addr, peers
}

func dial(t *testing.T, addr string) *ipc.Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	nc, err := ipc.Dial(ctx, addr)
	if err != nil {
		t.Fatal(err)
	}
	c, err := ipc.NewClient(nc, proto.LocalHello(proto.RoleNode, "test"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// blocking counts the block calls handler has entered.
var blocking atomic.Int32

func handler(ctx context.Context, call *ipc.Call) (any, error) {
	switch call.Method {
	case "echo":
		var s string
		if err := call.Decode(&s); err != nil {
			return nil, err
		}
		return s, nil
	case "stream":
		w := call.StreamWriter(proto.ChannelStdout)
		// Larger than one chunk, to check splitting and ordering.
		fmt.Fprint(w, strings.Repeat("a", 40<<10))
		fmt.Fprint(w, "end")
		call.Stream(proto.ChannelStderr, []byte("oops"))
		return "done", nil
	case "block":
		blocking.Add(1)
		<-ctx.Done()
		return nil, ctx.Err()
	case "fail":
		return nil, proto.Errorf(proto.CodeDenied, "no")
	case "crash":
		return nil, errors.New("plain error")
	}
	return nil, proto.Errorf(proto.CodeUnsupported, "unknown")
}

func TestCallsAndPeer(t *testing.T) {
	addr, peers := serve(t, handler)
	c := dial(t, addr)
	ctx := context.Background()

	var got string
	if err := c.Call(ctx, "echo", "hi", &got, nil); err != nil || got != "hi" {
		t.Fatalf("echo = %q, %v", got, err)
	}

	peer := <-peers
	want := fmt.Sprint(os.Getuid())
	if runtime.GOOS == "windows" {
		u, _ := user.Current()
		want = u.Uid
	}
	if peer.UserID != want {
		t.Errorf("peer uid %q, want %q", peer.UserID, want)
	}
	if runtime.GOOS != "windows" && peer.PID != os.Getpid() {
		t.Errorf("peer pid %d, want %d", peer.PID, os.Getpid())
	}

	var out, errOut strings.Builder
	err := c.Call(ctx, "stream", nil, &got, func(ch proto.Channel, b []byte) {
		if ch == proto.ChannelStdout {
			out.Write(b)
		} else {
			errOut.Write(b)
		}
	})
	if err != nil || got != "done" {
		t.Fatalf("stream = %q, %v", got, err)
	}
	if out.Len() != 40<<10+3 || !strings.HasSuffix(out.String(), "end") || errOut.String() != "oops" {
		t.Errorf("stream output: %d bytes stdout, stderr %q", out.Len(), errOut.String())
	}

	var pe *proto.Error
	if err := c.Call(ctx, "fail", nil, nil, nil); !errors.As(err, &pe) || pe.Code != proto.CodeDenied {
		t.Errorf("fail: %v", err)
	}
	if err := c.Call(ctx, "crash", nil, nil, nil); !errors.As(err, &pe) || pe.Code != proto.CodeInternal {
		t.Errorf("crash: %v", err)
	}
}

func TestCancel(t *testing.T) {
	addr, _ := serve(t, handler)
	c := dial(t, addr)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := c.Call(ctx, "block", nil, nil, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("block: %v", err)
	}
	// The connection is still usable afterwards.
	var got string
	if err := c.Call(context.Background(), "echo", "again", &got, nil); err != nil || got != "again" {
		t.Fatalf("echo after cancel = %q, %v", got, err)
	}
}

func TestConcurrentCalls(t *testing.T) {
	addr, _ := serve(t, handler)
	c := dial(t, addr)
	errs := make(chan error, 20)
	for i := range 20 {
		go func() {
			var got string
			want := fmt.Sprint(i)
			err := c.Call(context.Background(), "echo", want, &got, nil)
			if err == nil && got != want {
				err = fmt.Errorf("got %q, want %q", got, want)
			}
			errs <- err
		}()
	}
	for range 20 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
}

func TestServerGoneEndsCalls(t *testing.T) {
	addr, ln := listen(t)
	defer ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	h := func(ctx context.Context, call *ipc.Call) (any, error) { close(started); return handler(ctx, call) }
	go func() {
		nc, err := ln.Accept()
		if err == nil {
			ipc.Serve(ctx, nc, ipc.Peer{}, proto.LocalHello(proto.RoleSupervisor, "test"), h)
		}
	}()
	c := dial(t, addr)
	errc := make(chan error, 1)
	go func() { errc <- c.Call(context.Background(), "block", nil, nil, nil) }()
	<-started
	cancel()
	select {
	case err := <-errc:
		if err == nil {
			t.Fatal("call succeeded after the server went away")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("call did not end when the server went away")
	}
	select {
	case <-c.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("client not done")
	}
}

// Many calls at once, streaming, cancelled at random, with the client closing
// midway: calls work until then, fail cleanly after, and no goroutine leaks.
func TestCallLoad(t *testing.T) {
	addr, _ := serve(t, handler)
	c, blocked := dial(t, addr), blocking.Load()
	var ok, streamed atomic.Int32
	var wg sync.WaitGroup
	for i := range 60 {
		wg.Go(func() {
			method, ctx, cancel := "block", context.Background(), context.CancelFunc(func() {})
			if i%3 > 0 { // block calls end only with the connection
				method = []string{"stream", "echo"}[i%3-1]
				ctx, cancel = context.WithTimeout(ctx, time.Duration(1+rand.IntN(100))*time.Millisecond)
			}
			defer cancel()
			err := c.Call(ctx, method, "x", nil, func(proto.Channel, []byte) { streamed.Add(1) })
			if method == "block" && (err == nil || !strings.Contains(err.Error(), "connection closed")) {
				t.Errorf("block call: %v", err)
			} else if method != "block" && err == nil {
				ok.Add(1)
			}
		})
	}
	eventually(t, "calls to block, succeed and stream", func() bool {
		return blocking.Load()-blocked == 20 && ok.Load() >= 5 && streamed.Load() > 0
	})
	c.Close()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	eventually(t, "calls to end", func() bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	})
	if err := c.Call(context.Background(), "echo", "x", nil, nil); err == nil || !strings.Contains(err.Error(), "connection closed") {
		t.Fatalf("call after close: %v", err)
	}
	eventually(t, "ipc goroutines to end", func() bool { return ipcGoroutines() == 0 })
}

// ipcGoroutines counts goroutines running or started by ipc code. Counting
// every goroutine would also catch the named-pipe library's own, which come
// and go on Windows.
func ipcGoroutines() (n int) {
	buf := make([]byte, 1<<20)
	for runtime.Stack(buf, true) == len(buf) {
		buf = make([]byte, 2*len(buf))
	}
	for _, g := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
		if strings.Contains(g, "fleet/internal/ipc.") {
			n++
		}
	}
	return n
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}
