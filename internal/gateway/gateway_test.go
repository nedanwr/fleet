package gateway

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"strings"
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

// The signed bytes of plane orders are wire format: pin them, and check
// both verifiers reject a short nonce and each other's signatures.
func TestOrderEnvelope(t *testing.T) {
	n := bytes.Repeat([]byte{7}, NonceSize)
	nonce := "0707070707070707070707070707070707070707070707070707070707070707"
	head := nonce + "0003702d6100036e2d62000000006553f100"
	for _, c := range [][2]string{
		{hex.EncodeToString(ElevationPayload(n, "p-a", "n-b", "always", 1700000000)), "666c6565742f76312f7365742d656c65766174696f6e00" + head + "0006616c77617973"},
		{hex.EncodeToString(UpdatePayload(n, "p-a", "n-b", 1700000000, "abcd", 1234, "v0.1.0")), "666c6565742f76312f6e6f64652d75706461746500" + head + "000461626364000431323334000676302e312e30"},
	} {
		if got, want := c[0], c[1]; got != want {
			t.Errorf("payload changed:\n got %s\nwant %s", got, want)
		}
	}

	k := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{1}, ed25519.SeedSize))
	pub, now := keys.Public(k), time.Now()
	e := SignElevation(k, "p-a", "n-b", "always", now)
	u := SignUpdate(k, "p-a", "n-b", "abcd", 1234, "v0.1.0", now)
	other, _ := keys.Generate()
	if err := VerifyUpdate(keys.Public(other), "p-a", "n-b", u, now); err == nil {
		t.Error("update accepted under the wrong key")
	}
	if err := VerifyElevation(pub, "p-a", "n-b", SetElevation{NodeID: "n-b", Nonce: u.Nonce, Time: u.Time, Sig: u.Sig}, now); err == nil {
		t.Error("update signature accepted as an elevation")
	}
	e.Nonce, u.Nonce = e.Nonce[1:], u.Nonce[1:]
	if err := VerifyElevation(pub, "p-a", "n-b", e, now); err == nil || !strings.Contains(err.Error(), "nonce") {
		t.Errorf("short elevation nonce: %v", err)
	}
	if err := VerifyUpdate(pub, "p-a", "n-b", u, now); err == nil || !strings.Contains(err.Error(), "nonce") {
		t.Errorf("short update nonce: %v", err)
	}
}
