// Package gateway defines how a node pairs with and authenticates to the
// plane: HTTP paths, handshake messages, signed payloads and replay checks.
// The plane side lives in internal/plane and the node side in internal/node;
// both build on the primitives here.
//
// # Pairing
//
// A node POSTs a [PairRequest] carrying a one-time join token and its public
// key to [PairPath]. The plane checks the token, records the key together
// with the Tailscale node ID of the caller (from WhoIs), and answers with a
// [PairResponse] carrying the plane's public key, which the node pins.
//
// # Handshake
//
// Every connection to [ConnectPath] (a WebSocket of [proto] frames) starts
// with a hello exchange and then:
//
//	node  -> plane  req auth.begin  Begin{node_id, node_nonce}
//	plane -> node   res             Challenge{plane_id, plane_nonce}
//	node  -> plane  req auth.prove  Proof{ts, sig(plane_nonce, node_id, plane_id, ts)}
//	plane -> node   res             Proof{ts, sig(node_nonce, plane_id, node_id, ts)}
//
// The plane accepts the node only if the caller's Tailscale node ID matches
// the one recorded at pairing, the signature verifies against the stored
// public key, the timestamp is within [ClockSkew] and the node's nonce has
// not been seen before. The node accepts the plane only if the plane ID and
// signature match the key pinned at pairing. Any failure ends the call with
// a [proto.CodeUnauthorized] error and closes the connection.
//
// # Parts
//
// A call that moves files may carry a ticket. The node then moves the big
// ones apart from the call's stream, in parts of up to 1 MiB: it sends part i
// of the call's nth big file with a PUT to [PartsPath]<ticket>/<n>/<i>, and
// fetches it with a GET, where ?got= names the part that arrived before. The
// plane takes these only while the call runs, from the Tailscale device of
// that node's session, and in the direction the call goes. A part is
// compressed if its Content-Encoding is gzip.
package gateway

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/nedanwr/fleet/internal/keys"
	"github.com/nedanwr/fleet/internal/proto"
)

// HTTP paths served by the plane on the tailnet.
const (
	PairPath    = "/v1/pair"
	ConnectPath = "/v1/connect"
	PartsPath   = "/v1/parts/"
)

// PartWorkers is how many parts a node moves at a time.
const PartWorkers = 16

// Methods on a plane–node connection. Auth methods are only valid during the
// handshake; node methods only after it.
const (
	MethodBegin     = "auth.begin"
	MethodProve     = "auth.prove"
	MethodProfile   = "node.profile"
	MethodRotateKey = "node.rotate_key"
)

// Handshake parameters.
const (
	NonceSize        = 32
	ClockSkew        = 60 * time.Second
	HandshakeTimeout = 15 * time.Second
)

// Liveness: the node pings every PingInterval; either side drops the
// connection after IdleTimeout without receiving a frame.
const (
	PingInterval = 20 * time.Second
	IdleTimeout  = 3 * PingInterval
)

// StallTimeout bounds how long a session's read loop waits on a call that
// is not taking its stream frames before aborting that call, so one slow
// consumer cannot stall the whole connection. A var for tests.
var StallTimeout = PingInterval / 2

// WebSocket close codes the plane uses to end an authenticated session.
// Untyped, so this package does not depend on the WebSocket library (the
// supervisor imports it).
const (
	CloseRevoked  = 4001 // node key deleted
	CloseReplaced = 4002 // a newer connection for the same node authenticated
	CloseShutdown = 4003 // plane is stopping
)

// PairRequest is the body of a POST to PairPath.
type PairRequest struct {
	Token     string  `json:"token"`
	PublicKey []byte  `json:"public_key"`
	Profile   Profile `json:"profile"`
}

// PairResponse answers a successful PairRequest.
type PairResponse struct {
	NodeID         string `json:"node_id"`
	PlaneID        string `json:"plane_id"`
	PlanePublicKey []byte `json:"plane_public_key"`
}

// Begin opens the handshake.
type Begin struct {
	NodeID string `json:"node_id"`
	Nonce  []byte `json:"nonce"`
}

// Challenge is the plane's answer to Begin.
type Challenge struct {
	PlaneID string `json:"plane_id"`
	Nonce   []byte `json:"nonce"`
}

// Proof is a timestamped signature over the peer's nonce. The node sends one
// as the auth.prove request and the plane returns one as its response.
type Proof struct {
	Time int64  `json:"ts"` // Unix seconds
	Sig  []byte `json:"sig"`
}

// RotateKey replaces the node's key. Sig is made with the current key over
// RotatePayload, so the plane knows the holder of the old key approved it.
type RotateKey struct {
	PublicKey []byte `json:"public_key"`
	Sig       []byte `json:"sig"`
}

// Profile describes a node. It is sent at pairing, after every handshake and
// whenever it changes; the plane caches it so agents can read it without
// touching the node.
type Profile struct {
	Hostname  string `json:"hostname"`
	OS        string `json:"os"`
	Arch      string `json:"arch"`
	OSVersion string `json:"os_version,omitempty"` // e.g. "Ubuntu 24.04.1 LTS", "macOS 15.1"
	Kernel    string `json:"kernel,omitempty"`
	CPUs      int    `json:"cpus,omitempty"`
	// Shell is the shell commands run in (bash, zsh, sh, powershell, pwsh).
	Shell    string `json:"shell,omitempty"`
	Software string `json:"software,omitempty"`
	Protocol uint16 `json:"protocol,omitempty"`
	// RunAs is the user agent work runs as, and Elevation the node's
	// elevate.exec setting (always, approve or off). Elevation is empty for
	// a node running without a supervisor, which cannot elevate.
	RunAs     string `json:"run_as,omitempty"`
	Elevation string `json:"elevation,omitempty"`
	// ElevationLocked means an admin on the node pinned the setting, so
	// the plane cannot change it.
	ElevationLocked bool   `json:"elevation_locked,omitempty"`
	Workspace       string `json:"workspace,omitempty"` // default working directory
	// PackageManagers and Toolchains (name to version) found on PATH.
	PackageManagers []string          `json:"package_managers,omitempty"`
	Toolchains      map[string]string `json:"toolchains,omitempty"`
	Services        []string          `json:"services,omitempty"` // running system services
}

// MethodMetrics is how a node sends a Metrics sample, every 30 seconds. A
// plane that answers it with proto.CodeUnsupported (older than
// v0.1.0-beta.6) gets no more samples on that session.
const MethodMetrics = "node.metrics"

// Metrics is one sample of a node's load. Byte counts are bytes; CPU and the
// network rates cover the time since the previous sample.
type Metrics struct {
	CPU       *float64  `json:"cpu,omitempty"`  // percent busy
	Load      []float64 `json:"load,omitempty"` // 1, 5 and 15 min; not on Windows
	MemTotal  uint64    `json:"mem_total"`
	MemUsed   uint64    `json:"mem_used"`
	MemAvail  uint64    `json:"mem_available"`
	SwapTotal uint64    `json:"swap_total"`
	SwapUsed  uint64    `json:"swap_used"`
	Disks     []Disk    `json:"disks,omitempty"`
	NetIn     float64   `json:"net_in"`  // bytes per second
	NetOut    float64   `json:"net_out"` // bytes per second
	Uptime    int64     `json:"uptime"`  // seconds
}

// Disk is one local filesystem.
type Disk struct {
	Path  string `json:"path"`
	Total uint64 `json:"total"`
	Used  uint64 `json:"used"`
}

// Domain-separation prefixes so a signature made for one purpose can never be
// accepted for another.
const (
	ctxNode   = "fleet/v1/node-auth\x00"
	ctxPlane  = "fleet/v1/plane-auth\x00"
	ctxRotate = "fleet/v1/rotate-key\x00"
)

// NodeProofPayload is what a node signs: nonce || node_id || plane_id || ts.
func NodeProofPayload(planeNonce []byte, nodeID, planeID string, ts int64) []byte {
	return payload(ctxNode, planeNonce, nodeID, planeID, ts)
}

// PlaneProofPayload is what the plane signs in return.
func PlaneProofPayload(nodeNonce []byte, planeID, nodeID string, ts int64) []byte {
	return payload(ctxPlane, nodeNonce, planeID, nodeID, ts)
}

// RotatePayload is what the old node key signs to approve newPub.
func RotatePayload(nodeID, planeID string, newPub []byte) []byte {
	b := []byte(ctxRotate)
	b = appendString(b, nodeID)
	b = appendString(b, planeID)
	return append(b, newPub...)
}

func payload(ctx string, nonce []byte, a, b string, ts int64) []byte {
	out := append([]byte(ctx), nonce...)
	out = appendString(out, a)
	out = appendString(out, b)
	return binary.BigEndian.AppendUint64(out, uint64(ts))
}

func appendString(b []byte, s string) []byte {
	b = binary.BigEndian.AppendUint16(b, uint16(len(s)))
	return append(b, s...)
}

// Sign makes a Proof over the payload built by build at time now.
func Sign(key ed25519.PrivateKey, now time.Time, build func(ts int64) []byte) Proof {
	ts := now.Unix()
	return Proof{Time: ts, Sig: ed25519.Sign(key, build(ts))}
}

// Verify checks a Proof's timestamp window and signature.
func Verify(pub ed25519.PublicKey, p Proof, now time.Time, build func(ts int64) []byte) error {
	skew := now.Sub(time.Unix(p.Time, 0))
	if skew > ClockSkew || skew < -ClockSkew {
		return fmt.Errorf("timestamp off by %s (limit %s)", skew.Round(time.Second), ClockSkew)
	}
	if len(p.Sig) != ed25519.SignatureSize || !ed25519.Verify(pub, build(p.Time), p.Sig) {
		return fmt.Errorf("bad signature")
	}
	return nil
}

// NewNonce returns NonceSize random bytes.
func NewNonce() []byte {
	b := make([]byte, NonceSize)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand never fails on supported platforms
	}
	return b
}

var idEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewNodeID returns a fresh random node ID such as "n-k3v9q2x7m4ab".
func NewNodeID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return "n-" + strings.ToLower(idEncoding.EncodeToString(b))[:12]
}

// PlaneID derives the plane's ID from its public key, so the ID cannot be
// claimed without the key.
func PlaneID(pub ed25519.PublicKey) string {
	return "p-" + keys.ShortHash(pub, 12)
}

// NonceCache remembers nonces for twice the clock skew window and reports
// reuse. It is safe for concurrent use.
type NonceCache struct {
	mu   sync.Mutex
	seen map[string]time.Time
	last time.Time
}

// Use records nonce at now and reports whether it was fresh.
func (c *NonceCache) Use(nonce []byte, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seen == nil {
		c.seen = make(map[string]time.Time)
	}
	if now.Sub(c.last) > ClockSkew {
		for k, t := range c.seen {
			if now.Sub(t) > 2*ClockSkew {
				delete(c.seen, k)
			}
		}
		c.last = now
	}
	k := string(nonce)
	if _, dup := c.seen[k]; dup {
		return false
	}
	c.seen[k] = now
	return true
}

// Unauthorized is the error sent to a peer that fails the handshake. It names
// only device, the peer's own Tailscale device, and is the same whatever the
// reason. Details are logged locally, so a prober learns nothing about nodes.
func Unauthorized(device string) *proto.Error {
	return proto.Errorf(proto.CodeUnauthorized, "authentication failed; this connection reached the plane as Tailscale device %s. "+
		"If that is not this machine, its own Tailscale may not be up yet", device)
}

// MethodSecrets is how a worker resolves the secret:// references in a
// command's environment when it starts. The plane answers only for secrets
// scoped to the calling node.
const MethodSecrets = "node.secrets"

// SecretsRequest names the secrets a command needs.
type SecretsRequest struct {
	Names []string `json:"names"`
}

// SecretsResponse carries their values.
type SecretsResponse struct {
	Values map[string]string `json:"values"`
}

// MethodSetElevation is how the plane changes a node's elevation setting
// (from the dashboard). The request is signed with the plane's key, so the
// supervisor can tell it came from the plane the node pinned at pairing and
// not from an agent command running as the worker's user, which can reach
// the supervisor too.
const MethodSetElevation = "node.set_elevation"

// SetElevation asks a node to change its elevation setting. Sig is the
// plane's signature over ElevationPayload.
type SetElevation struct {
	NodeID    string `json:"node_id"`
	Elevation string `json:"elevation"`
	Nonce     []byte `json:"nonce"`
	Time      int64  `json:"ts"`
	Sig       []byte `json:"sig"`
}

// ElevationResult answers SetElevation with the setting now in force.
type ElevationResult struct {
	Elevation string `json:"elevation"`
	Locked    bool   `json:"locked,omitempty"`
}

const ctxElevation = "fleet/v1/set-elevation\x00"

// ElevationPayload is what the plane signs to change a node's elevation:
// nonce || plane_id || node_id || ts || elevation.
func ElevationPayload(nonce []byte, planeID, nodeID, elevation string, ts int64) []byte {
	return appendString(payload(ctxElevation, nonce, planeID, nodeID, ts), elevation)
}

// SignElevation builds a SetElevation request signed by the plane's key.
func SignElevation(key ed25519.PrivateKey, planeID, nodeID, elevation string, now time.Time) SetElevation {
	req := SetElevation{NodeID: nodeID, Elevation: elevation, Nonce: NewNonce(), Time: now.Unix()}
	req.Sig = ed25519.Sign(key, ElevationPayload(req.Nonce, planeID, nodeID, elevation, req.Time))
	return req
}

// VerifyElevation checks a SetElevation request against the pinned plane
// key: node, timestamp window and signature. Replay of the nonce is the
// caller's to check, with a NonceCache.
func VerifyElevation(planePub ed25519.PublicKey, planeID, nodeID string, req SetElevation, now time.Time) error {
	return verifyOrder(planePub, nodeID, req.NodeID, req.Nonce, Proof{Time: req.Time, Sig: req.Sig}, now, func(ts int64) []byte {
		return ElevationPayload(req.Nonce, planeID, nodeID, req.Elevation, ts)
	})
}

// verifyOrder checks a plane order's node, nonce size, timestamp and signature.
func verifyOrder(planePub ed25519.PublicKey, nodeID, orderNode string, nonce []byte, p Proof, now time.Time, build func(ts int64) []byte) error {
	if orderNode != nodeID {
		return fmt.Errorf("order is for node %q, not %q", orderNode, nodeID)
	}
	if len(nonce) != NonceSize {
		return fmt.Errorf("nonce is %d bytes", len(nonce))
	}
	return Verify(planePub, p, now, build)
}
