package plane_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/node"
	"github.com/nedanwr/fleet/internal/plane"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/release"
	"github.com/nedanwr/fleet/internal/store"
)

func TestUpdateNode(t *testing.T) {
	bins := t.TempDir()
	asset := release.AssetName("fleet-node", runtime.GOOS, runtime.GOARCH)
	binary := []byte(strings.Repeat("new node binary ", 50000)) // several input chunks
	os.WriteFile(filepath.Join(bins, asset), binary, 0o755)
	manifest, _, err := release.Build(bins, "v0.2.0", []string{asset}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, relKey, _ := ed25519.GenerateKey(rand.Reader)
	os.WriteFile(filepath.Join(bins, release.ManifestName), manifest, 0o644)
	os.WriteFile(filepath.Join(bins, release.SigName), release.Sign(relKey, manifest), 0o644)

	h := newHarnessWith(t, plane.Config{Binaries: plane.Binaries{Dirs: []string{bins}}})
	st, cfg := h.pair()
	got := make(chan []byte, 1)
	c := h.client(st)
	c.Profile = func() gateway.Profile {
		return gateway.Profile{Hostname: "box", OS: runtime.GOOS, Arch: runtime.GOARCH, Software: "v0.1.0"}
	}
	// The node side of the call, as the worker and supervisor do it.
	c.Handler = func(ctx context.Context, call *node.Call) (any, error) {
		if call.Method != gateway.MethodUpdate {
			return nil, proto.Errorf(proto.CodeUnsupported, "no")
		}
		var req gateway.UpdateRequest
		if err := call.Decode(&req); err != nil {
			return nil, err
		}
		if err := gateway.VerifyUpdate(cfg.PlanePublicKey, cfg.PlaneID, cfg.NodeID, req.Update, time.Now()); err != nil {
			return nil, proto.Errorf(proto.CodeUnauthorized, "%v", err)
		}
		m, err := release.Parse(req.Manifest)
		if err != nil || len(req.ManifestSig) == 0 {
			return nil, proto.Errorf(proto.CodeBadRequest, "no manifest: %v", err)
		}
		data, _ := io.ReadAll(call)
		f, _ := release.Hash(strings.NewReader(string(data)))
		if f.SHA256 != req.Update.SHA256 || m.Check(asset, f) != nil {
			return nil, proto.Errorf(proto.CodeBadRequest, "hash mismatch")
		}
		got <- data
		return gateway.UpdateResult{From: "v0.1.0", To: m.Version, Restarting: true, Trust: "release"}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	waitFor(t, "node online with profile", func() bool {
		ns, _ := h.p.Nodes(context.Background())
		return len(ns) == 1 && ns[0].Online && ns[0].Hostname == "box" && ns[0].UpdateAvailable
	})

	res, err := h.p.UpdateNode(context.Background(), "box")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Restarting || res.To != "v0.2.0" || res.Trust != "release" {
		t.Errorf("result = %+v", res)
	}
	if data := <-got; string(data) != string(binary) {
		t.Errorf("node received %d bytes, want %d", len(data), len(binary))
	}
	entries, _ := h.st.Audit(context.Background(), store.AuditQuery{})
	if len(entries) == 0 || entries[0].Tool != "node.update" || !strings.Contains(entries[0].Command, "v0.1.0 -> v0.2.0") {
		t.Errorf("audit: %+v", entries)
	}

	if _, err := h.p.UpdateNode(context.Background(), "nope"); err == nil {
		t.Error("updated an unknown node")
	}
}

func TestUpdateNodeUnsupervised(t *testing.T) {
	bins := t.TempDir()
	os.WriteFile(filepath.Join(bins, release.AssetName("fleet-node", runtime.GOOS, runtime.GOARCH)), []byte("bin"), 0o755)
	h := newHarnessWith(t, plane.Config{Binaries: plane.Binaries{Dirs: []string{bins}}})
	h.startNode("plain")
	_, err := h.p.UpdateNode(context.Background(), "plain")
	if err == nil || !strings.Contains(err.Error(), "without a supervisor") {
		t.Fatalf("update of an unsupervised node: %v", err)
	}
}

func TestBinaryRelease(t *testing.T) {
	dir := t.TempDir()
	asset := release.AssetName("fleet-node", "linux", "amd64")
	os.WriteFile(filepath.Join(dir, asset), []byte("linux binary"), 0o755)
	b := plane.Binaries{Dirs: []string{dir}}
	nb, err := b.Binary("linux", "amd64")
	if err != nil || nb.Version != "" || nb.Manifest != nil {
		t.Fatalf("unsigned: %+v, %v", nb, err)
	}
	manifest, _, _ := release.Build(dir, "v1.0.0", []string{asset}, nil)
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	os.WriteFile(filepath.Join(dir, release.ManifestName), manifest, 0o644)
	os.WriteFile(filepath.Join(dir, release.SigName), release.Sign(key, manifest), 0o644)
	if nb, err = b.Binary("linux", "amd64"); err != nil || nb.Version != "v1.0.0" || len(nb.ManifestSig) == 0 {
		t.Fatalf("signed: %+v, %v", nb, err)
	}
	// A manifest that does not list this exact file is not attached.
	os.WriteFile(filepath.Join(dir, asset), []byte("rebuilt"), 0o755)
	if nb, err = b.Binary("linux", "amd64"); err != nil || nb.Version != "" {
		t.Fatalf("stale manifest attached: %+v, %v", nb, err)
	}
}

// A node newer than the release the plane hands out (after a node-only
// release, say) is left alone rather than refused a downgrade.
func TestUpdateNodeNewer(t *testing.T) {
	bins := t.TempDir()
	asset := release.AssetName("fleet-node", runtime.GOOS, runtime.GOARCH)
	os.WriteFile(filepath.Join(bins, asset), []byte("node v0.2.0"), 0o755)
	manifest, _, _ := release.Build(bins, "v0.2.0", []string{asset}, nil)
	_, relKey, _ := ed25519.GenerateKey(rand.Reader)
	os.WriteFile(filepath.Join(bins, release.ManifestName), manifest, 0o644)
	os.WriteFile(filepath.Join(bins, release.SigName), release.Sign(relKey, manifest), 0o644)

	h := newHarnessWith(t, plane.Config{Binaries: plane.Binaries{Dirs: []string{bins}}})
	st, _ := h.pair()
	c := h.client(st)
	c.Profile = func() gateway.Profile {
		return gateway.Profile{Hostname: "box", OS: runtime.GOOS, Arch: runtime.GOARCH, Software: "v0.3.0"}
	}
	c.Handler = func(context.Context, *node.Call) (any, error) {
		t.Error("the node was sent an update")
		return nil, proto.Errorf(proto.CodeUnsupported, "no")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	waitFor(t, "node online", func() bool {
		ns, _ := h.p.Nodes(context.Background())
		return len(ns) == 1 && ns[0].Online && ns[0].Hostname == "box"
	})
	ns, _ := h.p.Nodes(context.Background())
	if ns[0].UpdateAvailable {
		t.Errorf("a newer node flagged: %+v", ns[0])
	}
	res, err := h.p.UpdateNode(context.Background(), "box")
	if err != nil || res.Restarting || res.From != "v0.3.0" || res.To != "v0.2.0" {
		t.Errorf("update of a newer node: %+v, %v", res, err)
	}
}
