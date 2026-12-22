package proto

import (
	"fmt"
	"sync/atomic"
)

// Role identifies which end of a connection a peer is.
type Role string

const (
	RolePlane      Role = "plane"
	RoleNode       Role = "node"       // node worker talking to the plane
	RoleSupervisor Role = "supervisor" // node supervisor talking to its worker over local IPC
)

// Hello is the body of the first frame each side sends. Authentication
// (signed nonces, Tailscale identity) is a separate step that follows the
// version handshake and is defined by the gateway, not here.
type Hello struct {
	Role       Role     `json:"role"`
	MinVersion uint16   `json:"min"`
	MaxVersion uint16   `json:"max"`
	Software   string   `json:"sw,omitempty"`       // build version, for logs and the UI
	Features   []string `json:"features,omitempty"` // optional capabilities within the version
}

// Features a peer may advertise in its Hello. They mark optional
// capabilities within a protocol version; a peer that does not list one
// must be assumed not to have it. The plane refuses command execution to
// a node that sends none (from before v0.1.0-beta.2).
const (
	// FeatureReleaseCompat: the peer reads the compat statement of release
	// manifests, so a plane with it hands out node releases independent of
	// its own version, and a node with it is from such a release.
	FeatureReleaseCompat = "release-compat"
	// FeatureNodeUpdate: the node accepts node.update orders (it still
	// refuses them without a supervisor).
	FeatureNodeUpdate = "node-update"
	// FeatureParts: the node sends and fetches big files in parts, when a
	// call gives it a ticket for them (see gateway.PartsPath).
	FeatureParts = "parts"
)

// PlaneFeatures are the features this build's plane advertises to nodes.
func PlaneFeatures() []string { return []string{FeatureReleaseCompat} }

// NodeFeatures are the features this build's node worker advertises to the
// plane.
func NodeFeatures() []string { return []string{FeatureReleaseCompat, FeatureNodeUpdate, FeatureParts} }

// LocalHello returns the Hello this build sends for role.
func LocalHello(role Role, software string, features ...string) Hello {
	return Hello{
		Role:       role,
		MinVersion: MinVersion,
		MaxVersion: Version,
		Software:   software,
		Features:   features,
	}
}

// Frame wraps h in a hello frame.
func (h Hello) Frame() (*Frame, error) {
	body, err := marshalBody(h)
	if err != nil {
		return nil, err
	}
	return &Frame{Header: Header{Kind: KindHello, Body: body}}, nil
}

// Negotiate returns the highest protocol version both peers speak. Both sides
// run it on the pair of hellos and arrive at the same answer.
func Negotiate(local, remote Hello) (uint16, error) {
	for _, h := range []Hello{local, remote} {
		if h.MinVersion == 0 || h.MinVersion > h.MaxVersion {
			return 0, &Error{Code: CodeBadRequest, Message: fmt.Sprintf(
				"invalid version range %d..%d from %s", h.MinVersion, h.MaxVersion, h.Role)}
		}
	}
	v := min(local.MaxVersion, remote.MaxVersion)
	if v < max(local.MinVersion, remote.MinVersion) {
		return 0, &Error{Code: CodeVersionMismatch, Message: fmt.Sprintf(
			"no common protocol version: %s speaks %d..%d, %s speaks %d..%d",
			local.Role, local.MinVersion, local.MaxVersion,
			remote.Role, remote.MinVersion, remote.MaxVersion)}
	}
	return v, nil
}

// IDs allocates request IDs for one side of a connection. Either side may
// start calls, so the ID spaces are kept apart by parity: the plane (and a
// supervisor) use even IDs, a node worker uses odd IDs. A receiver can tell
// from an ID's parity who opened the call. Zero is never issued.
type IDs struct {
	next atomic.Uint64
}

// NewIDs returns an allocator for role.
func NewIDs(role Role) *IDs {
	ids := &IDs{}
	if role == RoleNode {
		ids.next.Store(1)
	} else {
		ids.next.Store(2)
	}
	return ids
}

// Next returns a fresh ID.
func (a *IDs) Next() uint64 { return a.next.Add(2) - 2 }

// OpenedBy reports which role allocated id on a plane-node connection.
func OpenedBy(id uint64) Role {
	if id%2 == 1 {
		return RoleNode
	}
	return RolePlane
}
