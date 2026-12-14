package node

import (
	"context"
	"encoding/json"
	"io"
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

// Call is one request from the plane being served. Its Stream sends data on a
// channel ahead of the final response, checking ctx between frames only.
type Call struct {
	ID     uint64
	Method string
	*proto.Streamer

	body json.RawMessage
	s    *Session
	ctx  context.Context // ends when the call is cancelled or the session drops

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
	call := &Call{ID: f.ID, Method: f.Method, Streamer: proto.NewStreamer(f.ID, streamChunk, s.write),
		body: f.Body, s: s, ctx: ctx, input: make(chan []byte, 16), gone: make(chan struct{})}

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
		reply := proto.Reply(f.ID, res, err)
		if len(reply.Body) > proto.MaxResult {
			reply = proto.Fail(f.ID, proto.Errorf(proto.CodeInternal, "result of %d bytes exceeds %d", len(reply.Body), proto.MaxResult))
		} else if len(reply.Body) > proto.MaxBody {
			if call.Stream(context.Background(), proto.ChannelResult, reply.Body) != nil {
				return
			}
			reply.Body = nil
		}
		s.send(reply)
	}()
}

type inbound struct {
	call   *Call
	cancel context.CancelFunc
}

// CallPlane sends a request to the plane on the call's session, for what a
// handler needs from it mid-call (resolving secrets).
func (c *Call) CallPlane(ctx context.Context, method string, params, result any) error {
	return c.s.Call(ctx, method, params, result)
}
