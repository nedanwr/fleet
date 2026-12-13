package node

import (
	"context"

	"github.com/nedanwr/fleet/internal/nodestate"
)

// The state directory lives in package nodestate, which the supervisor uses
// without linking this package's network code. These aliases keep the node
// API in one place.
type (
	// State is a node's state directory.
	State = nodestate.State
	// Config is what pairing records about the plane.
	Config = nodestate.Config
	// LocalKeys reads the key files in a state directory directly.
	LocalKeys = nodestate.LocalKeys
)

var (
	// ErrNotPaired is returned when the state directory has no pairing.
	ErrNotPaired = nodestate.ErrNotPaired
	// ErrNoPendingKey means no key rotation was left half-done.
	ErrNoPendingKey = nodestate.ErrNoPendingKey
)

// Privileged reports whether this process runs as root, SYSTEM or an
// elevated administrator.
func Privileged() bool { return nodestate.Privileged() }

// DefaultDir is the state directory to use; see nodestate.DefaultDir.
func DefaultDir() string { return nodestate.DefaultDir() }

// SystemDir is the supervisor's state directory.
func SystemDir() string { return nodestate.SystemDir() }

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
