package plane

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/keys"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/release"
	"github.com/nedanwr/fleet/internal/release/fetch"
	"github.com/nedanwr/fleet/internal/version"
)

// updateTimeout bounds an UpdateNode round trip, transfer included.
const updateTimeout = 5 * time.Minute

// updateReconnect bounds the wait for an updated node to reconnect. The
// Windows service manager restarts a node up to a minute after it exits
// (see supervisor.InstallService).
var updateReconnect = 2 * time.Minute

// NodeBinary is a node binary the plane can hand out, with its release
// signature when it comes from a signed release.
type NodeBinary struct {
	Path        string
	File        release.File
	Version     string // release version; empty for an unsigned build
	Manifest    []byte
	ManifestSig []byte

	// release ends the hold on a cached release (see nodeResolver.hold).
	release func()
}

// Release lets the plane prune the cached release nb came from; nb.Path
// may be gone afterwards. It is safe on a nil nb and to call twice.
func (nb *NodeBinary) Release() {
	if nb != nil && nb.release != nil {
		nb.release()
	}
}

// Binary finds the node binary for goos/goarch in Dirs or Defaults (see
// Find) and attaches its release signature, if it has one.
func (b Binaries) Binary(goos, goarch string) (*NodeBinary, error) {
	path, err := b.Find(goos, goarch)
	if err != nil {
		return nil, err
	}
	return b.binaryAt(path, goos, goarch)
}

// binaryAt hashes the node binary at path and, if a release manifest.json
// and its signature sit next to it (or one directory up) listing exactly
// that file, attaches them.
func (b Binaries) binaryAt(path, goos, goarch string) (*NodeBinary, error) {
	f, err := release.HashFile(path)
	if err != nil {
		return nil, err
	}
	nb := &NodeBinary{Path: path, File: f}
	asset := release.AssetName("fleet-node", goos, goarch)
	for _, dir := range []string{filepath.Dir(path), filepath.Dir(filepath.Dir(path))} {
		manifest, err1 := os.ReadFile(filepath.Join(dir, release.ManifestName))
		sig, err2 := os.ReadFile(filepath.Join(dir, release.SigName))
		if err1 != nil || err2 != nil {
			continue
		}
		m, err := release.Parse(manifest)
		if err != nil || m.Check(asset, f) != nil {
			continue
		}
		// A release build checks the signature too, so a bad one fails
		// here rather than on the node.
		if key, _ := release.Key(); key != nil {
			if _, err := release.Verify(key, manifest, sig); err != nil {
				return nil, fmt.Errorf("%s: %w", filepath.Join(dir, release.SigName), err)
			}
		}
		nb.Version, nb.Manifest, nb.ManifestSig = m.Version, manifest, sig
		break
	}
	return nb, nil
}

// errNoFetch means this plane cannot fetch release binaries: it is not a
// release build, or has no cache directory.
var errNoFetch = errors.New("not a release build")

// fetchRelease downloads release v's node binary for goos/goarch into
// Cache/<v>/, with the release manifest and signature, and keeps it only if
// the built-in release key verifies it.
func (b Binaries) fetchRelease(ctx context.Context, v, goos, goarch string) error {
	key, err := release.Key()
	if b.Cache == "" || key == nil || err != nil || !isReleaseTag(v) || !platforms[goos+"/"+goarch] {
		return errNoFetch
	}
	m, manifest, sig, err := fetchManifest(ctx, v, key)
	if err != nil {
		return err
	}
	if !m.Has("fleet-node", goos, goarch) {
		return fmt.Errorf("release %s has no fleet-node for %s/%s", v, goos, goarch)
	}
	dir := b.cacheDir(v)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	asset := release.AssetName("fleet-node", goos, goarch)
	var buf bytes.Buffer
	f, err := fetch.DownloadTo(ctx, v, asset, &buf)
	if err != nil {
		return err
	}
	if err := m.Check(asset, f); err != nil {
		return err
	}
	// The manifest first: a binary is only found once it is complete, and
	// it is only handed out once the manifest lists it.
	for _, w := range []struct {
		name string
		data []byte
	}{{release.ManifestName, manifest}, {release.SigName, sig}, {asset, buf.Bytes()}} {
		if err := keys.WriteFileAtomic(filepath.Join(dir, w.name), w.data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// nodeBinary returns the node binary the plane hands out for goos/goarch,
// and the release it resolved for the platform (empty for a development
// build): one in Dirs; else that release's, from the cache, from Defaults
// or downloaded; else, unless that release is pinned, the plane's own
// release's the same way, or any in Defaults. The caller calls Release on
// the binary once done with its file.
func (p *Plane) nodeBinary(ctx context.Context, goos, goarch string) (*NodeBinary, string, error) {
	b := p.binaries
	if !platforms[goos+"/"+goarch] {
		return nil, "", fmt.Errorf("unsupported platform %s/%s", goos, goarch)
	}
	if path, ok := b.find(b.Dirs, goos, goarch); ok {
		nb, err := b.binaryAt(path, goos, goarch)
		return nb, "", err
	}
	target, versions, pinned := p.nodeVersions(ctx, goos, goarch)
	var errs []error
	for _, v := range versions {
		// Held before it is looked for, so a prune cannot remove it
		// between finding it and the caller's use of it.
		done := p.nodes.hold(v)
		if nb := b.cached(v, goos, goarch); nb != nil {
			nb.release = done
			return nb, target, nil
		}
		if nb := b.localRelease(v, goos, goarch); nb != nil {
			done()
			return nb, target, nil
		}
		err := b.fetchRelease(ctx, v, goos, goarch)
		if err == nil {
			if nb := b.cached(v, goos, goarch); nb != nil {
				nb.release = done
				p.pruneNodeCache(v)
				return nb, target, nil
			}
			err = errors.New("the fetched binary did not verify")
		}
		done()
		if !errors.Is(err, errNoFetch) {
			p.log.Warn("fetching a release node binary", "version", v, "platform", goos+"/"+goarch, "err", err)
			errs = append(errs, fmt.Errorf("fetching it from release %s failed: %v", v, err))
		}
	}
	if pinned {
		err := fmt.Errorf("no fleet-node binary for %s/%s from pinned release %s (--node-release)", goos, goarch, target)
		if len(errs) > 0 {
			err = fmt.Errorf("%w (%w)", err, errors.Join(errs...))
		}
		return nil, target, err
	}
	if path, ok := b.find(b.Defaults, goos, goarch); ok {
		nb, err := b.binaryAt(path, goos, goarch)
		return nb, target, err
	}
	err := errNoBinary(goos, goarch)
	if len(errs) > 0 {
		err = fmt.Errorf("%w (%w)", err, errors.Join(errs...))
	}
	return nil, target, err
}

// nodeVersions returns the release the plane resolved for goos/goarch
// (see nodeTarget), the releases whose node binaries it may hand out for
// the platform, best first, and whether that release is pinned.
func (p *Plane) nodeVersions(ctx context.Context, goos, goarch string) (target string, versions []string, pinned bool) {
	target, _ = p.nodeTarget(ctx, goos, goarch, lookupNetwork)
	if target != "" {
		versions = append(versions, target)
	}
	// A pinned release is the only one handed out; the plane's own is a
	// fallback for the automatic policy.
	pinned = p.nodeRelease != "" && p.nodeRelease != NodeReleaseLatest && p.nodeRelease != NodeReleaseOwn
	if own := version.Version; !pinned && isReleaseTag(own) && own != target {
		versions = append(versions, own)
	}
	return target, versions, pinned
}

// UpdateNode installs the node binary the plane serves for a node's
// platform on that node, which then restarts on it. The order is signed with
// the plane's key; the node's supervisor checks it, the release signature
// (or that its elevation setting already trusts the plane with root) and
// the hash before installing. ref is a node ID or hostname.
func (p *Plane) UpdateNode(ctx context.Context, ref string) (gateway.UpdateResult, error) {
	var res gateway.UpdateResult
	t, err := p.resolve(ctx, ref)
	if err != nil {
		return res, &proto.Error{Code: proto.CodeNotFound, Message: err.Error()}
	}
	if t.ID == p.LocalNodeID() {
		return res, &proto.Error{Code: proto.CodeUnsupported,
			Message: "this machine's node runs inside the plane; it updates when fleet-plane is replaced and restarted"}
	}
	if !t.Online {
		return res, nodeOffline(t.ID)
	}
	if t.Profile.OS == "" || t.Profile.Arch == "" {
		return res, proto.Errorf(proto.CodeUnavailable, "%s has not reported its platform yet", t.Hostname)
	}
	bin, _, err := p.nodeBinary(ctx, t.Profile.OS, t.Profile.Arch)
	if err != nil {
		return res, &proto.Error{Code: proto.CodeNotFound, Message: err.Error()}
	}
	defer bin.Release()
	// Already on it, or newer (from a newer node release than this plane
	// hands out, which its supervisor would refuse to downgrade): nothing
	// to do. The result's To says which.
	if c, ok := release.Compare(bin.Version, t.Profile.Software); ok && c <= 0 {
		return gateway.UpdateResult{From: t.Profile.Software, To: bin.Version}, nil
	}
	f, err := os.Open(bin.Path)
	if err != nil {
		return res, err
	}
	defer f.Close()

	start := p.now()
	req := gateway.UpdateRequest{
		Update:      gateway.SignUpdate(p.key, p.id, t.ID, bin.File.SHA256, bin.File.Size, bin.Version, start),
		Manifest:    bin.Manifest,
		ManifestSig: bin.ManifestSig,
	}
	// The session the update goes to, so its reconnect is a new one.
	p.mu.Lock()
	old := p.sessions[t.ID]
	p.mu.Unlock()
	cctx, cancel := context.WithTimeout(ctx, updateTimeout)
	defer cancel()
	err = nodeOffline(t.ID)
	if old != nil {
		err = old.call(cctx, gateway.MethodUpdate, req, f, nil, &res)
	}
	to := bin.Version
	if to == "" {
		to = "unsigned build " + bin.File.SHA256[:12]
	}
	if err == nil {
		p.log.Info("node updating", "node", t.ID, "from", res.From, "to", to, "trust", res.Trust)
		err = p.awaitUpdated(ctx, t, old, bin.Version, &res)
	}
	cmd := fmt.Sprintf("update %s -> %s", t.Profile.Software, to)
	return res, p.auditAdmin(ctx, t, "node.update", cmd, false, start, err,
		"update itself; reinstall it from the dashboard's Add machine page")
}

// awaitUpdated waits for node t to reconnect after an update to want (""
// for an unsigned build) with a session other than old, and sets res.To to
// the version it came back with.
func (p *Plane) awaitUpdated(ctx context.Context, t *target, old *session, want string, res *gateway.UpdateResult) error {
	deadline := time.Now().Add(updateReconnect)
	for {
		p.mu.Lock()
		s, closed := p.sessions[t.ID], p.closed
		p.mu.Unlock()
		switch {
		case closed:
			return proto.Errorf(proto.CodeUnavailable, "the plane shut down before %s came back", t.Hostname)
		case s != nil && s != old && want != "" && s.software != want:
			// The old worker may reconnect before its supervisor restarts it.
			if s.software == t.Profile.Software && time.Now().Before(deadline) {
				break
			}
			return proto.Errorf(proto.CodeUnavailable, "%s came back on %s, not %s; see the fleet-node log on it", t.Hostname, s.software, want)
		case s != nil && s != old:
			res.To = s.software
			return nil
		case time.Now().After(deadline):
			return proto.Errorf(proto.CodeUnavailable, "%s has not come back within %s; check 'fleet node status' on it", t.Hostname, updateReconnect)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// updateAvailable reports whether a node running software would get a
// different version from the plane, which hands out target: true when they
// differ, unless both are releases and the node's is newer.
func updateAvailable(software, target string) bool {
	if software == "" || software == target {
		return false
	}
	if c, ok := release.Compare(target, software); ok {
		return c > 0
	}
	return true
}

// UpdateTarget is the version the plane updates a node of goos/goarch to,
// as far as it knows without asking GitHub: that of a --node-binaries
// binary for the platform (its release if signed, else the plane's own
// version); else the node release it resolved for the platform or, before
// it has, its own version.
func (p *Plane) UpdateTarget(goos, goarch string) string {
	if !platforms[goos+"/"+goarch] {
		return version.Version
	}
	// As in nodeBinary, a --node-binaries binary for the platform comes
	// first; without one, the --node-release policy applies.
	if path, ok := p.binaries.find(p.binaries.Dirs, goos, goarch); ok {
		if v := p.nodes.localVersion(p.binaries, path, goos, goarch); v != "" {
			return v
		}
		return version.Version
	}
	if t, _ := p.nodeTarget(context.Background(), goos, goarch, lookupCached); t != "" {
		return t
	}
	return version.Version
}

// localVersion returns the release version of the local node binary at
// path ("" if unsigned or its signature does not verify); see localFile.
func (r *nodeResolver) localVersion(b Binaries, path, goos, goarch string) string {
	v, _ := r.localFile(b, path, goos, goarch)
	return v
}

// localFile returns the release version of the local node binary at path
// ("" if unsigned or its signature does not verify) and the hash and size
// that verification was for, hashing it only when it or the release files
// beside it changed. The stamps that say so are only size and modification
// time, so whoever serves the file's bytes checks them against the hash.
func (r *nodeResolver) localFile(b Binaries, path, goos, goarch string) (string, release.File) {
	stamps, ok := localStamps(path)
	if !ok {
		return "", release.File{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.local[path]; ok && c.files == stamps {
		return c.version, c.file
	}
	nb, err := b.binaryAt(path, goos, goarch)
	if err != nil {
		return "", release.File{}
	}
	if r.local == nil {
		r.local = map[string]localBinary{}
	}
	r.local[path] = localBinary{files: stamps, version: nb.Version, file: nb.File}
	return nb.Version, nb.File
}

// forget drops what localFile remembers about path, so it is hashed again.
func (r *nodeResolver) forget(path string) {
	r.mu.Lock()
	delete(r.local, path)
	r.mu.Unlock()
}

// UpdateAvailable reports whether the plane would install a different
// version on a node of goos/goarch running software; see updateAvailable.
// The plane's own machine's node is not updated this way.
func (p *Plane) UpdateAvailable(goos, goarch, software string) bool {
	return updateAvailable(software, p.UpdateTarget(goos, goarch))
}
