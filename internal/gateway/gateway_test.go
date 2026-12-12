package gateway

import (
	"bytes"
	"testing"
	"time"

	"github.com/nedanwr/fleet/internal/keys"
)

func TestProofRoundTrip(t *testing.T) {
	k, _ := keys.Generate()
	pub := keys.Public(k)
	nonce := NewNonce()
	now := time.Now()
	build := func(ts int64) []byte { return NodeProofPayload(nonce, "n-a", "p-b", ts) }

	p := Sign(k, now, build)
	if err := Verify(pub, p, now.Add(30*time.Second), build); err != nil {
		t.Fatalf("valid proof rejected: %v", err)
	}
	if err := Verify(pub, p, now.Add(2*ClockSkew), build); err == nil {
		t.Fatal("stale proof accepted")
	}
	if err := Verify(pub, p, now.Add(-2*ClockSkew), build); err == nil {
		t.Fatal("future proof accepted")
	}
	other := func(ts int64) []byte { return NodeProofPayload(NewNonce(), "n-a", "p-b", ts) }
	if err := Verify(pub, p, now, other); err == nil {
		t.Fatal("proof for another nonce accepted")
	}
	k2, _ := keys.Generate()
	if err := Verify(keys.Public(k2), p, now, build); err == nil {
		t.Fatal("proof accepted under the wrong key")
	}
}

func TestPayloadsAreDomainSeparated(t *testing.T) {
	n := NewNonce()
	a := NodeProofPayload(n, "x", "y", 1)
	b := PlaneProofPayload(n, "x", "y", 1)
	if bytes.Equal(a, b) {
		t.Fatal("node and plane payloads collide")
	}
	// Length prefixes keep field boundaries unambiguous.
	if bytes.Equal(NodeProofPayload(n, "ab", "c", 1), NodeProofPayload(n, "a", "bc", 1)) {
		t.Fatal("field boundary ambiguity")
	}
}

func TestNonceCache(t *testing.T) {
	var c NonceCache
	now := time.Now()
	n := NewNonce()
	if !c.Use(n, now) {
		t.Fatal("fresh nonce rejected")
	}
	if c.Use(n, now.Add(time.Second)) {
		t.Fatal("reused nonce accepted")
	}
	// Long after the window it is pruned; a proof that old fails the
	// timestamp check anyway.
	c.Use(NewNonce(), now.Add(3*ClockSkew))
	if len(c.seen) != 1 {
		t.Fatalf("cache not pruned: %d entries", len(c.seen))
	}
}

func TestIDs(t *testing.T) {
	id := NewNodeID()
	if len(id) != 14 || id[:2] != "n-" || id == NewNodeID() {
		t.Fatalf("bad node id %q", id)
	}
	k1, _ := keys.Generate()
	k2, _ := keys.Generate()
	if PlaneID(keys.Public(k1)) == PlaneID(keys.Public(k2)) {
		t.Fatal("different keys share a plane id")
	}
}

func TestSignedElevation(t *testing.T) {
	k, _ := keys.Generate()
	pub := keys.Public(k)
	now := time.Now()
	req := SignElevation(k, "p-a", "n-b", "always", now)
	if err := VerifyElevation(pub, "p-a", "n-b", req, now); err != nil {
		t.Fatalf("valid request rejected: %v", err)
	}
	if err := VerifyElevation(pub, "p-a", "n-c", req, now); err == nil {
		t.Fatal("request for another node accepted")
	}
	forged := req
	forged.Elevation = "off"
	if err := VerifyElevation(pub, "p-a", "n-b", forged, now); err == nil {
		t.Fatal("changed setting accepted")
	}
	if err := VerifyElevation(pub, "p-a", "n-b", req, now.Add(2*ClockSkew)); err == nil {
		t.Fatal("stale request accepted")
	}
	other, _ := keys.Generate()
	if err := VerifyElevation(keys.Public(other), "p-a", "n-b", req, now); err == nil {
		t.Fatal("request accepted under the wrong key")
	}
}

func TestSignedUpdate(t *testing.T) {
	k, _ := keys.Generate()
	pub := keys.Public(k)
	now := time.Now()
	sha := "ab" + string(bytes.Repeat([]byte("0"), 62))
	u := SignUpdate(k, "p-a", "n-b", sha, 1234, "v0.1.0", now)
	if err := VerifyUpdate(pub, "p-a", "n-b", u, now); err != nil {
		t.Fatalf("valid update rejected: %v", err)
	}
	if err := VerifyUpdate(pub, "p-a", "n-c", u, now); err == nil {
		t.Fatal("update for another node accepted")
	}
	for name, change := range map[string]func(*NodeUpdate){
		"hash":    func(u *NodeUpdate) { u.SHA256 = "cd" + sha[2:] },
		"size":    func(u *NodeUpdate) { u.Size++ },
		"version": func(u *NodeUpdate) { u.Version = "v0.0.9" },
	} {
		forged := u
		change(&forged)
		if err := VerifyUpdate(pub, "p-a", "n-b", forged, now); err == nil {
			t.Errorf("changed %s accepted", name)
		}
	}
	if err := VerifyUpdate(pub, "p-a", "n-b", u, now.Add(2*ClockSkew)); err == nil {
		t.Fatal("stale update accepted")
	}
	// An elevation signature never passes as an update one.
	e := SignElevation(k, "p-a", "n-b", "always", now)
	if err := VerifyUpdate(pub, "p-a", "n-b", NodeUpdate{NodeID: "n-b", Nonce: e.Nonce, Time: e.Time, Sig: e.Sig}, now); err == nil {
		t.Fatal("elevation signature accepted as an update")
	}
}
