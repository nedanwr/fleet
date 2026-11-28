// Package transport carries proto frames over a WebSocket, one frame per
// binary message.
package transport

import (
	"context"
	"fmt"

	"github.com/coder/websocket"

	"github.com/nedanwr/fleet/internal/proto"
)

// Conn is a frame connection. Send may be called concurrently; Recv may not.
type Conn struct {
	ws *websocket.Conn
}

// Wrap adopts an accepted or dialled WebSocket.
func Wrap(ws *websocket.Conn) *Conn {
	ws.SetReadLimit(proto.MaxFrameSize)
	return &Conn{ws: ws}
}

// Send encodes and writes one frame.
func (c *Conn) Send(ctx context.Context, f *proto.Frame) error {
	b, err := proto.Encode(f)
	if err != nil {
		return err
	}
	return c.ws.Write(ctx, websocket.MessageBinary, b)
}

// Recv reads and decodes one frame. If ctx ends first the connection is
// closed, so use it as a liveness deadline rather than for polling.
func (c *Conn) Recv(ctx context.Context) (*proto.Frame, error) {
	typ, b, err := c.ws.Read(ctx)
	if err != nil {
		return nil, err
	}
	if typ != websocket.MessageBinary {
		return nil, fmt.Errorf("transport: unexpected %v message", typ)
	}
	return proto.Decode(b)
}

// Close performs the WebSocket closing handshake with code and reason.
func (c *Conn) Close(code websocket.StatusCode, reason string) error {
	return c.ws.Close(code, reason)
}

// CloseNow drops the connection without a closing handshake.
func (c *Conn) CloseNow() error { return c.ws.CloseNow() }

// Hello sends local's hello, reads the peer's and negotiates a version. The
// peer must have role want.
func Hello(ctx context.Context, c *Conn, local proto.Hello, want proto.Role) (proto.Hello, uint16, error) {
	f, err := local.Frame()
	if err != nil {
		return proto.Hello{}, 0, err
	}
	if err := c.Send(ctx, f); err != nil {
		return proto.Hello{}, 0, err
	}
	rf, err := c.Recv(ctx)
	if err != nil {
		return proto.Hello{}, 0, err
	}
	if rf.Kind == proto.KindError && rf.Error != nil {
		return proto.Hello{}, 0, rf.Error
	}
	if rf.Kind != proto.KindHello {
		return proto.Hello{}, 0, fmt.Errorf("transport: expected hello, got %s", rf.Kind)
	}
	var remote proto.Hello
	if err := rf.DecodeBody(&remote); err != nil {
		return proto.Hello{}, 0, fmt.Errorf("transport: bad hello: %w", err)
	}
	if remote.Role != want {
		return remote, 0, fmt.Errorf("transport: peer is %q, want %q", remote.Role, want)
	}
	v, err := proto.Negotiate(local, remote)
	return remote, v, err
}

// Call sends a request and waits for its response, decoding the body into
// result. It is for lock-step exchanges such as the handshake, where no other
// frames are expected; anything else is an error.
func Call(ctx context.Context, c *Conn, id uint64, method string, params, result any) error {
	req, err := proto.Request(id, method, params)
	if err != nil {
		return err
	}
	if err := c.Send(ctx, req); err != nil {
		return err
	}
	f, err := c.Recv(ctx)
	if err != nil {
		return err
	}
	if f.ID != id {
		return fmt.Errorf("transport: %s: got %s frame for id %d, want id %d", method, f.Kind, f.ID, id)
	}
	switch f.Kind {
	case proto.KindResponse:
		if result == nil {
			return nil
		}
		return f.DecodeBody(result)
	case proto.KindError:
		return f.Error
	default:
		return fmt.Errorf("transport: %s: unexpected %s frame", method, f.Kind)
	}
}

// Expect reads the next frame and checks that it is a request for method,
// decoding its body into params. It returns the request ID.
func Expect(ctx context.Context, c *Conn, method string, params any) (uint64, error) {
	f, err := c.Recv(ctx)
	if err != nil {
		return 0, err
	}
	if f.Kind != proto.KindRequest || f.Method != method {
		return f.ID, fmt.Errorf("transport: expected %s request, got %s %q", method, f.Kind, f.Method)
	}
	if err := f.DecodeBody(params); err != nil {
		return f.ID, fmt.Errorf("transport: bad %s body: %w", method, err)
	}
	return f.ID, nil
}

// Reply sends a response for id.
func Reply(ctx context.Context, c *Conn, id uint64, result any) error {
	f, err := proto.Response(id, result)
	if err != nil {
		return err
	}
	return c.Send(ctx, f)
}
