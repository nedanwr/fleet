package transport

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/nedanwr/fleet/internal/proto"
)

// pair returns the dialling and accepting ends of a wrapped WebSocket.
func pair(t *testing.T) (ctx context.Context, client, server *Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	accepted := make(chan *Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		accepted <- Wrap(ws)
	}))
	t.Cleanup(srv.Close)
	ws, _, err := websocket.Dial(ctx, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	client = Wrap(ws)
	t.Cleanup(func() { client.CloseNow() })
	select {
	case server = <-accepted:
	case <-ctx.Done():
		t.Fatal("server never accepted")
	}
	t.Cleanup(func() { server.CloseNow() })
	return ctx, client, server
}

func TestOversizedFrameClosesWithMessageTooBig(t *testing.T) {
	ctx, client, server := pair(t)
	// Bypass Send, whose encoder would refuse the frame before it hit the wire.
	go client.ws.Write(ctx, websocket.MessageBinary, make([]byte, proto.MaxFrameSize+1)) //nolint:errcheck

	if _, err := server.Recv(ctx); !errors.Is(err, websocket.ErrMessageTooBig) {
		t.Fatalf("server Recv: got %v, want ErrMessageTooBig", err)
	}
	if _, err := client.Recv(ctx); websocket.CloseStatus(err) != websocket.StatusMessageTooBig {
		t.Fatalf("client saw %v, want close status %v", err, websocket.StatusMessageTooBig)
	}
}

// A frame carrying the largest payload allowed gets through intact.
func TestMaxPayloadReachesPeer(t *testing.T) {
	ctx, client, server := pair(t)
	big := make([]byte, proto.MaxPayloadSize)
	for i := range big {
		big[i] = byte(i)
	}
	sent := make(chan error, 1)
	go func() { sent <- server.Send(ctx, proto.Chunk(7, proto.ChannelStdout, 0, big, true)) }()
	f, err := client.Recv(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	if f.Kind != proto.KindStream || f.ID != 7 || !bytes.Equal(f.Payload, big) {
		t.Fatalf("got %s id %d with %d bytes, not the payload sent", f.Kind, f.ID, len(f.Payload))
	}
}

func TestCloseCodesReachPeer(t *testing.T) {
	for _, code := range []websocket.StatusCode{websocket.StatusNormalClosure, websocket.StatusPolicyViolation, 4001} {
		t.Run(code.String(), func(t *testing.T) {
			ctx, client, server := pair(t)
			closed := make(chan error, 1)
			go func() { closed <- server.Close(code, "bye") }()
			_, err := client.Recv(ctx)
			var ce websocket.CloseError
			if !errors.As(err, &ce) || ce.Code != code || ce.Reason != "bye" {
				t.Fatalf("client saw %v, want close %v %q", err, code, "bye")
			}
			select {
			case err := <-closed:
				if err != nil {
					t.Fatalf("Close: %v", err)
				}
			case <-ctx.Done():
				t.Fatal("closing handshake never finished")
			}
		})
	}
}
