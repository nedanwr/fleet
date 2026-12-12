// Command fleet-release signs Fleet releases. It is a maintainer tool, not
// part of a release: 'make release' and the release workflow run it.
//
//	fleet-release keygen -out release.key        # once; prints the public key to build in
//	fleet-release sign -dir dist/release -version v0.2.0
//	fleet-release sign -dir dist/release -version v0.2.1 -component node -min-plane v0.2.0
//	fleet-release verify -dir dist/release -pubkey <base64>
//
// A release signs whichever binaries are in the directory: all of them, or
// only the nodes' (a node-only release) or only the plane's. Its manifest
// says which planes may hand its node binaries out: -min-plane, by default
// the release itself, and the protocol range this build speaks (-proto).
// The private key is read from the file given with -key, or from
// $FLEET_RELEASE_KEY (the key file's PEM text) in CI.
package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/nedanwr/fleet/internal/keys"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/release"
)

const usage = `fleet-release: sign and verify Fleet releases

Usage:
  fleet-release keygen -out <file>
  fleet-release sign -dir <dir> -version <version> [-key <file>] [-component node|plane|all]
                    [-min-plane <version>] [-proto <min>-<max>]
  fleet-release verify -dir <dir> [-pubkey <base64>]
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "keygen":
		err = keygen(os.Args[2:])
	case "sign":
		err = sign(os.Args[2:])
	case "verify":
		err = verify(os.Args[2:])
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "fleet-release %s: %v\n", os.Args[1], err)
		os.Exit(1)
	}
}

func keygen(args []string) error {
	fs := flag.NewFlagSet("keygen", flag.ContinueOnError)
	out := fs.String("out", "", "write the private key to this `file` (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" {
		return errors.New("-out is required")
	}
	if _, err := os.Stat(*out); err == nil {
		return fmt.Errorf("%s exists; refusing to overwrite a release key", *out)
	}
	key, err := keys.Generate()
	if err != nil {
		return err
	}
	if err := keys.Save(*out, key); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Private key written to %s. Keep it offline, or in the FLEET_RELEASE_KEY secret.\n"+
		"Build this public key into releases (RELEASE_PUBKEY / the FLEET_RELEASE_PUBKEY variable):\n\n", *out)
	fmt.Println(base64.StdEncoding.EncodeToString(keys.Public(key)))
	return nil
}

func loadKey(path string) (ed25519.PrivateKey, error) {
	if path != "" {
		return keys.Load(path)
	}
	pem := os.Getenv("FLEET_RELEASE_KEY")
	if pem == "" {
		return nil, errors.New("pass -key or set FLEET_RELEASE_KEY")
	}
	// keys.Load reads a file; go through a private temporary one.
	f, err := os.CreateTemp("", "fleet-release-*.key")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	if _, err := f.WriteString(pem); err != nil {
		f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	return keys.Load(f.Name())
}

// assets are the release binaries in dir.
func assets(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		n := e.Name()
		if e.Type().IsRegular() && (strings.HasPrefix(n, "fleet-node_") || strings.HasPrefix(n, "fleet-plane_")) {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("no fleet-node_* or fleet-plane_* binaries in %s", dir)
	}
	slices.Sort(names)
	return names, nil
}

// Release components: which binaries a release carries.
const (
	componentNode  = "node"
	componentPlane = "plane"
	componentAll   = "all"
)

// components says which binaries names hold: node, plane or all.
func components(names []string) string {
	var node, plane bool
	for _, n := range names {
		node = node || strings.HasPrefix(n, "fleet-node_")
		plane = plane || strings.HasPrefix(n, "fleet-plane_")
	}
	switch {
	case node && plane:
		return componentAll
	case node:
		return componentNode
	default:
		return componentPlane
	}
}

// parseProto reads a protocol range: "1-2", or "1" for 1-1.
func parseProto(s string) ([2]uint16, error) {
	lo, hi, found := strings.Cut(s, "-")
	if !found {
		hi = lo
	}
	a, err1 := strconv.ParseUint(lo, 10, 16)
	b, err2 := strconv.ParseUint(hi, 10, 16)
	if err1 != nil || err2 != nil || a == 0 || a > b {
		return [2]uint16{}, fmt.Errorf("-proto %q is not a protocol range like 1-2", s)
	}
	return [2]uint16{uint16(a), uint16(b)}, nil
}

func sign(args []string) error {
	fs := flag.NewFlagSet("sign", flag.ContinueOnError)
	dir := fs.String("dir", "dist/release", "release `directory`")
	ver := fs.String("version", "", "release `version`, e.g. v0.1.0-beta.1 (required)")
	keyPath := fs.String("key", "", "private key `file` (default $FLEET_RELEASE_KEY)")
	component := fs.String("component", "", "check the directory holds exactly these binaries: `node`, plane or all (default: whatever is there)")
	minPlane := fs.String("min-plane", "", "oldest plane `version` that may hand out this release's node binaries (default: this release)")
	protoRange := fs.String("proto", fmt.Sprintf("%d-%d", proto.MinVersion, proto.Version), "plane-node protocol `range` the binaries speak")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if _, ok := release.Compare(*ver, *ver); !ok {
		return fmt.Errorf("-version %q is not a release version (vMAJOR.MINOR.PATCH[-PRERELEASE])", *ver)
	}
	compat := &release.Compat{MinPlane: *minPlane}
	if compat.MinPlane == "" {
		compat.MinPlane = *ver
	}
	if c, ok := release.Compare(compat.MinPlane, *ver); !ok {
		return fmt.Errorf("-min-plane %q is not a release version", compat.MinPlane)
	} else if c > 0 {
		return fmt.Errorf("-min-plane %s is newer than the release %s", compat.MinPlane, *ver)
	}
	var err error
	if compat.Proto, err = parseProto(*protoRange); err != nil {
		return err
	}
	switch *component {
	case "", componentNode, componentPlane, componentAll:
	default:
		return fmt.Errorf("-component %q: want node, plane or all", *component)
	}
	key, err := loadKey(*keyPath)
	if err != nil {
		return err
	}
	names, err := assets(*dir)
	if err != nil {
		return err
	}
	has := components(names)
	if *component != "" && *component != has {
		return fmt.Errorf("-component is %s, but %s holds the binaries of %s", *component, *dir, describe(has))
	}
	manifest, sums, err := release.Build(*dir, *ver, names, compat)
	if err != nil {
		return err
	}
	for name, data := range map[string][]byte{
		release.ManifestName: manifest,
		release.SigName:      release.Sign(key, manifest),
		release.SumsName:     sums,
	} {
		if err := os.WriteFile(filepath.Join(*dir, name), data, 0o644); err != nil {
			return err
		}
	}
	fmt.Fprintf(os.Stderr, "Signed %d binaries (%s) as %s with key %s; nodes go to planes %s and newer, protocol %d-%d.\n",
		len(names), describe(has), *ver, keys.Fingerprint(keys.Public(key)), compat.MinPlane, compat.Proto[0], compat.Proto[1])
	return nil
}

func describe(component string) string {
	switch component {
	case componentNode:
		return "nodes only"
	case componentPlane:
		return "the plane only"
	}
	return "the plane and nodes"
}

func verify(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	dir := fs.String("dir", "dist/release", "release `directory`")
	pubB64 := fs.String("pubkey", release.PublicKey, "base64 release public `key` (default: the built-in one)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *pubB64 == "" {
		return errors.New("pass -pubkey; this build has no release key")
	}
	pub, err := base64.StdEncoding.DecodeString(*pubB64)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return errors.New("-pubkey is not a base64 Ed25519 public key")
	}
	manifest, err := os.ReadFile(filepath.Join(*dir, release.ManifestName))
	if err != nil {
		return err
	}
	sig, err := os.ReadFile(filepath.Join(*dir, release.SigName))
	if err != nil {
		return err
	}
	m, err := release.Verify(pub, manifest, sig)
	if err != nil {
		return err
	}
	names, err := assets(*dir)
	if err != nil {
		return err
	}
	for _, n := range names {
		f, err := release.HashFile(filepath.Join(*dir, n))
		if err != nil {
			return err
		}
		if err := m.Check(n, f); err != nil {
			return err
		}
	}
	if len(names) != len(m.Files) {
		return fmt.Errorf("the manifest lists %d files but %s has %d", len(m.Files), *dir, len(names))
	}
	compat := "no compat statement: its nodes go with its own plane only"
	if c := m.Compat; c != nil {
		from := c.MinPlane
		if from == "" {
			from = "any plane"
		}
		compat = fmt.Sprintf("nodes for planes from %s, protocol %d-%d", from, c.Proto[0], c.Proto[1])
	}
	fmt.Fprintf(os.Stderr, "%s: %d binaries verified for %s: %s (component %s); %s.\n",
		*dir, len(names), m.Version, describe(components(names)), components(names), compat)
	return nil
}
