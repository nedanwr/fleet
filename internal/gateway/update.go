package gateway

import (
	"crypto/ed25519"
	"fmt"
	"strconv"
	"time"
)

// MethodUpdate is how the plane updates a node's binary. The new binary is
// streamed as the call's input; the worker stages it and hands it to the
// supervisor, which checks the plane's signature on the request (so an
// agent command running as the worker's user cannot trigger an update), the
// release signature where there is one, and the hash, before installing it
// and restarting.
const MethodUpdate = "node.update"

// NodeUpdate is the plane's signed order to install one exact binary. Sig is
// over UpdatePayload.
type NodeUpdate struct {
	NodeID  string `json:"node_id"`
	SHA256  string `json:"sha256"` // lowercase hex
	Size    int64  `json:"size"`
	Version string `json:"version,omitempty"` // release version, if the binary is from a signed release
	Nonce   []byte `json:"nonce"`
	Time    int64  `json:"ts"`
	Sig     []byte `json:"sig"`
}

// UpdateRequest is the body of a MethodUpdate call. Manifest and
// ManifestSig are the release's manifest.json and manifest.json.sig, when
// the binary comes from a signed release (see package release).
type UpdateRequest struct {
	Update      NodeUpdate `json:"update"`
	Manifest    []byte     `json:"manifest,omitempty"`
	ManifestSig []byte     `json:"manifest_sig,omitempty"`
}

// UpdateResult answers MethodUpdate. The node restarts on the new binary
// right after sending it.
type UpdateResult struct {
	From       string `json:"from"`
	To         string `json:"to,omitempty"`
	Restarting bool   `json:"restarting"`
	// Trust says what authorised the binary: "release" (signed by the
	// release key) or "elevation" (unsigned, accepted because the plane may
	// already run commands as root on the node).
	Trust string `json:"trust"`
}

const ctxUpdate = "fleet/v1/node-update\x00"

// UpdatePayload is what the plane signs to update a node:
// nonce || plane_id || node_id || ts || sha256 || size || version.
func UpdatePayload(nonce []byte, planeID, nodeID string, ts int64, sha string, size int64, version string) []byte {
	b := payload(ctxUpdate, nonce, planeID, nodeID, ts)
	b = appendString(b, sha)
	b = appendString(b, strconv.FormatInt(size, 10))
	return appendString(b, version)
}

// SignUpdate builds a NodeUpdate signed by the plane's key.
func SignUpdate(key ed25519.PrivateKey, planeID, nodeID, sha string, size int64, version string, now time.Time) NodeUpdate {
	u := NodeUpdate{NodeID: nodeID, SHA256: sha, Size: size, Version: version, Nonce: NewNonce(), Time: now.Unix()}
	u.Sig = ed25519.Sign(key, UpdatePayload(u.Nonce, planeID, nodeID, u.Time, sha, size, version))
	return u
}

// VerifyUpdate checks a NodeUpdate against the pinned plane key: node,
// timestamp window and signature. Replay of the nonce is the caller's to
// check, with a NonceCache.
func VerifyUpdate(planePub ed25519.PublicKey, planeID, nodeID string, u NodeUpdate, now time.Time) error {
	if u.NodeID != nodeID {
		return fmt.Errorf("update is for node %q, not %q", u.NodeID, nodeID)
	}
	if len(u.Nonce) != NonceSize {
		return fmt.Errorf("nonce is %d bytes", len(u.Nonce))
	}
	return Verify(planePub, Proof{Time: u.Time, Sig: u.Sig}, now, func(ts int64) []byte {
		return UpdatePayload(u.Nonce, planeID, nodeID, ts, u.SHA256, u.Size, u.Version)
	})
}
