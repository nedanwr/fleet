package supervisor

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/keys"
	"github.com/nedanwr/fleet/internal/nodestate"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/release"
	"github.com/nedanwr/fleet/internal/version"
)

// TestUpdate checks node.update's trust rules. The "new binary" is this test
// binary, which answers 'version' like fleet-node (see TestMain).
func TestUpdate(t *testing.T) {
	planeKey, _ := keys.Generate()
	planeID := gateway.PlaneID(keys.Public(planeKey))
	relPub, relKey, _ := ed25519.GenerateKey(rand.Reader)
	defer func(k, v string) { release.PublicKey, version.Version = k, v }(release.PublicKey, version.Version)
	release.PublicKey = base64.StdEncoding.EncodeToString(relPub)
	version.Version = "v0.1.0"

	newBin := os.Args[0]
	f, err := release.HashFile(newBin)
	if err != nil {
		t.Fatal(err)
	}
	asset := release.AssetName("fleet-node", runtime.GOOS, runtime.GOARCH)
	signedRelease := func(ver, name string, key ed25519.PrivateKey) ([]byte, []byte) {
		m, _ := json.Marshal(release.Manifest{Version: ver, Files: map[string]release.File{name: f}})
		return m, release.Sign(key, m)
	}

	type setup struct {
		s         *Supervisor
		c         *Client
		lvl       *atomic.Int32
		installed string
	}
	start := func(t *testing.T, elevation Elevation) setup {
		dir := t.TempDir()
		cfg := nodestate.Config{NodeID: "n-test", PlaneID: planeID, PlaneURL: "http://fleet", PlanePublicKey: keys.Public(planeKey)}
		if err := (nodestate.State{Dir: dir}).SaveConfig(&cfg); err != nil {
			t.Fatal(err)
		}
		if err := SaveSettings(dir, Settings{RunAs: RunAs{Kind: KindFleet}, Elevation: elevation}); err != nil {
			t.Fatal(err)
		}
		installed := filepath.Join(t.TempDir(), "fleet-node")
		os.WriteFile(installed, []byte("old"), 0o755)
		var lvl atomic.Int32
		lvl.Store(int32(levelWorker))
		s := &Supervisor{State: nodestate.State{Dir: dir}, Binary: installed}
		return setup{s: s, c: serveIPC(t, s, &lvl), lvl: &lvl, installed: installed}
	}
	order := func(ver string) gateway.UpdateRequest {
		return gateway.UpdateRequest{Update: gateway.SignUpdate(planeKey, planeID, "n-test", f.SHA256, f.Size, ver, time.Now())}
	}
	ctx := context.Background()
	installedNew := func(t *testing.T, path string) bool {
		t.Helper()
		b, _ := os.ReadFile(path)
		return !bytes.Equal(b, []byte("old"))
	}

	t.Run("signed release", func(t *testing.T) {
		u := start(t, ElevationOff)
		req := order("v0.2.0")
		req.Manifest, req.ManifestSig = signedRelease("v0.2.0", asset, relKey)
		res, err := u.c.Update(ctx, NodeUpdate{Path: newBin, Request: req})
		if err != nil {
			t.Fatal(err)
		}
		if res.Trust != TrustRelease || res.To != "v0.2.0" || res.From != "v0.1.0" || !res.Restarting {
			t.Errorf("result = %+v", res)
		}
		got, _ := release.HashFile(u.installed)
		if got != f {
			t.Error("installed binary differs from the update")
		}
		if _, err := u.c.Update(ctx, NodeUpdate{Path: newBin, Request: req}); code(err) != proto.CodeUnauthorized {
			t.Errorf("replayed update: %v", err)
		}
	})

	for name, tc := range map[string]struct {
		elevation Elevation
		req       func() gateway.UpdateRequest
		path      string
		allow     bool
		want      proto.Code
	}{
		"unsigned binary, elevation approve": {ElevationApprove, func() gateway.UpdateRequest { return order("") }, newBin, false, proto.CodeDenied},
		"not signed by the plane": {ElevationAlways, func() gateway.UpdateRequest {
			r := order("")
			r.Update.Sig = bytes.Repeat([]byte{1}, ed25519.SignatureSize)
			return r
		}, newBin, false, proto.CodeUnauthorized},
		"signed by another release key": {ElevationOff, func() gateway.UpdateRequest {
			_, other, _ := ed25519.GenerateKey(rand.Reader)
			r := order("v0.2.0")
			r.Manifest, r.ManifestSig = signedRelease("v0.2.0", asset, other)
			return r
		}, newBin, false, proto.CodeDenied},
		"release for another platform": {ElevationOff, func() gateway.UpdateRequest {
			r := order("v0.2.0")
			r.Manifest, r.ManifestSig = signedRelease("v0.2.0", "fleet-node_plan9_386", relKey)
			return r
		}, newBin, false, proto.CodeDenied},
		"downgrade": {ElevationAlways, func() gateway.UpdateRequest {
			r := order("v0.0.9")
			r.Manifest, r.ManifestSig = signedRelease("v0.0.9", asset, relKey)
			return r
		}, newBin, false, proto.CodeDenied},
		"plane signed another version": {ElevationOff, func() gateway.UpdateRequest {
			r := order("v0.3.0")
			r.Manifest, r.ManifestSig = signedRelease("v0.2.0", asset, relKey)
			return r
		}, newBin, false, proto.CodeBadRequest},
		"hash mismatch": {ElevationAlways, func() gateway.UpdateRequest {
			return gateway.UpdateRequest{Update: gateway.SignUpdate(planeKey, planeID, "n-test", f.SHA256, f.Size+1, "", time.Now())}
		}, newBin, false, proto.CodeBadRequest},
		"worker asks to skip signatures": {ElevationAlways, func() gateway.UpdateRequest { return order("") }, newBin, true, proto.CodeUnauthorized},
		"missing file":                   {ElevationAlways, func() gateway.UpdateRequest { return order("") }, filepath.Join(t.TempDir(), "nope"), false, proto.CodeNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			u := start(t, tc.elevation)
			_, err := u.c.Update(ctx, NodeUpdate{Path: tc.path, Request: tc.req(), AllowUnsigned: tc.allow})
			if code(err) != tc.want {
				t.Errorf("err = %v, want %s", err, tc.want)
			}
			if installedNew(t, u.installed) {
				t.Error("binary replaced anyway")
			}
		})
	}

	t.Run("unsigned binary, elevation always", func(t *testing.T) {
		u := start(t, ElevationAlways)
		res, err := u.c.Update(ctx, NodeUpdate{Path: newBin, Request: order("")})
		if err != nil || res.Trust != TrustElevation || !installedNew(t, u.installed) {
			t.Fatalf("update = %+v, %v", res, err)
		}
		if _, err := u.c.Update(ctx, NodeUpdate{Path: newBin, Request: order("")}); code(err) != proto.CodeUnavailable {
			t.Errorf("second update before restarting: %v", err)
		}
	})

	t.Run("not a node binary", func(t *testing.T) {
		u := start(t, ElevationAlways)
		junk := filepath.Join(t.TempDir(), "junk")
		os.WriteFile(junk, []byte("#!/bin/sh\necho hello\n"), 0o755)
		jf, _ := release.HashFile(junk)
		req := gateway.UpdateRequest{Update: gateway.SignUpdate(planeKey, planeID, "n-test", jf.SHA256, jf.Size, "", time.Now())}
		if _, err := u.c.Update(ctx, NodeUpdate{Path: junk, Request: req}); code(err) != proto.CodeBadRequest {
			t.Errorf("junk binary: %v", err)
		}
		if installedNew(t, u.installed) {
			t.Error("junk installed")
		}
	})

	t.Run("admin", func(t *testing.T) {
		u := start(t, ElevationOff)
		u.lvl.Store(int32(levelAdmin))
		if _, err := u.c.Update(ctx, NodeUpdate{Path: newBin}); code(err) != proto.CodeDenied {
			t.Errorf("unsigned without --allow-unsigned: %v", err)
		}
		res, err := u.c.Update(ctx, NodeUpdate{Path: newBin, AllowUnsigned: true})
		if err != nil || res.Trust != TrustAdmin || !installedNew(t, u.installed) {
			t.Fatalf("admin update = %+v, %v", res, err)
		}
	})
}
