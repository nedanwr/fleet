// Package selfupdate replaces the control plane's own binary: with a
// release fetched from GitHub, or with a local file. A release is checked
// the way nodes check their updates (release.CheckUpdate: the manifest
// signed by the release key built into this binary, the file's hash listed
// in it, and no downgrade unless asked), then smoke-run and swapped in
// atomically (install.Binary, which moves a running binary aside on
// Windows). Restarting the plane on the new binary is the caller's job.
package selfupdate

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/nedanwr/fleet/internal/install"
	"github.com/nedanwr/fleet/internal/release"
	"github.com/nedanwr/fleet/internal/release/fetch"
)

// The binaries this package installs.
const (
	PlaneCmd = "fleet-plane"
	NodeCmd  = "fleet-node"
)

// What authorised an update.
const (
	// TrustRelease: signed by the release key built into this binary.
	TrustRelease = "release"
	// TrustUnverified: a downloaded release whose hashes were checked but
	// not its signature, because this build has no release key. Needs
	// AllowUnsigned.
	TrustUnverified = "unverified"
	// TrustUnsigned: a local binary with no release signature. Needs
	// AllowUnsigned.
	TrustUnsigned = "unsigned"
)

// Options says what to install where.
type Options struct {
	// Target is the binary to replace: absolute, with symlinks resolved.
	Target string
	// Current is the version Target runs, for the downgrade check.
	Current string
	// TargetBroken means Target did not report a version (Installed
	// failed: it is missing or does not run), so Current is only a guess:
	// it still guards against downgrades, but Target is never taken to be
	// up to date.
	TargetBroken bool
	// Version is the release to install; empty for the newest.
	Version string
	// Binary installs this local file instead of downloading a release.
	Binary string
	// ReleaseDir holds Binary's manifest.json and manifest.json.sig;
	// Binary's directory if empty. With no signed manifest, Binary is
	// unsigned.
	ReleaseDir string
	// AllowUnsigned installs a binary whose release signature cannot be
	// checked: a local build, or any download by a build without a release
	// key.
	AllowUnsigned bool
	// AllowDowngrade installs a release older than Current.
	AllowDowngrade bool
}

// Installed is the version the binary at target reports. It can differ
// from the running plane's version when the binary was replaced without a
// restart (--no-restart, or a failed one). When target is missing, does not
// run or does not say, it returns fallback with the error; pass
// Options.TargetBroken then, so the binary is replaced rather than taken to
// be up to date.
func Installed(ctx context.Context, target, fallback string) (string, error) {
	line, err := release.Probe(ctx, target, PlaneCmd)
	if err != nil {
		return fallback, fmt.Errorf("%s does not run: %w", target, err)
	}
	f := strings.Fields(line)
	if len(f) < 2 {
		return fallback, fmt.Errorf("%s does not say its version", target)
	}
	return f[1], nil
}

// ErrNoKey means this build cannot check release signatures.
var ErrNoKey = errors.New("this fleet-plane is a development build without the release key, so it cannot check a release's signature")

// Staged is a checked binary ready to install. Close removes it.
type Staged struct {
	// Path is the staged copy, beside Target.
	Path string
	// From and To are the versions before and after; To is empty for an
	// unsigned binary that does not say.
	From, To string
	Trust    string
	// UpToDate means Target already runs the release asked for; nothing
	// was staged.
	UpToDate bool

	opts     Options
	release  bool // To names a published release, whose manifest UpdateSibling may fetch
	dir      string
	key      ed25519.PublicKey
	manifest []byte // the release's, when downloaded
	sig      []byte
}

// Close removes the staged files.
func (s *Staged) Close() {
	if s.dir != "" {
		os.RemoveAll(s.dir) //nolint:errcheck // best effort
	}
}

// Prepare fetches or copies the new binary next to o.Target, checks it and
// smoke-runs it.
func Prepare(ctx context.Context, o Options) (*Staged, error) {
	if !filepath.IsAbs(o.Target) {
		return nil, errors.New("selfupdate: the target must be an absolute path")
	}
	key, err := release.Key()
	if err != nil {
		return nil, err
	}
	s := &Staged{opts: o, From: o.Current, key: key}
	if o.Binary == "" {
		if key == nil && !o.AllowUnsigned {
			return nil, ErrNoKey
		}
		if s.To = o.Version; s.To == "" {
			// Releases without this platform's plane (node-only ones) are
			// not plane updates.
			if s.To, err = fetch.LatestPlane(ctx, o.Current); err != nil {
				return nil, fmt.Errorf("looking up the newest release: %w", err)
			}
			// Newer than any release (a pre-release since withdrawn, say):
			// nothing to do unless a version is asked for.
			if c, ok := release.Compare(s.To, o.Current); ok && c < 0 && !o.TargetBroken {
				s.To, s.UpToDate = o.Current, true
				return s, nil
			}
		}
		if err := release.ValidVersion(s.To); err != nil {
			return nil, err
		}
		s.release = true
		if s.To == o.Current && !o.TargetBroken {
			s.UpToDate = true
			return s, nil
		}
		if c, ok := release.Compare(s.To, o.Current); ok && c < 0 && !o.AllowDowngrade {
			return nil, &release.DowngradeError{From: o.Current, To: s.To}
		}
	}
	if s.dir, err = os.MkdirTemp(filepath.Dir(o.Target), ".fleet-plane-update-"); err != nil {
		return nil, fmt.Errorf("staging the update next to %s: %w", o.Target, err)
	}
	if o.Binary == "" {
		err = s.download(ctx)
	} else {
		err = s.local()
	}
	if err == nil && !s.UpToDate {
		var line string
		line, err = probe(ctx, s.Path, PlaneCmd)
		if s.To == "" {
			// An unsigned build: say what it calls itself.
			if f := strings.Fields(line); len(f) > 1 && release.ValidVersion(f[1]) == nil {
				s.To = f[1]
			}
		}
	}
	if err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// download fetches release s.To's plane binary for this platform.
func (s *Staged) download(ctx context.Context) error {
	m, manifest, sig, err := fetch.FetchManifest(ctx, s.To, s.key)
	if err != nil {
		return err
	}
	s.manifest, s.sig = manifest, sig
	if !m.Has(PlaneCmd, runtime.GOOS, runtime.GOARCH) {
		return fmt.Errorf("release %s has no %s for %s/%s (it is a node-only release, or not built for this platform)",
			m.Version, PlaneCmd, runtime.GOOS, runtime.GOARCH)
	}
	s.Path, s.Trust = filepath.Join(s.dir, exeName(PlaneCmd)), TrustRelease
	if s.key == nil {
		s.Trust = TrustUnverified
	}
	return s.fetchChecked(ctx, m, PlaneCmd, s.Path, s.opts.AllowDowngrade)
}

// fetchChecked downloads cmd's asset of the staged release to dst and
// checks it against the manifest, verifying the signature again when this
// build has a key.
func (s *Staged) fetchChecked(ctx context.Context, m *release.Manifest, cmd, dst string, allowDowngrade bool) error {
	asset := release.AssetName(cmd, runtime.GOOS, runtime.GOARCH)
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	f, err := fetch.DownloadTo(ctx, m.Version, asset, out)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if s.key == nil {
		return m.Check(asset, f)
	}
	_, err = release.CheckUpdate(s.key, s.manifest, s.sig, asset, f, s.opts.Current, allowDowngrade)
	return err
}

// local copies the local binary and checks its signature, if any.
func (s *Staged) local() error {
	o := s.opts
	src, err := filepath.Abs(o.Binary)
	if err != nil {
		return err
	}
	dir := o.ReleaseDir
	if dir == "" {
		dir = filepath.Dir(src)
	}
	manifest, err1 := os.ReadFile(filepath.Join(dir, release.ManifestName))
	sig, err2 := os.ReadFile(filepath.Join(dir, release.SigName))
	signed := err1 == nil && err2 == nil
	if !signed && o.ReleaseDir != "" {
		return fmt.Errorf("no signed manifest in %s: %v", dir, errors.Join(err1, err2))
	}
	// Check the copy, so the file cannot change between check and install.
	s.Path = filepath.Join(s.dir, exeName(PlaneCmd))
	f, err := copyFile(src, s.Path)
	if err != nil {
		return err
	}
	switch {
	case signed && s.key != nil:
		m, err := release.CheckUpdate(s.key, manifest, sig, release.AssetName(PlaneCmd, runtime.GOOS, runtime.GOARCH),
			f, o.Current, o.AllowDowngrade)
		if err != nil {
			return err
		}
		if m.Version == o.Current && !o.TargetBroken {
			s.UpToDate, s.To = true, m.Version
			return nil
		}
		s.To, s.Trust = m.Version, TrustRelease
		return nil
	case o.AllowUnsigned:
		s.Trust = TrustUnsigned
		return nil
	case signed:
		return fmt.Errorf("%w; pass --allow-unsigned to install %s anyway", ErrNoKey, o.Binary)
	default:
		return fmt.Errorf("%s is not from a signed release (no %s next to it); pass --allow-unsigned to install it anyway, "+
			"or --release with the directory holding its signed manifest", o.Binary, release.ManifestName)
	}
}

// Install swaps the staged binary in for the target.
func (s *Staged) Install() error {
	if s.UpToDate {
		return nil
	}
	if _, err := install.Binary(s.Path, s.opts.Target); err != nil {
		return fmt.Errorf("replacing %s: %w", s.opts.Target, err)
	}
	return nil
}

// Sibling is the node binary next to the target, which the plane hands to
// installers and nodes of this platform (see plane.DefaultBinaryDirs).
func (s *Staged) Sibling() string {
	return filepath.Join(filepath.Dir(s.opts.Target), exeName(NodeCmd))
}

// ErrNoSibling means there is no node binary next to the plane.
var ErrNoSibling = errors.New("no fleet-node next to fleet-plane")

// ErrSiblingCurrent means the node binary next to the plane already is the
// release's, so it was left as it is.
var ErrSiblingCurrent = errors.New("the node binary next to the plane already matches the release")

// ErrSiblingLeft means the node binary next to the plane is not this
// update's to replace; the error wrapping it says why.
var ErrSiblingLeft = errors.New("left as it is")

// ErrPlaneOnly means the release has no node binary for this platform (a
// plane-only release), so the one next to the plane was left as it is.
var ErrPlaneOnly = errors.New("the release has no fleet-node for this platform; the node binary next to the plane was left as it is")

// UpdateSibling replaces the node binary next to the target with the same
// release's, so the plane keeps handing out a node that matches it. Only a
// downloaded release has one to give; a node binary a node service runs
// (install.SystemBinary) is left to that node's own update. When the plane
// is already UpToDate it still checks the sibling against the release, so
// a retry finishes an update whose sibling step failed; it returns
// ErrSiblingCurrent when there is nothing to do.
func (s *Staged) UpdateSibling(ctx context.Context) (string, error) {
	path := s.Sibling()
	if fi, err := os.Stat(path); err != nil || !fi.Mode().IsRegular() {
		return path, ErrNoSibling
	}
	if s.manifest == nil && !(s.UpToDate && s.release) {
		return path, fmt.Errorf("only a downloaded release updates it; replace it yourself if it should match: %w", ErrSiblingLeft)
	}
	if sameFile(path, install.SystemBinary()) {
		return path, fmt.Errorf("this machine's node service runs it; update that node with 'fleet node update': %w", ErrSiblingLeft)
	}
	if s.manifest == nil {
		var err error
		if _, s.manifest, s.sig, err = fetch.FetchManifest(ctx, s.To, s.key); err != nil {
			return path, err
		}
	}
	m, err := release.Parse(s.manifest)
	if err != nil {
		return path, err
	}
	if !m.Has(NodeCmd, runtime.GOOS, runtime.GOARCH) {
		return path, ErrPlaneOnly
	}
	if f, err := release.HashFile(path); err == nil && m.Check(release.AssetName(NodeCmd, runtime.GOOS, runtime.GOARCH), f) == nil {
		return path, ErrSiblingCurrent
	}
	if s.dir == "" {
		if s.dir, err = os.MkdirTemp(filepath.Dir(s.opts.Target), ".fleet-plane-update-"); err != nil {
			return path, fmt.Errorf("staging the update next to %s: %w", s.opts.Target, err)
		}
	}
	staged := filepath.Join(s.dir, exeName(NodeCmd))
	// The plane chose this release, so a node binary newer than it is
	// replaced too: they should match.
	if err := s.fetchChecked(ctx, m, NodeCmd, staged, true); err != nil {
		return path, err
	}
	if _, err := probe(ctx, staged, NodeCmd); err != nil {
		return path, err
	}
	if _, err := install.Binary(staged, path); err != nil {
		return path, err
	}
	return path, nil
}

func probe(ctx context.Context, path, cmd string) (string, error) {
	line, err := release.Probe(ctx, path, cmd)
	if err != nil {
		return "", fmt.Errorf("the new %s does not run on this machine: %w", cmd, err)
	}
	return line, nil
}

// copyFile copies src to dst (executable) and hashes what it wrote.
func copyFile(src, dst string) (release.File, error) {
	in, err := os.Open(src)
	if err != nil {
		return release.File{}, err
	}
	defer in.Close()
	if fi, err := in.Stat(); err != nil || !fi.Mode().IsRegular() {
		return release.File{}, fmt.Errorf("%s is not a regular file", src)
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return release.File{}, err
	}
	f, err := release.Hash(io.TeeReader(io.LimitReader(in, release.MaxBinarySize+1), out))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil && f.Size > release.MaxBinarySize {
		err = fmt.Errorf("%s is larger than %d bytes", src, release.MaxBinarySize)
	}
	return f, err
}

func exeName(cmd string) string {
	if runtime.GOOS == "windows" {
		return cmd + ".exe"
	}
	return cmd
}

func sameFile(a, b string) bool {
	fa, err1 := os.Stat(a)
	fb, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(fa, fb)
}

// Describe is a one-line summary of what Install changes.
func (s *Staged) Describe() string {
	to := s.To
	if to == "" {
		to = "an unversioned build"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s -> %s", s.From, to)
	if s.Trust != "" {
		fmt.Fprintf(&b, " (%s)", s.Trust)
	}
	return b.String()
}
