package node

import (
	"context"
	"crypto/ed25519"
	"errors"
	"io/fs"
	"os"
	"time"

	"github.com/nedanwr/fleet/internal/gateway"
)

// ErrNoPendingKey means no key rotation was left half-done.
var ErrNoPendingKey = errors.New("no pending key")

// Keys gives a Client the node's pairing record and proves possession of the
// node key without handing the key over.
type Keys interface {
	// Config returns the pairing record.
	Config(ctx context.Context) (*Config, error)
	// SignProof signs gateway.NodeProofPayload for the plane's nonce at ts,
	// with the current key or, if pending, with the key left by an
	// interrupted rotation (ErrNoPendingKey if there is none).
	SignProof(ctx context.Context, nonce []byte, ts int64, pending bool) ([]byte, error)
	// HasPendingKey reports whether an interrupted rotation left a key.
	HasPendingKey(ctx context.Context) (bool, error)
	// PromotePendingKey makes the pending key current, once the plane has
	// accepted it.
	PromotePendingKey(ctx context.Context) error
}

// LocalKeys reads the key files in a state directory directly.
type LocalKeys struct {
	State State
}

func (k LocalKeys) Config(context.Context) (*Config, error) { return k.State.LoadConfig() }

func (k LocalKeys) SignProof(_ context.Context, nonce []byte, ts int64, pending bool) ([]byte, error) {
	cfg, err := k.State.LoadConfig()
	if err != nil {
		return nil, err
	}
	return k.State.SignProof(cfg, nonce, ts, pending)
}

func (k LocalKeys) HasPendingKey(context.Context) (bool, error) {
	_, err := os.Stat(k.State.pendingKeyPath())
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (k LocalKeys) PromotePendingKey(context.Context) error { return k.State.promotePendingKey() }

// SignProof signs a handshake proof for cfg with the state directory's
// current or pending key. It refuses nonces of the wrong size and timestamps
// the plane would reject anyway, so a signature can only ever answer a live
// challenge.
func (s State) SignProof(cfg *Config, nonce []byte, ts int64, pending bool) ([]byte, error) {
	if len(nonce) != gateway.NonceSize {
		return nil, errors.New("nonce has the wrong size")
	}
	if d := time.Since(time.Unix(ts, 0)); d > gateway.ClockSkew || d < -gateway.ClockSkew {
		return nil, errors.New("timestamp outside the handshake window")
	}
	var (
		key ed25519.PrivateKey
		err error
	)
	if pending {
		key, err = s.loadPendingKey()
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrNoPendingKey
		}
	} else {
		key, err = s.LoadKey()
	}
	if err != nil {
		return nil, err
	}
	return ed25519.Sign(key, gateway.NodeProofPayload(nonce, cfg.NodeID, cfg.PlaneID, ts)), nil
}
