package plane_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/node"
	"github.com/nedanwr/fleet/internal/plane"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/release"
	"github.com/nedanwr/fleet/internal/store"
	"github.com/nedanwr/fleet/internal/version"
)

// startNodeAt pairs a node reporting software on this platform to a plane
// handing out binary as signed release v0.2.0, runs it with the handler
// made from its config until the test ends, and waits until it is online.
func startNodeAt(t *testing.T, binary, software string, handler func(*node.Config) node.Handler) *harness {
	bins := t.TempDir()
	plane.SignRelease(t, bins, "v0.2.0", nil, nil, map[string]string{release.AssetName("fleet-node", runtime.GOOS, runtime.GOARCH): binary})
	h := newHarnessWith(t, plane.Config{Binaries: plane.Binaries{Dirs: []string{bins}}})
	st, cfg := h.pair()
	c := h.client(st)
	c.Profile = func() gateway.Profile {
		return gateway.Profile{Hostname: "box", OS: runtime.GOOS, Arch: runtime.GOARCH, Software: software}
	}
	c.Handler = handler(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	waitFor(t, "node online", func() bool {
		ns, _ := h.p.Nodes(context.Background())
		return len(ns) == 1 && ns[0].Online && ns[0].Hostname == "box"
	})
	return h
}

func TestUpdateNode(t *testing.T) {
	asset := release.AssetName("fleet-node", runtime.GOOS, runtime.GOARCH)
	binary := strings.Repeat("new node binary ", 50000) // several input chunks
	got := make(chan []byte, 1)
	// The node greets the plane with this.
	defer func(v string) { version.Version = v }(version.Version)
	version.Version = "v0.1.0"
	var h *harness
	var restart atomic.Bool
	// The node side of the call, as the worker and supervisor do it,
	// restarting a moment after the reply if restart is set.
	h = startNodeAt(t, binary, "v0.1.0", func(cfg *node.Config) node.Handler {
		return func(ctx context.Context, call *node.Call) (any, error) {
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
			if restart.Load() {
				time.AfterFunc(100*time.Millisecond, func() { h.p.Disconnect(cfg.NodeID) })
			}
			return gateway.UpdateResult{From: "v0.1.0", To: m.Version, Restarting: true, Trust: "release"}, nil
		}
	})
	if ns, _ := h.p.Nodes(context.Background()); !ns[0].UpdateAvailable {
		t.Errorf("an older node not flagged: %+v", ns[0])
	}
	// A node from before v0.1.0-beta.2 is refused commands, but still updates.
	id := mustNodeID(t, h, "box")
	h.p.DropFeatures(id)
	if r := h.tool("fleet_exec", map[string]any{"node": "box", "command": "true"}); !r.isError ||
		!strings.Contains(r.text, "older than v0.1.0-beta.2") || !strings.Contains(r.text, "fleet node update "+id) {
		t.Errorf("old node's exec: %+v", r)
	}

	// Its old worker reconnects first, before its restart; then the new one.
	pending := h.p.PendingCalls(id)
	ns, _ := h.p.Nodes(context.Background())
	since := ns[0].Since
	var res gateway.UpdateResult
	var err error
	done := make(chan struct{})
	go func() { res, err = h.p.UpdateNode(context.Background(), "box"); close(done) }()
	data := recv(t, (<-chan []byte)(got))
	waitFor(t, "the update reply", func() bool { return pending() == 0 })
	h.p.Disconnect(id)
	waitFor(t, "the old worker's reconnect", func() bool {
		ns, _ := h.p.Nodes(context.Background())
		return ns[0].Online && !ns[0].Since.Equal(since)
	})
	// So awaitUpdated, polling every 250ms, sees the old version and waits on.
	time.Sleep(400 * time.Millisecond)
	version.Version = "v0.2.0"
	h.p.Disconnect(id)
	recv(t, (<-chan struct{})(done))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Restarting || res.To != "v0.2.0" || res.Trust != "release" {
		t.Errorf("result = %+v", res)
	}
	if string(data) != binary {
		t.Errorf("node received %d bytes, want %d", len(data), len(binary))
	}
	entries, _ := h.st.Audit(context.Background(), store.AuditQuery{})
	if len(entries) == 0 || entries[0].Tool != "node.update" || !strings.Contains(entries[0].Command, "v0.1.0 -> v0.2.0") ||
		entries[0].Error != "" {
		t.Errorf("audit: %+v", entries)
	}

	// A node that comes back on another version is a failed update; its
	// greeting decides, not its profile.
	restart.Store(true)
	version.Version = "v0.1.5"
	if _, err := h.p.UpdateNode(context.Background(), "box"); err == nil || !strings.Contains(err.Error(), "came back on v0.1.5, not v0.2.0") {
		t.Errorf("node back on another version: %v", err)
	}
	recv(t, (<-chan []byte)(got))

	// So is one that does not come back.
	restart.Store(false)
	plane.SetUpdateReconnect(t, 300*time.Millisecond)
	if _, err := h.p.UpdateNode(context.Background(), "box"); err == nil || !strings.Contains(err.Error(), "has not come back") {
		t.Errorf("node not back: %v", err)
	}
	recv(t, (<-chan []byte)(got))
	entries, _ = h.st.Audit(context.Background(), store.AuditQuery{})
	if !strings.Contains(entries[0].Error, "has not come back") {
		t.Errorf("audit: %+v", entries[0])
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
	// The audit log names who asked: the CLI on the admin socket, or the
	// dashboard, which serves the same API.
	for via, api := range map[string]http.Handler{"cli": h.p.AdminHandler(), "dashboard": h.p.UIHandler(nil)} {
		srv := httptest.NewServer(api)
		req, _ := http.NewRequest("POST", srv.URL+"/admin/nodes/plain/update", nil)
		req.Header.Set(plane.UIHeader, "1")
		res, err := http.DefaultClient.Do(req)
		srv.Close()
		if err != nil {
			t.Fatal(err)
		}
		var out struct{ Error string }
		json.NewDecoder(res.Body).Decode(&out)
		res.Body.Close()
		if !strings.Contains(out.Error, "without a supervisor") {
			t.Fatalf("%s: update of an unsupervised node: %d %q", via, res.StatusCode, out.Error)
		}
		entries, _ := h.st.Audit(context.Background(), store.AuditQuery{})
		if len(entries) == 0 || entries[0].Tool != "node.update" || entries[0].Hostname != "plain" ||
			entries[0].Via != via || !strings.HasSuffix(entries[0].Error, out.Error) {
			t.Fatalf("%s: audit: %+v", via, entries)
		}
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
	plane.SignRelease(t, dir, "v1.0.0", nil, nil, map[string]string{asset: "linux binary"})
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
	h := startNodeAt(t, "node v0.2.0", "v0.3.0", func(*node.Config) node.Handler {
		return func(context.Context, *node.Call) (any, error) {
			t.Error("the node was sent an update")
			return nil, proto.Errorf(proto.CodeUnsupported, "no")
		}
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
