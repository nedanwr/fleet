package node

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/proto"
)

// Handler answers a call the plane opens on a session. Returning a
// *proto.Error sends it as is; any other error is reported as CodeInternal.
// ctx ends when the plane cancels the call or the session drops.
type Handler func(ctx context.Context, call *Call) (any, error)

// streamChunk bounds the payload of stream frames a node sends.
const streamChunk = 256 << 10

// Call is one request from the plane being served.
type Call struct {
	ID     uint64
	Method string

	body json.RawMessage
	s    *Session
	ctx  context.Context // ends when the call is cancelled or the session drops

	mu  sync.Mutex
	seq map[proto.Channel]uint64

	// input carries stream frames the plane sends after its request (file
	// contents for a write); closed at EOF.
	input chan []byte
	eof   bool          // input closed; read loop only
	gone  chan struct{} // closed when the handler returns
	rest  []byte
}

// Decode unmarshals the request parameters into v.
func (c *Call) Decode(v any) error {
	if len(c.body) == 0 {
		c.body = json.RawMessage("{}")
	}
	if err := json.Unmarshal(c.body, v); err != nil {
		return proto.Errorf(proto.CodeBadRequest, "bad %s parameters: %v", c.Method, err)
	}
	return nil
}

// Stream sends data on channel ch ahead of the final response. It is safe for
// concurrent use; frames on one channel keep their order. ctx is checked
// between frames only: cancelling a write midway would close the connection.
func (c *Call) Stream(ctx context.Context, ch proto.Channel, data []byte) error {
	for len(data) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := min(len(data), streamChunk)
		c.mu.Lock()
		if c.seq == nil {
			c.seq = map[proto.Channel]uint64{}
		}
		c.seq[ch]++
		wctx, cancel := context.WithTimeout(c.s.ctx, gateway.IdleTimeout)
		err := c.s.conn.Send(wctx, proto.Chunk(c.ID, ch, c.seq[ch], data[:n], false))
		cancel()
		c.mu.Unlock()
		if err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

// Read reads the input the plane streams after the request. It returns
// io.EOF once the plane has sent its last frame, or the context's error if the
// call is cancelled or the session drops first.
func (c *Call) Read(p []byte) (int, error) {
	for len(c.rest) == 0 {
		select {
		case b, ok := <-c.input:
			if !ok {
				return 0, io.EOF
			}
			c.rest = b
		case <-c.ctx.Done():
			return 0, c.ctx.Err()
		}
	}
	n := copy(p, c.rest)
	c.rest = c.rest[n:]
	return n, nil
}

// deliver hands an input frame to the call. It blocks while the handler is
// behind, which pauses the read loop briefly; a handler that has returned or
// been cancelled drops the frame. It reports false when the handler took
// nothing for gateway.StallTimeout, for the read loop to cancel the call.
// Only the read loop calls it.
func (c *Call) deliver(f *proto.Frame) bool {
	if c.eof || c.ctx.Err() != nil {
		return true
	}
	if len(f.Payload) > 0 {
		select {
		case c.input <- f.Payload:
		default:
			t := time.NewTimer(gateway.StallTimeout)
			defer t.Stop()
			select {
			case c.input <- f.Payload:
			case <-c.gone:
				return true
			case <-c.ctx.Done():
				return true
			case <-t.C:
				return false
			}
		}
	}
	if f.EOF {
		c.eof = true
		close(c.input)
	}
	return true
}

// serveCall runs the handler for one request and sends its answer.
func (s *Session) serveCall(ctx context.Context, f *proto.Frame) {
	ctx, cancel := context.WithCancel(ctx)
	call := &Call{ID: f.ID, Method: f.Method, body: f.Body, s: s, ctx: ctx,
		input: make(chan []byte, 16), gone: make(chan struct{})}

	s.mu.Lock()
	if _, dup := s.inbound[f.ID]; dup || s.handler == nil {
		s.mu.Unlock()
		cancel()
		msg := proto.Errorf(proto.CodeUnsupported, "method %q not implemented", f.Method)
		if dup {
			msg = proto.Errorf(proto.CodeBadRequest, "duplicate call id %d", f.ID)
		}
		go s.send(proto.Fail(f.ID, msg))
		return
	}
	s.inbound[f.ID] = &inbound{call: call, cancel: cancel}
	h := s.handler
	s.mu.Unlock()

	go func() {
		defer cancel()
		res, err := h(ctx, call)
		close(call.gone)
		s.mu.Lock()
		delete(s.inbound, f.ID)
		s.mu.Unlock()
		s.reply(ctx, call, res, err)
	}()
}

type inbound struct {
	call   *Call
	cancel context.CancelFunc
}

func (s *Session) reply(ctx context.Context, call *Call, res any, err error) {
	if err != nil {
		var pe *proto.Error
		if !errors.As(err, &pe) {
			pe = proto.Errorf(proto.CodeInternal, "%v", err)
		}
		s.send(proto.Fail(call.ID, pe))
		return
	}
	body, err := json.Marshal(res)
	if err != nil {
		s.send(proto.Fail(call.ID, proto.Errorf(proto.CodeInternal, "encoding result: %v", err)))
		return
	}
	if len(body) > proto.MaxBody {
		if err := call.Stream(context.WithoutCancel(ctx), proto.ChannelResult, body); err != nil {
			return
		}
		body = nil
	}
	s.send(&proto.Frame{Header: proto.Header{Kind: proto.KindResponse, ID: call.ID, Body: body}})
}

// CallPlane sends a request to the plane on the call's session, for what a
// handler needs from it mid-call (resolving secrets).
func (c *Call) CallPlane(ctx context.Context, method string, params, result any) error {
	return c.s.Call(ctx, method, params, result)
}
