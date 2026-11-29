package plane

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/keys"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/release"
	"github.com/nedanwr/fleet/internal/store"
	"github.com/nedanwr/fleet/internal/version"
)

// updateTimeout bounds an UpdateNode round trip, transfer included.
const updateTimeout = 5 * time.Minute

// NodeBinary is a node binary the plane can hand out, with its release
// signature when it comes from a signed release.
type NodeBinary struct {
	Path        string
	File        release.File
	Version     string // release version; empty for an unsigned build
	Manifest    []byte
	ManifestSig []byte
}

// Binary finds the node binary for goos/goarch and, if a release
// manifest.json and its signature sit next to it (or one directory up)
// listing exactly that file, attaches them.
func (b Binaries) Binary(goos, goarch string) (*NodeBinary, error) {
	path, err := b.Find(goos, goarch)
	if err != nil {
		return nil, err
	}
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

// releaseBase is where a release's assets are downloaded from; a test hook.
var releaseBase = "https://github.com/nedanwr/fleet/releases/download/"

// fetchRelease downloads the node binary for goos/goarch from this plane's
// own GitHub release into Cache, with the release manifest and signature,
// and keeps it only if the built-in release key verifies it.
func (b Binaries) fetchRelease(ctx context.Context, goos, goarch string) error {
	key, err := release.Key()
	if b.Cache == "" || key == nil || err != nil || !releaseTag.MatchString(version.Version) || !platforms[goos+"/"+goarch] {
		return errNoFetch
	}
	if err := os.MkdirAll(b.Cache, 0o755); err != nil {
		return err
	}
	get := func(name string, limit int64) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, releaseBase+version.Version+"/"+name, nil)
		if err != nil {
			return nil, err
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("GET %s: %s", req.URL, res.Status)
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
		if err == nil && int64(len(data)) > limit {
			err = fmt.Errorf("GET %s: larger than %d bytes", req.URL, limit)
		}
		return data, err
	}
	manifest, err := get(release.ManifestName, 64<<10)
	if err != nil {
		return err
	}
	sig, err := get(release.SigName, 1024)
	if err != nil {
		return err
	}
	m, err := release.Verify(key, manifest, sig)
	if err != nil {
		return err
	}
	if m.Version != version.Version {
		return fmt.Errorf("release manifest is for %s, not %s", m.Version, version.Version)
	}
	asset := release.AssetName("fleet-node", goos, goarch)
	data, err := get(asset, release.MaxBinarySize)
	if err != nil {
		return err
	}
	f, _ := release.Hash(bytes.NewReader(data))
	if err := m.Check(asset, f); err != nil {
		return err
	}
	for name, d := range map[string][]byte{asset: data, release.ManifestName: manifest, release.SigName: sig} {
		if err := keys.WriteFileAtomic(filepath.Join(b.Cache, name), d, 0o644); err != nil {
			return err
		}
	}
	return nil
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
	bin, err := p.binaries.Binary(t.Profile.OS, t.Profile.Arch)
	if err != nil {
		// A release plane fetches its own release's binary once.
		if ferr := p.binaries.fetchRelease(ctx, t.Profile.OS, t.Profile.Arch); ferr == nil {
			bin, err = p.binaries.Binary(t.Profile.OS, t.Profile.Arch)
		} else if !errors.Is(ferr, errNoFetch) {
			p.log.Warn("fetching the release node binary", "err", ferr)
			err = fmt.Errorf("%w (fetching it from the release failed: %v)", err, ferr)
		}
	}
	if err != nil {
		return res, &proto.Error{Code: proto.CodeNotFound, Message: err.Error()}
	}
	if c, ok := release.Compare(bin.Version, t.Profile.Software); ok && c == 0 {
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
	ctx, cancel := context.WithTimeout(ctx, updateTimeout)
	defer cancel()
	err = p.Call(ctx, t.ID, gateway.MethodUpdate, req, f, nil, &res)
	to := bin.Version
	if to == "" {
		to = "unsigned build " + bin.File.SHA256[:12]
	}
	entry := store.AuditEntry{
		At: start, Via: "dashboard", Tool: "node.update", NodeID: t.ID, Hostname: t.Hostname,
		Command: fmt.Sprintf("update %s -> %s", t.Profile.Software, to), Duration: p.now().Sub(start).Milliseconds(),
	}
	var pe *proto.Error
	if errors.As(err, &pe) && pe.Code == proto.CodeUnsupported {
		err = &proto.Error{Code: proto.CodeUnsupported, Message: fmt.Sprintf(
			"%s runs without a supervisor, so it cannot update itself; reinstall it from the dashboard's Add machine page", t.Hostname)}
	}
	if err != nil {
		entry.Error = err.Error()
	}
	if aerr := p.store.AddAudit(context.WithoutCancel(ctx), entry); aerr != nil {
		p.log.Warn("writing audit log", "err", aerr)
	}
	if err != nil {
		return res, err
	}
	p.log.Info("node updating", "node", t.ID, "from", res.From, "to", to, "trust", res.Trust)
	return res, nil
}

// UpdateAvailable reports whether the plane would install a different
// version on a node running software: true when they differ, unless both
// are releases and the node's is newer.
func UpdateAvailable(software string) bool {
	if software == "" || software == version.Version {
		return false
	}
	if c, ok := release.Compare(version.Version, software); ok {
		return c > 0
	}
	return true
}
