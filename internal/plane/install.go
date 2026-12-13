package plane

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"text/template"
	"time"

	"github.com/nedanwr/fleet/internal/install"
	"github.com/nedanwr/fleet/internal/release"
	"github.com/nedanwr/fleet/internal/version"
)

// Install paths served on the tailnet. The scripts download the node binary
// from the plane and run 'fleet-node install', which does the real work.
const (
	InstallPath    = "/install"
	InstallPS1Path = "/install.ps1"
	DownloadPath   = "/dl/fleet-node/" // + {os}/{arch}
)

// Platforms nodes run on.
var platforms = map[string]bool{
	"linux/amd64": true, "linux/arm64": true,
	"darwin/amd64": true, "darwin/arm64": true,
	"windows/amd64": true, "windows/arm64": true,
}

// downloadFetchTimeout bounds fetching a release node binary for an
// installer when the plane has no verified copy yet.
const downloadFetchTimeout = 2 * time.Minute

// isReleaseTag reports whether v is a release version (vX.Y.Z[-pre]) by
// the grammar release.Compare uses, so --node-release pins, downloads
// and cache directories all accept the same tags.
func isReleaseTag(v string) bool {
	_, ok := release.Compare(v, v)
	return ok
}

// Binaries locates node binaries to hand to installers and nodes.
//
// Binaries in Dirs (--node-binaries) always win. Otherwise a release build
// hands out the node release it resolves for the platform (see
// Plane.nodeTarget), kept in Cache/<version>/, then its own release's, then
// whatever the Defaults hold.
type Binaries struct {
	// Dirs are searched first, in order, for fleet-node_<os>_<arch>[.exe],
	// <os>_<arch>/fleet-node[.exe] (the layout of 'make build-all'), and,
	// for this machine's own platform, fleet-node[.exe].
	Dirs []string
	// Defaults are searched the same way when no release binary is found
	// (development builds, or offline).
	Defaults []string
	// Cache is where a release build of the plane keeps node binaries it
	// fetched from GitHub releases, one directory per release version.
	// Empty disables fetching.
	Cache string
}

// DefaultBinaryDirs are searched when no directory is configured: next to
// the plane executable, its dist/ folder, and the state directory's bin/.
func DefaultBinaryDirs(stateDir string) []string {
	var dirs []string
	if exe, err := install.Self(); err == nil {
		d := filepath.Dir(exe)
		dirs = append(dirs, d, filepath.Join(d, "dist"), filepath.Join(d, "..", "dist"))
	}
	return append(dirs, filepath.Join(stateDir, "bin"))
}

// Find returns the path of the node binary for goos/goarch in Dirs or
// Defaults, without fetching anything.
func (b Binaries) Find(goos, goarch string) (string, error) {
	if !platforms[goos+"/"+goarch] {
		return "", fmt.Errorf("unsupported platform %s/%s", goos, goarch)
	}
	if p, ok := b.find(b.Dirs, goos, goarch); ok {
		return p, nil
	}
	if p, ok := b.find(b.Defaults, goos, goarch); ok {
		return p, nil
	}
	return "", errNoBinary(goos, goarch)
}

func errNoBinary(goos, goarch string) error {
	return fmt.Errorf("no fleet-node binary for %s/%s; build it with 'make build-all' and start the plane with --node-binaries <dir>", goos, goarch)
}

// find searches dirs for the node binary for goos/goarch.
func (b Binaries) find(dirs []string, goos, goarch string) (string, bool) {
	ext := release.Exe("", goos)
	names := []string{
		release.AssetName("fleet-node", goos, goarch),
		filepath.Join(goos+"_"+goarch, "fleet-node"+ext),
	}
	if goos == runtime.GOOS && goarch == runtime.GOARCH {
		names = append(names, "fleet-node"+ext)
	}
	for _, d := range dirs {
		if b.staleCache(d) {
			continue
		}
		for _, n := range names {
			p := filepath.Join(d, n)
			if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
				return p, true
			}
		}
	}
	return "", false
}

// staleCache reports whether dir is the cache's top directory holding
// another release than this plane's, as planes before per-version cache
// directories left it: such binaries are not handed out.
func (b Binaries) staleCache(dir string) bool {
	if b.Cache == "" || filepath.Clean(dir) != filepath.Clean(b.Cache) || !isReleaseTag(version.Version) {
		return false
	}
	data, err := os.ReadFile(filepath.Join(dir, release.ManifestName))
	if err != nil {
		return false // binaries put there by hand
	}
	m, err := release.Parse(data)
	return err == nil && m.Version != version.Version
}

// cacheDir is where release v's node binaries are cached.
func (b Binaries) cacheDir(v string) string {
	return filepath.Join(b.Cache, v)
}

// cached returns release v's node binary for goos/goarch from the cache,
// or nil; see verified.
func (b Binaries) cached(v, goos, goarch string) *NodeBinary {
	if b.Cache == "" || !isReleaseTag(v) {
		return nil
	}
	return b.verified([]string{b.cacheDir(v)}, v, goos, goarch)
}

// localRelease returns release v's node binary for goos/goarch from
// Defaults, or nil; see verified.
func (b Binaries) localRelease(v, goos, goarch string) *NodeBinary {
	return b.verified(b.Defaults, v, goos, goarch)
}

// verified returns the node binary for goos/goarch found in dirs that a
// manifest beside it, verified with the built-in release key, says is
// release v's, or nil. A development build has no key to verify one with,
// so its unsigned binaries are only handed out from Dirs or as the
// unpinned fallback.
func (b Binaries) verified(dirs []string, v, goos, goarch string) *NodeBinary {
	if key, err := release.Key(); key == nil || err != nil {
		return nil
	}
	path, ok := b.find(dirs, goos, goarch)
	if !ok {
		return nil
	}
	nb, err := b.binaryAt(path, goos, goarch)
	if err != nil || nb.Version != v || len(nb.ManifestSig) == 0 {
		return nil
	}
	return nb
}

// downloadPath returns the node binary installers download for
// goos/goarch, and the release the plane resolved for the platform: one in
// Dirs; else that release's, from the cache or Defaults; else, only when no
// release was resolved, the plane's own release's or any in Defaults. With
// no verified local copy of the resolved release it returns an error, and
// the caller fetches that release rather than hand out an older one.
//
// Unlike nodeBinary it does not prepare an update payload: a release
// binary's verified version is remembered while the file looks unchanged,
// so HEAD requests do not hash the whole binary. want, for a release
// binary, is the hash its signature was verified for; the caller checks the
// bytes it serves against it.
//
// done, never nil, lets the plane prune the cached release the path is in;
// the caller calls it once it has opened the file.
func (p *Plane) downloadPath(ctx context.Context, goos, goarch string) (path, target string, want *release.File, done func(), err error) {
	b := p.binaries
	nop := func() {}
	if !platforms[goos+"/"+goarch] {
		return "", "", nil, nop, fmt.Errorf("unsupported platform %s/%s", goos, goarch)
	}
	if path, ok := b.find(b.Dirs, goos, goarch); ok {
		return path, "", nil, nop, nil
	}
	target, versions, _ := p.nodeVersions(ctx, goos, goarch)
	if target != "" {
		versions = versions[:1]
	}
	for _, v := range versions {
		done := p.nodes.hold(v)
		if path, f, ok := p.releasePath(v, goos, goarch); ok {
			return path, target, &f, done, nil
		}
		done()
	}
	if target != "" {
		return "", target, nil, nop, fmt.Errorf("no local fleet-node binary for %s/%s from release %s", goos, goarch, target)
	}
	if path, ok := b.find(b.Defaults, goos, goarch); ok {
		return path, "", nil, nop, nil
	}
	return "", "", nil, nop, errNoBinary(goos, goarch)
}

// releasePath returns the path of release v's node binary for goos/goarch
// in the cache or Defaults, verified with the built-in release key: the
// binaries cached and localRelease hand out, and the hash it was verified
// for.
func (p *Plane) releasePath(v, goos, goarch string) (string, release.File, bool) {
	b := p.binaries
	if key, err := release.Key(); key == nil || err != nil {
		return "", release.File{}, false
	}
	var dirs [][]string
	if b.Cache != "" && isReleaseTag(v) {
		dirs = append(dirs, []string{b.cacheDir(v)})
	}
	for _, d := range append(dirs, b.Defaults) {
		if path, ok := b.find(d, goos, goarch); ok {
			if got, f := p.nodes.localFile(b, path, goos, goarch); got == v {
				return path, f, true
			}
		}
	}
	return "", release.File{}, false
}

func (p *Plane) handleDownload(w http.ResponseWriter, r *http.Request) {
	goos, goarch := r.PathValue("os"), r.PathValue("arch")
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	path, target, want, done, err := p.downloadPath(ctx, goos, goarch)
	if err != nil && platforms[goos+"/"+goarch] && isReleaseTag(target) {
		// Installers run what they download unchecked, so they are never
		// sent to GitHub: the plane fetches the release, verifies it with
		// the built-in release key, and serves its copy. A development
		// build cannot verify one, so it serves none.
		path, want, done, err = p.fetchForDownload(r.Context(), goos, goarch)
	}
	if err != nil {
		httpError(w, http.StatusNotFound, err.Error())
		return
	}
	// Once open, the file can be served even if its release is pruned.
	f, err := os.Open(path)
	done()
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		httpError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// A release binary was verified by its hash, maybe on an earlier
	// request: check the bytes about to be served, from this open file,
	// still have it. A HEAD request serves none.
	if want != nil && r.Method != http.MethodHead {
		got, err := release.Hash(f)
		if err == nil && got != *want {
			p.nodes.forget(path)
			err = fmt.Errorf("%s changed since its release signature was checked", path)
		}
		if err == nil {
			_, err = f.Seek(0, io.SeekStart)
		}
		if err != nil {
			httpError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	name := release.Exe("fleet-node", goos)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	http.ServeContent(w, r, name, fi.ModTime(), f)
}

// fetchForDownload fetches the node binary for goos/goarch from the release
// the plane resolves for it (see nodeBinary) and returns its path only if
// the release key verified it, with the hash it verified. done, never nil,
// ends the hold on its cached release.
func (p *Plane) fetchForDownload(ctx context.Context, goos, goarch string) (path string, want *release.File, done func(), err error) {
	ctx, cancel := context.WithTimeout(ctx, downloadFetchTimeout)
	defer cancel()
	nb, target, err := p.nodeBinary(ctx, goos, goarch)
	if err != nil {
		return "", nil, func() {}, err
	}
	if !isReleaseTag(target) || nb.Version != target || len(nb.ManifestSig) == 0 {
		nb.Release()
		return "", nil, func() {}, fmt.Errorf("no verified fleet-node binary for %s/%s from release %s", goos, goarch, target)
	}
	return nb.Path, &nb.File, nb.Release, nil
}

// installBase is the plane URL scripts and install commands use: the
// configured tailnet URL, or the address the request came in on.
func (p *Plane) installBase(r *http.Request) (string, error) {
	base := p.url
	if base == "" && r != nil {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		base = scheme + "://" + r.Host
	}
	if !safeURL.MatchString(base) {
		return "", errors.New("the plane has no usable tailnet address")
	}
	return base, nil
}

// safeURL keeps the URL pasted into scripts free of quotes and shell syntax.
var safeURL = regexp.MustCompile(`^https?://[A-Za-z0-9.-]+(:\d+)?$`)

func (p *Plane) handleInstallScript(tmpl *template.Template, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		base, err := p.installBase(r)
		if err != nil {
			httpError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "no-store")
		tmpl.Execute(w, map[string]string{"URL": base}) //nolint:errcheck // client went away
	}
}

// InstallCommands are the one-line installs for a join token.
type InstallCommands struct {
	Shell      string `json:"sh"`         // Linux and macOS
	PowerShell string `json:"powershell"` // Windows
}

// installCommands returns the one-liners that install a node with token.
func installCommands(base, token string) InstallCommands {
	return InstallCommands{
		Shell:      fmt.Sprintf("curl -fsSL %s%s | sh -s -- --token %s", base, InstallPath, token),
		PowerShell: fmt.Sprintf("& ([scriptblock]::Create((irm %s%s))) -Token %s", base, InstallPS1Path, token),
	}
}

var shTemplate = template.Must(template.New("install.sh").Parse(strings.TrimLeft(`
#!/bin/sh
# Fleet node installer, served by the plane at {{.URL}}.
#
#   curl -fsSL {{.URL}}/install | sh -s -- --token <token> [--run-as fleet|<user>|root]
#
# It downloads fleet-node from the plane and runs 'fleet-node install', which
# checks Tailscale, pairs this machine, asks which user agent commands run
# as, and registers the service. Any flags are passed on to it.
set -eu

PLANE='{{.URL}}'

case "$(uname -s)" in
  Linux) os=linux ;;
  Darwin) os=darwin ;;
  *) echo "fleet: unsupported OS $(uname -s)" >&2; exit 1 ;;
esac
case "$(uname -m)" in
  x86_64 | amd64) arch=amd64 ;;
  aarch64 | arm64) arch=arm64 ;;
  *) echo "fleet: unsupported architecture $(uname -m)" >&2; exit 1 ;;
esac

tmp=$(mktemp -d 2>/dev/null || mktemp -d -t fleet)
trap 'rm -rf "$tmp"' EXIT INT TERM

echo "==> Downloading fleet-node for $os/$arch from $PLANE"
if command -v curl >/dev/null 2>&1; then
  curl -fsSL "$PLANE/dl/fleet-node/$os/$arch" -o "$tmp/fleet-node"
elif command -v wget >/dev/null 2>&1; then
  wget -qO "$tmp/fleet-node" "$PLANE/dl/fleet-node/$os/$arch"
else
  echo "fleet: curl or wget is needed" >&2
  exit 1
fi
chmod +x "$tmp/fleet-node"

if [ "$(id -u)" -eq 0 ]; then
  "$tmp/fleet-node" install --plane "$PLANE" "$@"
else
  echo "==> Installing needs root; running it with sudo"
  sudo "$tmp/fleet-node" install --plane "$PLANE" "$@"
fi
`, "\n")))

var ps1Template = template.Must(template.New("install.ps1").Parse(strings.TrimLeft(`
# Fleet node installer, served by the plane at {{.URL}}.
#
# In an elevated PowerShell (Run as administrator):
#
#   & ([scriptblock]::Create((irm {{.URL}}/install.ps1))) -Token <token> [-RunAs fleet]
#
# It downloads fleet-node from the plane and runs 'fleet-node install', which
# checks Tailscale, pairs this machine, asks which user agent commands run
# as, and registers the service.
param(
  [string]$Token = "",
  [string]$RunAs = "",
  [switch]$AllowRoot,
  [string]$Elevation = "",
  [switch]$Yes
)
$ErrorActionPreference = 'Stop'
$Plane = '{{.URL}}'

$principal = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
  throw "Run this in an elevated PowerShell (right-click, Run as administrator)."
}
# The machine's architecture: an x64 PowerShell on ARM64 reports AMD64 in $env.
$arch = (Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Environment').PROCESSOR_ARCHITECTURE
switch ($arch) {
  'AMD64' { $arch = 'amd64' }
  'ARM64' { $arch = 'arm64' }
  default { throw "fleet: unsupported architecture $arch" }
}

$tmp = Join-Path ([IO.Path]::GetTempPath()) ("fleet-node-" + [guid]::NewGuid().ToString("N") + ".exe")
Write-Host "==> Downloading fleet-node for windows/$arch from $Plane"
$ProgressPreference = 'SilentlyContinue'
Invoke-WebRequest -UseBasicParsing -Uri "$Plane/dl/fleet-node/windows/$arch" -OutFile $tmp

$argv = @('install', '--plane', $Plane)
if ($Token) { $argv += @('--token', $Token) }
if ($RunAs) { $argv += @('--run-as', $RunAs) }
if ($AllowRoot) { $argv += '--allow-root' }
if ($Elevation) { $argv += @('--elevation', $Elevation) }
if ($Yes) { $argv += '--yes' }
try {
  # fleet-node writes progress to stderr, which Windows PowerShell 5.1 turns
  # into a terminating error under 'Stop' when output is redirected.
  $ErrorActionPreference = 'Continue'
  & $tmp @argv
  if ($LASTEXITCODE -ne 0) { throw "fleet-node install failed (exit code $LASTEXITCODE)" }
} finally {
  Remove-Item -Force -ErrorAction SilentlyContinue $tmp
}
`, "\n")))
