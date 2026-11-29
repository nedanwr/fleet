package supervisor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/install"
	"github.com/nedanwr/fleet/internal/ipc"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/release"
	"github.com/nedanwr/fleet/internal/version"
)

// ErrRestart is returned by Run after node.update installed a new binary:
// the caller should start the supervisor again from Supervisor.Binary (see
// Reexec). Under the Windows service manager, returning it as a failure
// makes the service's recovery actions restart it.
var ErrRestart = errors.New("supervisor: restarting on the updated binary")

// NodeUpdate asks the supervisor to replace the node binary and restart.
// Path is a staged copy of the new binary the supervisor can read; it is
// copied into the state directory before anything is checked, so the caller
// cannot change it afterwards.
type NodeUpdate struct {
	Path    string                `json:"path"`
	Request gateway.UpdateRequest `json:"request"`
	// AllowUnsigned installs a binary no release key signed. Admins only.
	AllowUnsigned bool `json:"allow_unsigned,omitempty"`
}

// Trust levels reported in gateway.UpdateResult.
const (
	TrustRelease   = "release"   // signed by the release key
	TrustElevation = "elevation" // unsigned; the plane may already run anything as root here
	TrustAdmin     = "admin"     // unsigned; an admin on the node installed it
)

func (r *NodeUpdate) validate(admin bool) error {
	if r.Path == "" || len(r.Path) > 4096 || strings.ContainsRune(r.Path, 0) || !filepath.IsAbs(r.Path) {
		return errors.New("path must be an absolute file path")
	}
	u := r.Request.Update
	if !admin || u.SHA256 != "" {
		if err := release.ValidSHA256(u.SHA256); err != nil {
			return err
		}
		if u.Size <= 0 || u.Size > release.MaxBinarySize {
			return fmt.Errorf("size must be between 1 and %d bytes", release.MaxBinarySize)
		}
	}
	if u.Version != "" {
		if err := release.ValidVersion(u.Version); err != nil {
			return err
		}
	}
	if len(r.Request.Manifest) > 16<<10 || len(r.Request.ManifestSig) > 1024 {
		return errors.New("release manifest is too large")
	}
	if (len(r.Request.Manifest) == 0) != (len(r.Request.ManifestSig) == 0) {
		return errors.New("a release manifest needs its signature, and the other way round")
	}
	return nil
}

// update installs a new node binary. A worker caller must carry the plane's
// signature over the binary's hash, as for settings.set_elevation. The
// binary itself must then be signed by the release key built into this one,
// unless the plane is already trusted with root here (elevation "always"),
// or an admin passes AllowUnsigned.
func (s *Supervisor) update(ctx context.Context, call *ipc.Call, req NodeUpdate) (any, error) {
	admin := s.levelOf(call.Peer) >= levelAdmin
	if err := req.validate(admin); err != nil {
		return nil, badRequest(err)
	}
	if req.AllowUnsigned && !admin {
		return nil, proto.Errorf(proto.CodeUnauthorized, "only an admin on the node may install unsigned binaries")
	}
	u := req.Request.Update
	if !admin {
		cfg, err := s.State.LoadConfig()
		if err != nil {
			return nil, err
		}
		now := time.Now()
		if err := gateway.VerifyUpdate(cfg.PlanePublicKey, cfg.PlaneID, cfg.NodeID, u, now); err != nil {
			s.log().Warn("update refused", "err", err, "peer", call.Peer)
			return nil, proto.Errorf(proto.CodeUnauthorized, "update not signed by the plane: %v", err)
		}
		if !s.nonces.Use(u.Nonce, now) {
			s.log().Warn("update refused: replayed", "peer", call.Peer)
			return nil, proto.Errorf(proto.CodeUnauthorized, "update replayed")
		}
	}

	s.mu.Lock()
	if s.updating {
		s.mu.Unlock()
		return nil, proto.Errorf(proto.CodeUnavailable, "an update is already in progress")
	}
	s.updating = true
	s.mu.Unlock()
	done := false
	defer func() {
		if !done {
			s.mu.Lock()
			s.updating = false
			s.mu.Unlock()
		}
	}()

	staged, f, err := s.stage(req.Path, u.Size)
	if staged != "" {
		defer os.Remove(staged)
	}
	if err != nil {
		return nil, err
	}
	if u.SHA256 != "" && (f.SHA256 != u.SHA256 || f.Size != u.Size) {
		return nil, proto.Errorf(proto.CodeBadRequest, "the staged binary does not match the update's hash")
	}
	trust, to, err := s.trustUpdate(&req, f, admin)
	if err != nil {
		s.log().Warn("update refused", "err", err, "peer", call.Peer)
		return nil, err
	}
	if err := probe(ctx, staged); err != nil {
		return nil, proto.Errorf(proto.CodeBadRequest, "the new binary does not run on this machine: %v", err)
	}
	dst, err := s.binary()
	if err != nil {
		return nil, err
	}
	if _, err := install.Binary(staged, dst); err != nil {
		return nil, fmt.Errorf("installing %s: %w", dst, err)
	}
	done = true
	s.log().Info("node binary updated; restarting", "from", version.Version, "to", to, "sha256", f.SHA256,
		"trust", trust, "peer", call.Peer)
	// Restart a moment after the reply, so the worker can pass it on to
	// the plane before it is stopped.
	call.AfterReply(func() { time.AfterFunc(time.Second, s.restart) })
	return gateway.UpdateResult{From: version.Version, To: to, Restarting: true, Trust: trust}, nil
}

// trustUpdate decides whether the staged binary f may be installed, and
// returns why and the version it claims.
func (s *Supervisor) trustUpdate(req *NodeUpdate, f release.File, admin bool) (trust, to string, err error) {
	u := req.Request.Update
	key, err := release.Key()
	if err != nil {
		return "", "", err
	}
	if key != nil && len(req.Request.Manifest) > 0 {
		m, err := release.Verify(key, req.Request.Manifest, req.Request.ManifestSig)
		if err != nil {
			return "", "", proto.Errorf(proto.CodeDenied, "%v", err)
		}
		if u.Version != "" && u.Version != m.Version {
			return "", "", proto.Errorf(proto.CodeBadRequest, "the plane signed version %s but the release is %s", u.Version, m.Version)
		}
		if err := m.Check(release.AssetName("fleet-node", runtime.GOOS, runtime.GOARCH), f); err != nil {
			return "", "", proto.Errorf(proto.CodeDenied, "%v", err)
		}
		if c, ok := release.Compare(m.Version, version.Version); ok && c < 0 && !admin {
			return "", "", proto.Errorf(proto.CodeDenied, "refusing to downgrade from %s to %s", version.Version, m.Version)
		}
		return TrustRelease, m.Version, nil
	}
	if admin && req.AllowUnsigned {
		return TrustAdmin, u.Version, nil
	}
	if !admin && s.settings().Elevation == ElevationAlways {
		return TrustElevation, u.Version, nil
	}
	why := "the binary is not from a signed release"
	if key == nil {
		why = "this node was built without a release key, so it cannot check release signatures"
	}
	if admin {
		return "", "", proto.Errorf(proto.CodeDenied, "%s; pass --allow-unsigned to install it anyway", why)
	}
	return "", "", proto.Errorf(proto.CodeDenied,
		"%s, and elevation on this node is %s, so the plane may not install unsigned binaries; "+
			"set elevation to always, or update from the node with 'fleet-node update'", why, s.settings().Elevation)
}

// stage copies the binary at path into the state directory, where only the
// supervisor can write, and hashes the copy. size bounds the copy when known.
func (s *Supervisor) stage(path string, size int64) (string, release.File, error) {
	limit := int64(release.MaxBinarySize)
	if size > 0 {
		limit = size
	}
	in, err := os.Open(path)
	if err != nil {
		return "", release.File{}, proto.Errorf(proto.CodeNotFound, "opening the staged binary: %v", err)
	}
	defer in.Close()
	if fi, err := in.Stat(); err != nil || !fi.Mode().IsRegular() {
		return "", release.File{}, proto.Errorf(proto.CodeBadRequest, "%s is not a regular file", path)
	}
	dir := filepath.Join(s.State.Dir, "update")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", release.File{}, err
	}
	name := "fleet-node.new"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	staged := filepath.Join(dir, name)
	out, err := os.OpenFile(staged, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o700)
	if err != nil {
		return "", release.File{}, err
	}
	f, err := release.Hash(io.TeeReader(io.LimitReader(in, limit+1), out))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return staged, release.File{}, err
	}
	if f.Size > limit {
		return staged, release.File{}, proto.Errorf(proto.CodeBadRequest, "the staged binary is larger than %d bytes", limit)
	}
	return staged, f, nil
}

// probe runs the new binary's version command, so a binary for the wrong
// platform, or a truncated one, is never installed.
func probe(ctx context.Context, path string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, path, "version")
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return err
	}
	if !strings.HasPrefix(out.String(), "fleet-node ") {
		return errors.New("it is not fleet-node")
	}
	return nil
}

// binary is the installed binary node.update replaces.
func (s *Supervisor) binary() (string, error) {
	if s.Binary != "" {
		return s.Binary, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(exe)
}

// restart stops the worker and ends Run with ErrRestart.
func (s *Supervisor) restart() {
	s.mu.Lock()
	s.restarting = true
	reload := s.reload
	s.mu.Unlock()
	if reload != nil {
		reload()
	}
}
