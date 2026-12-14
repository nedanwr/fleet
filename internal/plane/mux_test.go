package plane_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/node"
	"github.com/nedanwr/fleet/internal/proto"
)

// blocking counts the block calls muxHandler has entered.
var blocking atomic.Int32

// muxHandler serves the calls the multiplexing tests make.
func muxHandler(ctx context.Context, call *node.Call) (any, error) {
	switch call.Method {
	case "block":
		blocking.Add(1)
		<-ctx.Done()
		return nil, ctx.Err()
	case "stream":
		for range 8 {
			for _, ch := range []proto.Channel{proto.ChannelStdout, proto.ChannelStderr} {
				if err := call.Stream(ctx, ch, []byte(strings.Repeat("x", 1000))); err != nil {
					return nil, err
				}
			}
		}
	case "big": // a result of n sequential ints
		var p struct{ N int }
		if err := call.Decode(&p); err != nil {
			return nil, err
		}
		seq := make([]int, p.N)
		for i := range seq {
			seq[i] = i
		}
		return seq, nil
	case "read":
		if _, err := io.Copy(io.Discard, call); err != nil {
			return nil, err
		}
	}
	return "ok", nil
}

// runNode connects a node serving muxHandler and returns its ID and each
// session it opens. If redial is set, every dial after the first waits for it
// to close.
func (h *harness) runNode(redial <-chan struct{}) (string, <-chan *node.Session) {
	st, cfg := h.pair()
	c := h.client(st)
	c.Handler = muxHandler
	c.Profile = func() gateway.Profile { return gateway.Profile{Hostname: "mux"} }
	var dials atomic.Int32
	c.HTTPClient = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if dials.Add(1) > 1 && redial != nil {
			select {
			case <-redial:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
	ctx, cancel := context.WithCancel(context.Background())
	sessions := make(chan *node.Session, 8)
	c.OnConnect = func(s *node.Session) {
		select {
		case sessions <- s:
		case <-ctx.Done():
		}
	}
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	h.t.Cleanup(func() { cancel(); recv(h.t, (<-chan struct{})(done)) })
	h.reachable(cfg.NodeID)
	return cfg.NodeID, sessions
}

// reachable waits until a call to the node succeeds.
func (h *harness) reachable(id string) {
	h.t.Helper()
	waitFor(h.t, "a call to succeed", func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		return h.p.Call(ctx, id, "echo", nil, nil, nil, nil) == nil
	})
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// recv receives from ch, failing the test if nothing comes within 10s.
func recv[T any](t *testing.T, ch <-chan T) (v T) {
	t.Helper()
	select {
	case v = <-ch:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting")
	}
	return v
}

func unavailable(err error) bool {
	pe := (*proto.Error)(nil)
	return errors.As(err, &pe) && pe.Code == proto.CodeUnavailable
}

func TestNodeDropsMidCall(t *testing.T) {
	h := newHarness(t)
	id, sessions := h.runNode(nil)
	s, pending := recv(t, sessions), h.p.PendingCalls(id)
	errs, b := make(chan error, 1), blocking.Load()
	go func() { errs <- h.p.Call(context.Background(), id, "block", nil, nil, nil, nil) }()
	waitFor(t, "the call to reach the node", func() bool { return blocking.Load() > b })
	s.Close()
	if err := recv(t, errs); !unavailable(err) {
		t.Fatalf("call on a dropped node: %v", err)
	}
	if n := pending(); n != 0 {
		t.Fatalf("%d calls left pending", n)
	}
	recv(t, sessions)
	h.reachable(id)
}

// A session the plane has begun closing takes no new calls, even before its
// connection is gone.
func TestClosingSessionRefusesCalls(t *testing.T) {
	h := newHarness(t)
	id, _ := h.runNode(nil)
	h.p.MarkClosing(id)
	if err := h.p.Call(context.Background(), id, "echo", nil, nil, nil, nil); !unavailable(err) || !strings.Contains(err.Error(), "offline") {
		t.Fatalf("call on a closing session: %v", err)
	}
}

// Many calls at once, streaming both ways, cancelled at random, with the node
// dropping midway: calls work until then, fail cleanly after, none stays
// pending and no goroutine leaks.
func TestCallLoad(t *testing.T) {
	h := newHarness(t)
	redial := make(chan struct{})
	id, sessions := h.runNode(redial)
	s, pending := recv(t, sessions), h.p.PendingCalls(id)
	http.DefaultClient.CloseIdleConnections() // left from pairing
	base, blocked := runtime.NumGoroutine(), blocking.Load()
	var ok, streamed atomic.Int32
	var wg sync.WaitGroup
	for i := range 60 {
		wg.Go(func() {
			method, ctx, cancel := "block", context.Background(), context.CancelFunc(func() {})
			if i%4 > 0 { // block calls end only with the session
				method = []string{"stream", "echo", "read"}[i%4-1]
				ctx, cancel = context.WithTimeout(ctx, time.Duration(1+rand.IntN(200))*time.Millisecond)
			}
			defer cancel()
			var in io.Reader
			if method == "read" {
				in = bytes.NewReader(make([]byte, 600<<10))
			}
			err := h.p.Call(ctx, id, method, nil, in, func(proto.Channel, []byte) { streamed.Add(1) }, nil)
			if method == "block" && !unavailable(err) {
				t.Errorf("block call: %v", err)
			} else if method != "block" && err == nil {
				ok.Add(1)
			}
		})
	}
	waitFor(t, "calls to block, succeed and stream", func() bool {
		return blocking.Load()-blocked == 15 && ok.Load() >= 5 && streamed.Load() > 0
	})
	s.Close()
	waitDone(t, &wg)
	waitFor(t, "the plane to drop the node", func() bool { return !h.p.Online(id) })
	for range 40 {
		wg.Go(func() {
			if err := h.p.Call(context.Background(), id, "echo", nil, nil, nil, nil); !unavailable(err) {
				t.Errorf("call after the drop: %v", err)
			}
		})
	}
	waitDone(t, &wg)
	if n := pending(); n != 0 {
		t.Fatalf("%d calls left pending", n)
	}
	close(redial)
	recv(t, sessions)
	h.reachable(id)
	waitFor(t, "goroutines to settle", func() bool { return runtime.NumGoroutine() <= base })
}

func waitDone(t *testing.T, wg *sync.WaitGroup) {
	t.Helper()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	recv(t, (<-chan struct{})(done))
}

// A result too big for one frame arrives whole and in order; one over the
// cap fails on the node, before it streams anything, and leaves the session
// serving calls.
func TestBigResult(t *testing.T) {
	h := newHarness(t)
	id, sessions := h.runNode(nil)
	s, pending := recv(t, sessions), h.p.PendingCalls(id)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var seq []int
	if err := h.p.Call(ctx, id, "big", map[string]int{"n": 500_000}, nil, nil, &seq); err != nil {
		t.Fatal(err)
	}
	if len(seq) != 500_000 { // ~3.3 MB of JSON: several result chunks
		t.Fatalf("got %d ints", len(seq))
	}
	for i, v := range seq {
		if v != i {
			t.Fatalf("seq[%d] = %d", i, v)
		}
	}
	// ~20 MB of JSON, past the 16 MiB cap.
	err := h.p.Call(ctx, id, "big", map[string]int{"n": 2_500_000}, nil, nil, &seq)
	if pe := (*proto.Error)(nil); !errors.As(err, &pe) || pe.Code != proto.CodeInternal || !strings.HasPrefix(pe.Message, "result of ") {
		t.Fatalf("result over the cap: %v", err)
	}
	if n := pending(); n != 0 {
		t.Fatalf("%d calls left pending", n)
	}
	if err := h.p.Call(ctx, id, "echo", nil, nil, nil, nil); err != nil {
		t.Fatalf("call after an oversized result: %v", err)
	}
	select {
	case <-s.Done():
		t.Fatal("the oversized result cost the session")
	default:
	}
}
