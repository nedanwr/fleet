package nodestate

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

// LocalKeys reads the key files in a state directory directly. It
// implements node.Keys.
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
	_, err := os.Stat(k.State.PendingKeyPath())
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (k LocalKeys) PromotePendingKey(context.Context) error { return k.State.PromotePendingKey() }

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
		key, err = s.LoadPendingKey()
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
