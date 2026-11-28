package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/nedanwr/fleet/internal/keys"
)

func open(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "Application Support", "plane.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, path
}

func newNode(id, tsID string) Node {
	k, _ := keys.Generate()
	return Node{ID: id, PublicKey: keys.Public(k), TailscaleID: tsID, Hostname: id,
		Profile: json.RawMessage(`{"os":"linux"}`)}
}

func TestPairing(t *testing.T) {
	ctx := context.Background()
	s, _ := open(t)
	now := time.Now()

	if err := s.AddToken(ctx, []byte("t1"), now, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := s.AddToken(ctx, []byte("old"), now.Add(-time.Hour), now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := s.AddToken(ctx, []byte("t2"), now, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	if err := s.PairNode(ctx, []byte("old"), newNode("a", "ts-a"), now); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("expired token: got %v", err)
	}
	if err := s.PairNode(ctx, []byte("nope"), newNode("a", "ts-a"), now); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("unknown token: got %v", err)
	}
	if err := s.PairNode(ctx, []byte("t1"), newNode("a", "ts-a"), now); err != nil {
		t.Fatal(err)
	}
	if err := s.PairNode(ctx, []byte("t1"), newNode("b", "ts-b"), now); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("reused token: got %v", err)
	}
	if err := s.PairNode(ctx, []byte("t2"), newNode("c", "ts-a"), now); !errors.Is(err, ErrDeviceTaken) {
		t.Fatalf("same device: got %v", err)
	}
	// A failed pairing must not burn the token.
	if err := s.PairNode(ctx, []byte("t2"), newNode("c", "ts-c"), now); err != nil {
		t.Fatalf("token burnt by failed pairing: %v", err)
	}

	n, err := s.Node(ctx, "a")
	if err != nil || n.TailscaleID != "ts-a" || string(n.Profile) != `{"os":"linux"}` {
		t.Fatalf("Node: %+v %v", n, err)
	}
	all, err := s.Nodes(ctx)
	if err != nil || len(all) != 2 {
		t.Fatalf("Nodes: %d %v", len(all), err)
	}
}

func TestRotateDeleteReopen(t *testing.T) {
	ctx := context.Background()
	s, path := open(t)
	now := time.Now()
	s.AddToken(ctx, []byte("t"), now, now.Add(time.Minute))
	n := newNode("a", "ts-a")
	if err := s.PairNode(ctx, []byte("t"), n, now); err != nil {
		t.Fatal(err)
	}

	k2, _ := keys.Generate()
	if err := s.RotateKey(ctx, "a", n.PublicKey, keys.Public(k2), now); err != nil {
		t.Fatal(err)
	}
	if err := s.RotateKey(ctx, "a", n.PublicKey, keys.Public(k2), now); !errors.Is(err, ErrKeyChanged) {
		t.Fatalf("stale rotate: got %v", err)
	}
	if err := s.SetProfile(ctx, "a", "box", json.RawMessage(`{"os":"darwin"}`), now); err != nil {
		t.Fatal(err)
	}
	if err := s.Touch(ctx, "a", now); err != nil {
		t.Fatal(err)
	}

	// Survives a restart.
	s.Close()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.Node(ctx, "a")
	if err != nil || !got.PublicKey.Equal(keys.Public(k2)) || got.Hostname != "box" ||
		got.LastSeen.Unix() != now.Unix() || got.KeyRotatedAt.IsZero() {
		t.Fatalf("after reopen: %+v %v", got, err)
	}

	if err := s.DeleteNode(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Node(ctx, "a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted node: got %v", err)
	}
	if err := s.DeleteNode(ctx, "a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("double delete: got %v", err)
	}
	var c int
	s.db.QueryRow(`SELECT COUNT(*) FROM profiles`).Scan(&c)
	if c != 0 {
		t.Fatal("profile not deleted with node")
	}
}
