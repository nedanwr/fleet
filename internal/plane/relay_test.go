package plane

import (
	"context"
	"io"
	"testing"

	"github.com/nedanwr/fleet/internal/xfer"
)

// A response the destination has given up, and fetched again, can still be
// under way when the part is dropped.
func TestRelayLateResponse(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tr, _, end := new(Plane).newTransfer(ctx, "", "")
	defer end()
	tr.relay()
	go tr.put(ctx, partID{1, 0}, xfer.NewPart([]byte("content"), false)) //nolint:errcheck
	late, err := tr.get(ctx, partID{1, 0}, -1)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := tr.get(ctx, partID{1, 0}, -1)
	if b, _ := io.ReadAll(retry); err != nil || string(b) != "content" {
		t.Fatalf("retry: %q, %v", b, err)
	}
	next := make(chan error)
	go func() {
		_, err := tr.get(ctx, partID{2, 0}, 0)
		next <- err
	}()
	if err := tr.put(ctx, partID{2, 0}, xfer.NewPart([]byte("next"), false)); err != nil || <-next != nil {
		t.Fatal("the next file did not go through")
	}
	if b, err := io.ReadAll(late); err != nil || string(b) != "content" {
		t.Fatalf("late response: %q, %v", b, err)
	}
}
