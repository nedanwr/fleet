package node

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/nedanwr/fleet/internal/proto"
)

// A call cancelled midway through its input (the plane cancels or the session
// drops) must unblock both the handler reading it and the read loop feeding it.
func TestCallInputInterrupted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c := &Call{ctx: ctx, input: make(chan []byte), gone: make(chan struct{})}
	var got strings.Builder
	copied := make(chan error, 1)
	go func() { _, err := io.Copy(&got, c); copied <- err }()
	c.deliver(&proto.Frame{Payload: []byte("half a file")}) // taken by the copy

	cancel()
	select {
	case err := <-copied:
		if !errors.Is(err, context.Canceled) || got.String() != "half a file" {
			t.Fatalf("copy = %q, %v; want the first frame then context.Canceled", got.String(), err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Read stayed blocked after cancellation")
	}

	delivered := make(chan struct{})
	go func() { c.deliver(&proto.Frame{Payload: []byte("rest")}); close(delivered) }()
	select {
	case <-delivered:
	case <-time.After(5 * time.Second):
		t.Fatal("deliver blocked the read loop on a cancelled call")
	}
}
