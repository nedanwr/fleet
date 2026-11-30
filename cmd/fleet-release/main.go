// Command fleet-release signs Fleet releases. It is a maintainer tool, not
// part of a release: 'make release' and the release workflow run it.
//
//	fleet-release keygen -out release.key        # once; prints the public key to build in
//	fleet-release sign -dir dist/release -version v0.1.0-beta.1
//	fleet-release verify -dir dist/release -pubkey <base64>
//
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
	"strings"

	"github.com/nedanwr/fleet/internal/keys"
	"github.com/nedanwr/fleet/internal/release"
)

const usage = `fleet-release: sign and verify Fleet releases

Usage:
  fleet-release keygen -out <file>
  fleet-release sign -dir <dir> -version <version> [-key <file>]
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

func sign(args []string) error {
	fs := flag.NewFlagSet("sign", flag.ContinueOnError)
	dir := fs.String("dir", "dist/release", "release `directory`")
	ver := fs.String("version", "", "release `version`, e.g. v0.1.0-beta.1 (required)")
	keyPath := fs.String("key", "", "private key `file` (default $FLEET_RELEASE_KEY)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if _, ok := release.Compare(*ver, *ver); !ok {
		return fmt.Errorf("-version %q is not a release version (vMAJOR.MINOR.PATCH[-PRERELEASE])", *ver)
	}
	key, err := loadKey(*keyPath)
	if err != nil {
		return err
	}
	names, err := assets(*dir)
	if err != nil {
		return err
	}
	manifest, sums, err := release.Build(*dir, *ver, names)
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
	fmt.Fprintf(os.Stderr, "Signed %d binaries as %s with key %s.\n", len(names), *ver, keys.Fingerprint(keys.Public(key)))
	return nil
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
	fmt.Fprintf(os.Stderr, "%s: %d binaries verified for %s.\n", *dir, len(names), m.Version)
	return nil
}
