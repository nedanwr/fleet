// Package ipc carries proto frames between the node supervisor and its
// clients (the worker and root-run CLI commands) over a local socket: a Unix
// domain socket, or a named pipe on Windows. There is no network listener.
//
// Every connection is peer-authenticated: the operating system reports the
// user behind the other end (see [PeerOf]), and the server decides what that
// user may call. The socket's file mode or pipe ACL is a second, coarser
// barrier on top.
//
// A connection starts with a hello exchange, then the client sends requests
// and the server answers each with one response or error, optionally preceded
// by stream frames (command output). The client may cancel an open call.
package ipc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"

	"github.com/nedanwr/fleet/internal/proto"
)

// Peer is the local process at the other end of a connection.
type Peer struct {
	UserID string // numeric uid on Unix, SID on Windows
	PID    int    // 0 if unknown
	Admin  bool   // root, SYSTEM or an elevated administrator
}

func (p Peer) String() string {
	if p.PID != 0 {
		return fmt.Sprintf("uid=%s pid=%d", p.UserID, p.PID)
	}
	return "uid=" + p.UserID
}

// Access says who besides root/SYSTEM may open a listening socket. The
// server still checks every peer itself.
type Access struct {
	GID int    // Unix: group owning the socket (mode 0660); negative leaves it as is
	SID string // Windows: user granted read/write on the pipe; empty for admins only
}

// conn frames a byte stream. Send is safe for concurrent use; Recv is not.
type conn struct {
	nc  net.Conn
	r   *proto.Reader
	wmu sync.Mutex
	w   *proto.Writer
}

func newConn(nc net.Conn) *conn {
	return &conn{nc: nc, r: proto.NewReader(nc), w: proto.NewWriter(nc)}
}

func (c *conn) send(f *proto.Frame) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.w.WriteFrame(f)
}

// hello sends local's hello, reads the peer's and negotiates a version. Both
// sides speak first, so the write runs alongside the read: a transport with no
// buffering (such as a named pipe with a zero-size buffer) would otherwise
// deadlock with each end blocked in its write. On error the caller closes the
// connection, which ends a write still in flight.
func (c *conn) hello(local proto.Hello, want proto.Role) (uint16, error) {
	f, err := local.Frame()
	if err != nil {
		return 0, err
	}
	werr := make(chan error, 1)
	go func() { werr <- c.send(f) }()
	rf, err := c.r.ReadFrame()
	if err != nil {
		return 0, err
	}
	if err := <-werr; err != nil {
		return 0, err
	}
	if rf.Kind == proto.KindError && rf.Error != nil {
		return 0, rf.Error
	}
	if rf.Kind != proto.KindHello {
		return 0, fmt.Errorf("ipc: expected hello, got %s", rf.Kind)
	}
	var remote proto.Hello
	if err := rf.DecodeBody(&remote); err != nil {
		return 0, fmt.Errorf("ipc: bad hello: %w", err)
	}
	if remote.Role != want {
		return 0, fmt.Errorf("ipc: peer is %q, want %q", remote.Role, want)
	}
	return proto.Negotiate(local, remote)
}

// streamChunk bounds stream frames so a chatty command cannot starve other
// calls on the connection.
const streamChunk = 32 << 10

// Call is one request being served.
type Call struct {
	ID     uint64
	Method string
	Peer   Peer

	body  []byte
	st    *proto.Streamer
	after []func()
}

// AfterReply registers f to run once the call's final response has been
// written, for actions (such as a restart) that would otherwise cut the reply
// off. It must be called from the handler.
func (c *Call) AfterReply(f func()) { c.after = append(c.after, f) }

// Decode unmarshals the request parameters into v.
func (c *Call) Decode(v any) error {
	f := proto.Frame{Header: proto.Header{Kind: proto.KindRequest, Body: c.body}}
	if err := f.DecodeBody(v); err != nil {
		return proto.Errorf(proto.CodeBadRequest, "bad %s parameters: %v", c.Method, err)
	}
	return nil
}

// Stream sends data on channel ch ahead of the final response. It is safe for
// concurrent use.
func (c *Call) Stream(ch proto.Channel, data []byte) error {
	return c.st.Stream(context.Background(), ch, data)
}

// StreamWriter returns an io.Writer that streams to channel ch.
func (c *Call) StreamWriter(ch proto.Channel) io.Writer { return c.st.Writer(context.Background(), ch) }

// Handler answers one call. Returning a *proto.Error sends it as is; any other
// error is reported as CodeInternal. ctx ends when the client cancels the call
// or the connection drops.
type Handler func(ctx context.Context, call *Call) (any, error)

// Serve runs the server side of one connection until it ends. It closes nc.
func Serve(ctx context.Context, nc net.Conn, peer Peer, local proto.Hello, h Handler) error {
	defer nc.Close()
	c := newConn(nc)
	if _, err := c.hello(local, proto.RoleNode); err != nil {
		if pe := (*proto.Error)(nil); errors.As(err, &pe) {
			c.send(proto.Fail(1, pe)) //nolint:errcheck
		}
		return err
	}

	ctx, cancelAll := context.WithCancel(ctx)
	var (
		mu    sync.Mutex
		calls = map[uint64]context.CancelFunc{}
		wg    sync.WaitGroup
	)
	defer func() {
		cancelAll()
		nc.Close()
		wg.Wait()
	}()
	go func() { // unblock ReadFrame when the server shuts down
		<-ctx.Done()
		nc.Close()
	}()

	for {
		f, err := c.r.ReadFrame()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		switch f.Kind {
		case proto.KindRequest:
			mu.Lock()
			if _, dup := calls[f.ID]; dup {
				mu.Unlock()
				c.send(proto.Fail(f.ID, proto.Errorf(proto.CodeBadRequest, "duplicate call id %d", f.ID))) //nolint:errcheck
				continue
			}
			cctx, cancel := context.WithCancel(ctx)
			calls[f.ID] = cancel
			mu.Unlock()
			call := &Call{ID: f.ID, Method: f.Method, Peer: peer, body: f.Body, st: proto.NewStreamer(f.ID, streamChunk, c.send)}
			wg.Add(1)
			go func() {
				defer wg.Done()
				res, err := h(cctx, call)
				mu.Lock()
				delete(calls, f.ID)
				mu.Unlock()
				cancel()
				c.send(proto.Reply(f.ID, res, err)) //nolint:errcheck // a dead conn ends the read loop
				for _, fn := range call.after {
					go fn()
				}
			}()
		case proto.KindCancel:
			mu.Lock()
			if cancel := calls[f.ID]; cancel != nil {
				cancel()
			}
			mu.Unlock()
		case proto.KindPing:
			c.send(&proto.Frame{Header: proto.Header{Kind: proto.KindPong, ID: f.ID}}) //nolint:errcheck
		default:
			return fmt.Errorf("ipc: unexpected %s frame from client", f.Kind)
		}
	}
}

// Client is the calling side of a connection. It is safe for concurrent use.
type Client struct {
	c       *conn
	ids     *proto.IDs
	pending proto.Pending
	done    chan struct{}
}

// NewClient performs the hello exchange on nc and starts reading responses.
// The peer must be a supervisor.
func NewClient(nc net.Conn, local proto.Hello) (*Client, error) {
	c := newConn(nc)
	if _, err := c.hello(local, proto.RoleSupervisor); err != nil {
		nc.Close()
		return nil, err
	}
	cl := &Client{c: c, ids: proto.NewIDs(proto.RoleNode), done: make(chan struct{})}
	go cl.readLoop()
	return cl, nil
}

// Done is closed when the connection ends.
func (cl *Client) Done() <-chan struct{} { return cl.done }

// Close closes the connection.
func (cl *Client) Close() error {
	err := cl.c.nc.Close()
	<-cl.done
	return err
}

func (cl *Client) readLoop() {
	defer close(cl.done)
	for {
		f, err := cl.c.r.ReadFrame()
		if err != nil {
			cl.pending.Close(fmt.Errorf("ipc: connection closed: %v", err))
			return
		}
		switch f.Kind {
		case proto.KindResponse, proto.KindError, proto.KindStream:
			// Reader allocates a fresh buffer per frame, so handing the
			// payload over is safe.
			cl.pending.Deliver(f, 0)
		}
	}
}

// StreamFunc receives stream frames for a call, in order.
type StreamFunc func(ch proto.Channel, data []byte)

// Call sends a request and waits for its result, decoding the response body
// into result (if non-nil) and passing stream frames to stream (if non-nil).
// If ctx ends first the call is cancelled on the server.
func (cl *Client) Call(ctx context.Context, method string, params, result any, stream StreamFunc) error {
	id := cl.ids.Next()
	req, err := proto.Request(id, method, params)
	if err != nil {
		return err
	}
	w, err := cl.pending.Open(id, 16, nil)
	if err != nil {
		return err
	}
	defer w.Done()
	if err := cl.c.send(req); err != nil {
		return err
	}
	f, err := w.Wait(ctx, func(f *proto.Frame) error {
		if stream != nil {
			stream(f.Channel, f.Payload)
		}
		return nil
	})
	if err != nil {
		if ctx.Err() != nil {
			cl.c.send(&proto.Frame{Header: proto.Header{Kind: proto.KindCancel, ID: id}}) //nolint:errcheck
		}
		return err
	}
	if result != nil {
		return f.DecodeBody(result)
	}
	return nil
}
