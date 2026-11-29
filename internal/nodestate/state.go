// Package nodestate is a node's state directory: the pairing record, the
// node key and the checks that sign with it. It is shared by the supervisor
// and the network-facing node package, and deliberately imports nothing that
// talks to the network, so the privileged supervisor stays small.
package nodestate

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/nedanwr/fleet/internal/keys"
)

// Config is what pairing records about the plane. It lives in node.json in
// the state directory, next to the node's private key.
type Config struct {
	NodeID         string `json:"node_id"`
	PlaneID        string `json:"plane_id"`
	PlaneURL       string `json:"plane_url"`
	PlanePublicKey []byte `json:"plane_public_key"`
}

// ErrNotPaired is returned when the state directory has no pairing.
var ErrNotPaired = errors.New("node is not paired; run `fleet node pair` first")

// State is a node's state directory.
type State struct {
	Dir string
}

// ConfigPath is the pairing record.
func (s State) ConfigPath() string { return filepath.Join(s.Dir, "node.json") }

// KeyPath is the node's private key.
func (s State) KeyPath() string { return filepath.Join(s.Dir, "node.key") }

// PendingKeyPath holds a new key during rotation until the plane confirms it.
func (s State) PendingKeyPath() string { return filepath.Join(s.Dir, "node.key.new") }

// DefaultDir is the system state directory when running as root or an
// elevated administrator (the supervisor's), and the user's config directory
// otherwise (an unsupervised node).
func DefaultDir() string {
	if Privileged() {
		return systemDir()
	}
	if d, err := os.UserConfigDir(); err == nil {
		return filepath.Join(d, "fleet-node")
	}
	return ".fleet-node"
}

// Secure restricts the state directory to its owner (Unix) or to SYSTEM and
// Administrators (Windows), creating it if needed. The supervisor calls it so
// the worker can never read the node key.
func (s State) Secure() error { return secureDir(s.Dir) }

// LoadConfig reads the pairing record.
func (s State) LoadConfig() (*Config, error) {
	b, err := os.ReadFile(s.ConfigPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotPaired
	} else if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("node: %s: %w", s.ConfigPath(), err)
	}
	if c.NodeID == "" || c.PlaneID == "" || c.PlaneURL == "" || len(c.PlanePublicKey) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("node: %s is incomplete; pair again", s.ConfigPath())
	}
	return &c, nil
}

// SaveConfig writes the pairing record.
func (s State) SaveConfig(c *Config) error {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return keys.WriteFileAtomic(s.ConfigPath(), append(b, '\n'), 0o600)
}

// LoadKey reads the node's current private key.
func (s State) LoadKey() (ed25519.PrivateKey, error) { return keys.Load(s.KeyPath()) }

// LoadPendingKey reads the key left by an interrupted rotation.
func (s State) LoadPendingKey() (ed25519.PrivateKey, error) { return keys.Load(s.PendingKeyPath()) }

// PromotePendingKey makes the pending key current.
func (s State) PromotePendingKey() error { return os.Rename(s.PendingKeyPath(), s.KeyPath()) }

// RemovePendingKey discards a pending key.
func (s State) RemovePendingKey() { os.Remove(s.PendingKeyPath()) } //nolint:errcheck

// Unpair removes the pairing record so the machine can pair again. The key
// is kept.
func (s State) Unpair() error {
	err := os.Remove(s.ConfigPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
