// Package release signs and verifies Fleet release binaries.
//
// A release is a directory of binaries named by [AssetName] (the names the
// GitHub release uses) plus a manifest listing each one's SHA-256 and size
// under the release version. The manifest is signed with the project's
// Ed25519 release key; nodes verify updates against the public half built
// into them ([PublicKey]), so a binary is only ever installed as an update
// if the release key signed it, for a version no older than the running one.
//
//	manifest.json      {"version": "v0.2.0", "compat": {...}, "files": {"fleet-node_linux_amd64": {...}, ...}}
//	manifest.json.sig  base64 Ed25519 signature over SignedPayload(manifest.json)
//	SHA256SUMS         the same hashes in sha256sum format, for people
//
// One semver tag stream holds every release, but a release need not carry
// every binary: a node-only release ships just fleet-node_* (a node fix
// without a plane update), a plane-only one just fleet-plane_*. Compat says
// which planes may hand a release's node binaries out (see
// [Manifest.CompatibleWith]); manifests from before it have none, and
// parsers from before it ignore it, so nodes of any version still verify
// new manifests.
//
// The package uses only the standard library: the supervisor imports it.
package release

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// PublicKey is the base64 Ed25519 release public key, set at link time by
// release builds:
//
//	-ldflags "-X github.com/nedanwr/fleet/internal/release.PublicKey=<base64>"
//
// Development builds have none, and so accept no release signatures; see
// the supervisor's node.update for what they accept instead.
var PublicKey = ""

// Key returns the built-in release key, or nil if this build has none.
func Key() (ed25519.PublicKey, error) {
	if PublicKey == "" {
		return nil, nil
	}
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(PublicKey))
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, errors.New("release: the built-in release key is malformed")
	}
	return ed25519.PublicKey(b), nil
}

// Names of the signature files in a release directory.
const (
	ManifestName = "manifest.json"
	SigName      = "manifest.json.sig"
	SumsName     = "SHA256SUMS"
)

// MaxBinarySize bounds a binary accepted as an update.
const MaxBinarySize = 512 << 20

// AssetName is a binary's name in a release: fleet-node_linux_amd64, or
// fleet-node_windows_arm64.exe.
func AssetName(cmd, goos, goarch string) string {
	return Exe(cmd+"_"+goos+"_"+goarch, goos)
}

// Exe returns name with the executable suffix goos needs.
func Exe(name, goos string) string {
	if goos == "windows" {
		return name + ".exe"
	}
	return name
}

// File is one binary in a manifest.
type File struct {
	SHA256 string `json:"sha256"` // lowercase hex
	Size   int64  `json:"size"`
}

// Manifest lists a release's binaries.
type Manifest struct {
	Version string `json:"version"`
	// Compat says which planes may hand this release's node binaries to
	// nodes. Nil in manifests made before it existed: such a release's
	// nodes go only with the plane of the same version.
	Compat *Compat         `json:"compat,omitempty"`
	Files  map[string]File `json:"files"`
}

// Compat is a release's compatibility statement.
type Compat struct {
	// Proto is the range of plane-node protocol versions (see package
	// proto) the release's binaries speak, lowest first.
	Proto [2]uint16 `json:"proto"`
	// MinPlane is the oldest plane release that may hand out this
	// release's node binaries; empty for any plane that speaks Proto.
	MinPlane string `json:"min_plane,omitempty"`
}

func (c *Compat) validate() error {
	if c.Proto[0] == 0 || c.Proto[0] > c.Proto[1] {
		return fmt.Errorf("invalid protocol range %d..%d", c.Proto[0], c.Proto[1])
	}
	if c.MinPlane != "" {
		if _, ok := Compare(c.MinPlane, c.MinPlane); !ok {
			return fmt.Errorf("min_plane %q is not a release version", c.MinPlane)
		}
	}
	return nil
}

// Has reports whether the release has cmd's binary for goos/goarch.
func (m *Manifest) Has(cmd, goos, goarch string) bool {
	_, ok := m.Files[AssetName(cmd, goos, goarch)]
	return ok
}

// CompatibleWith reports whether a plane running planeVersion, speaking
// protocol versions protoMin..protoMax, may hand this release's node
// binaries to its nodes. A plane's own release always may. Otherwise the
// release must say so: its protocol range overlaps the plane's, and the
// plane is a release no older than MinPlane. A manifest without Compat is
// compatible with its own version's plane only, as before Compat existed.
func (m *Manifest) CompatibleWith(planeVersion string, protoMin, protoMax uint16) bool {
	if m.Version == planeVersion {
		return true
	}
	c := m.Compat
	if c == nil || c.Proto[0] > protoMax || protoMin > c.Proto[1] {
		return false
	}
	if c.MinPlane == "" {
		_, ok := Compare(planeVersion, planeVersion)
		return ok
	}
	cmp, ok := Compare(planeVersion, c.MinPlane)
	return ok && cmp >= 0
}

// ctxManifest separates release signatures from every other Fleet signature.
const ctxManifest = "fleet/v1/release-manifest\x00"

// SignedPayload is what the release key signs: a context prefix and the
// manifest's exact bytes.
func SignedPayload(manifest []byte) []byte {
	return append([]byte(ctxManifest), manifest...)
}

// Sign signs manifest bytes, returning the contents of manifest.json.sig.
func Sign(key ed25519.PrivateKey, manifest []byte) []byte {
	sig := ed25519.Sign(key, SignedPayload(manifest))
	return []byte(base64.StdEncoding.EncodeToString(sig) + "\n")
}

// Verify checks sig (the contents of manifest.json.sig) over manifest with
// pub, and parses the manifest.
func Verify(pub ed25519.PublicKey, manifest, sig []byte) (*Manifest, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sig)))
	if err != nil || len(raw) != ed25519.SignatureSize {
		return nil, errors.New("release: malformed manifest signature")
	}
	if !ed25519.Verify(pub, SignedPayload(manifest), raw) {
		return nil, errors.New("release: manifest signature does not verify against the release key")
	}
	return Parse(manifest)
}

var (
	hexRE     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	versionRE = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+-]{0,63}$`)
)

// ValidVersion checks a version string is short and plain.
func ValidVersion(v string) error {
	if !versionRE.MatchString(v) {
		return fmt.Errorf("invalid version %q", v)
	}
	return nil
}

// ValidSHA256 checks a lowercase hex SHA-256.
func ValidSHA256(s string) error {
	if !hexRE.MatchString(s) {
		return fmt.Errorf("invalid SHA-256 %q", s)
	}
	return nil
}

// Parse decodes and checks a manifest without verifying it.
func Parse(manifest []byte) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(manifest, &m); err != nil {
		return nil, fmt.Errorf("release: manifest: %w", err)
	}
	if err := ValidVersion(m.Version); err != nil {
		return nil, fmt.Errorf("release: manifest: %w", err)
	}
	if m.Compat != nil {
		if err := m.Compat.validate(); err != nil {
			return nil, fmt.Errorf("release: manifest compat: %w", err)
		}
	}
	for name, f := range m.Files {
		if err := ValidSHA256(f.SHA256); err != nil || f.Size <= 0 {
			return nil, fmt.Errorf("release: manifest entry %q is malformed", name)
		}
	}
	return &m, nil
}

// Check reports whether the manifest lists name with exactly this file.
func (m *Manifest) Check(name string, f File) error {
	want, ok := m.Files[name]
	if !ok {
		return fmt.Errorf("release %s has no %s", m.Version, name)
	}
	if want != f {
		return fmt.Errorf("%s does not match release %s", name, m.Version)
	}
	return nil
}

// Hash reads r to the end, returning its SHA-256 and size.
func Hash(r io.Reader) (File, error) {
	h := sha256.New()
	n, err := io.Copy(h, r)
	if err != nil {
		return File{}, err
	}
	return File{SHA256: hex.EncodeToString(h.Sum(nil)), Size: n}, nil
}

// HashFile hashes the file at path.
func HashFile(path string) (File, error) {
	f, err := os.Open(path)
	if err != nil {
		return File{}, err
	}
	defer f.Close()
	return Hash(f)
}

// Build hashes the named files in dir into a manifest for version with
// compat (nil for none), and returns its JSON and the matching SHA256SUMS
// text.
func Build(dir, version string, names []string, compat *Compat) (manifest, sums []byte, err error) {
	if err := ValidVersion(version); err != nil {
		return nil, nil, err
	}
	if compat != nil {
		if err := compat.validate(); err != nil {
			return nil, nil, err
		}
	}
	m := Manifest{Version: version, Compat: compat, Files: map[string]File{}}
	names = slices.Sorted(slices.Values(names))
	var sb bytes.Buffer
	for _, n := range names {
		f, err := HashFile(dir + string(os.PathSeparator) + n)
		if err != nil {
			return nil, nil, err
		}
		m.Files[n] = f
		fmt.Fprintf(&sb, "%s  %s\n", f.SHA256, n)
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, nil, err
	}
	return append(b, '\n'), sb.Bytes(), nil
}

// Compare orders two release versions (vMAJOR.MINOR.PATCH[-PRERELEASE], as
// in semver: a pre-release sorts before its release). ok is false if either
// is not a release version, such as "dev" or a git describe string with
// commits after a tag.
func Compare(a, b string) (cmp int, ok bool) {
	va, oka := parseVersion(a)
	vb, okb := parseVersion(b)
	if !oka || !okb {
		return 0, false
	}
	for i := range 3 {
		if va.num[i] != vb.num[i] {
			if va.num[i] < vb.num[i] {
				return -1, true
			}
			return 1, true
		}
	}
	return comparePre(va.pre, vb.pre), true
}

type semver struct {
	num [3]int
	pre []string
}

var describeRE = regexp.MustCompile(`(^|-)\d+-g[0-9a-f]{4,}`)

var semverRE = regexp.MustCompile(`^v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-([0-9A-Za-z.-]+))?$`)

func parseVersion(s string) (semver, bool) {
	m := semverRE.FindStringSubmatch(s)
	if m == nil {
		return semver{}, false
	}
	var v semver
	for i := range 3 {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return semver{}, false
		}
		v.num[i] = n
	}
	if m[4] != "" {
		// git describe output (v1.2.3-4-gabcdef, -dirty) is a build after
		// or beside a tag, not a pre-release.
		if describeRE.MatchString(m[4]) || strings.HasSuffix(m[4], "dirty") {
			return semver{}, false
		}
		v.pre = strings.Split(m[4], ".")
	}
	return v, true
}

func comparePre(a, b []string) int {
	switch {
	case len(a) == 0 && len(b) == 0:
		return 0
	case len(a) == 0:
		return 1
	case len(b) == 0:
		return -1
	}
	for i := 0; i < len(a) && i < len(b); i++ {
		na, ea := strconv.Atoi(a[i])
		nb, eb := strconv.Atoi(b[i])
		switch {
		case ea == nil && eb == nil:
			if na != nb {
				if na < nb {
					return -1
				}
				return 1
			}
		case ea == nil:
			return -1
		case eb == nil:
			return 1
		default:
			if c := strings.Compare(a[i], b[i]); c != 0 {
				return c
			}
		}
	}
	switch {
	case len(a) < len(b):
		return -1
	case len(a) > len(b):
		return 1
	}
	return 0
}

// Prerelease reports whether v is a pre-release version (v1.2.0-beta.1).
// ok is false if v is not a release version at all (see Compare).
func Prerelease(v string) (pre, ok bool) {
	sv, ok := parseVersion(v)
	return ok && len(sv.pre) > 0, ok
}
