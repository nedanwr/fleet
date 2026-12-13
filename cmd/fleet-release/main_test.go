package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nedanwr/fleet/internal/keys"
	"github.com/nedanwr/fleet/internal/release"
)

func TestParseProto(t *testing.T) {
	for in, want := range map[string][2]uint16{"1": {1, 1}, "1-2": {1, 2}, "3-3": {3, 3}} {
		if got, err := parseProto(in); err != nil || got != want {
			t.Errorf("parseProto(%q) = %v, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "0-1", "2-1", "a", "1-", "70000"} {
		if _, err := parseProto(bad); err == nil {
			t.Errorf("parseProto(%q) accepted", bad)
		}
	}
}

func TestSignComponents(t *testing.T) {
	key, _ := keys.Generate()
	keyFile := filepath.Join(t.TempDir(), "release.key")
	if err := keys.Save(keyFile, key); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, n := range []string{"fleet-node_linux_amd64", "fleet-node_windows_amd64.exe"} {
		os.WriteFile(filepath.Join(dir, n), []byte(n), 0o755)
	}
	base := []string{"-dir", dir, "-version", "v0.2.1", "-key", keyFile}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"-component", "plane"}, "holds the binaries of nodes only"},
		{[]string{"-component", "all"}, "holds the binaries of nodes only"},
		{[]string{"-component", "both"}, "want node, plane or all"},
		{[]string{"-min-plane", "v0.3.0"}, "newer than the release"},
		{[]string{"-min-plane", "latest"}, "not a release version"},
		{[]string{"-proto", "2-1"}, "protocol range"},
	} {
		if err := sign(append(append([]string{}, base...), c.args...)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("sign %v: %v, want %q", c.args, err, c.want)
		}
	}

	// A node-only release for planes from v0.2.0.
	if err := sign(append(base, "-component", "node", "-min-plane", "v0.2.0")); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(dir, release.ManifestName))
	sig, _ := os.ReadFile(filepath.Join(dir, release.SigName))
	m, err := release.Verify(keys.Public(key), data, sig)
	if err != nil || m.Compat == nil || m.Compat.MinPlane != "v0.2.0" || m.Compat.Proto != [2]uint16{1, 1} || len(m.Files) != 2 {
		t.Fatalf("manifest %+v, %v", m, err)
	}
	if !m.CompatibleWith("v0.2.0", 1, 1) || m.CompatibleWith("v0.1.9", 1, 1) {
		t.Error("compat does not match -min-plane")
	}
	if components(sortedKeys(m.Files)) != componentNode {
		t.Error("not a node-only release")
	}

	// The default: strict, for planes from the release itself.
	if err := sign(base); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(filepath.Join(dir, release.ManifestName))
	if m, err = release.Parse(data); err != nil || m.Compat.MinPlane != "v0.2.1" {
		t.Fatalf("default min_plane: %+v, %v", m, err)
	}
}

func sortedKeys(m map[string]release.File) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
