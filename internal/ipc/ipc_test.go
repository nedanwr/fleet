package ipc_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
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

func serve(t *testing.T, h ipc.Handler) (string, <-chan ipc.Peer) {
	t.Helper()
	addr := testAddr(t)
	access := ipc.Access{GID: -1}
	if runtime.GOOS == "windows" {
		u, _ := user.Current()
		access.SID = u.Uid
	}
	ln, err := ipc.Listen(addr, access)
	if err != nil {
		t.Fatal(err)
	}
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
	addr := testAddr(t)
	access := ipc.Access{GID: -1}
	if runtime.GOOS == "windows" {
		u, _ := user.Current()
		access.SID = u.Uid
	}
	ln, err := ipc.Listen(addr, access)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		nc, err := ln.Accept()
		if err == nil {
			ipc.Serve(ctx, nc, ipc.Peer{}, proto.LocalHello(proto.RoleSupervisor, "test"), handler)
		}
	}()
	c := dial(t, addr)
	errc := make(chan error, 1)
	go func() { errc <- c.Call(context.Background(), "block", nil, nil, nil) }()
	time.Sleep(50 * time.Millisecond)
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
