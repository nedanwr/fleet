package release

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSignVerify(t *testing.T) {
	dir := t.TempDir()
	names := []string{AssetName("fleet-node", "linux", "amd64"), AssetName("fleet-node", "windows", "arm64")}
	for i, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(strings.Repeat("x", i+10)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if names[1] != "fleet-node_windows_arm64.exe" {
		t.Fatalf("AssetName = %q", names[1])
	}
	manifest, sums, err := Build(dir, "v0.1.0-beta.1", names, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(sums), "\n") != 2 || !strings.Contains(string(sums), "  fleet-node_linux_amd64\n") {
		t.Errorf("sums = %q", sums)
	}
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	sig := Sign(key, manifest)

	m, err := Verify(pub, manifest, sig)
	if err != nil {
		t.Fatal(err)
	}
	f, _ := HashFile(filepath.Join(dir, names[0]))
	if err := m.Check(names[0], f); err != nil {
		t.Error(err)
	}
	if m.Check(names[0], File{SHA256: f.SHA256, Size: f.Size + 1}) == nil {
		t.Error("Check accepted a wrong size")
	}
	if m.Check("fleet-node_darwin_arm64", f) == nil {
		t.Error("Check accepted a missing file")
	}

	other, _, _ := ed25519.GenerateKey(rand.Reader)
	if _, err := Verify(other, manifest, sig); err == nil {
		t.Error("verified with the wrong key")
	}
	tampered := []byte(strings.Replace(string(manifest), "beta.1", "beta.2", 1))
	if _, err := Verify(pub, tampered, sig); err == nil {
		t.Error("verified a tampered manifest")
	}
	if _, err := Verify(pub, manifest, []byte("junk")); err == nil {
		t.Error("verified a junk signature")
	}
}

func TestKey(t *testing.T) {
	defer func(k string) { PublicKey = k }(PublicKey)
	PublicKey = ""
	if k, err := Key(); k != nil || err != nil {
		t.Errorf("empty key = %v, %v", k, err)
	}
	PublicKey = "bm90IGEga2V5"
	if _, err := Key(); err == nil {
		t.Error("accepted a malformed key")
	}
}

func TestCompare(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"v0.1.0", "v0.1.0", 0},
		{"v0.1.0-beta.1", "v0.1.0", -1},
		{"v0.1.0-beta.1", "v0.1.0-beta.2", -1},
		{"v0.1.0-beta.2", "v0.1.0-beta.10", -1},
		{"v0.1.0-alpha", "v0.1.0-beta", -1},
		{"v0.1.0-beta", "v0.1.0-beta.1", -1},
		{"v1.0.0", "v0.9.9", 1},
		{"v0.10.0", "v0.9.0", 1},
	} {
		got, ok := Compare(c.a, c.b)
		if !ok || got != c.want {
			t.Errorf("Compare(%q, %q) = %d, %v; want %d", c.a, c.b, got, ok, c.want)
		}
		if back, _ := Compare(c.b, c.a); back != -c.want {
			t.Errorf("Compare(%q, %q) not antisymmetric", c.b, c.a)
		}
	}
	for _, bad := range []string{"dev", "v1.2", "1.2.3", "v0.1.0-3-gabcdef1", "v0.1.0-beta.1-2-gabcdef1", "v0.1.0-dirty", "v01.2.3"} {
		if _, ok := Compare(bad, "v0.1.0"); ok {
			t.Errorf("Compare accepted %q", bad)
		}
	}
}

func TestCheckUpdate(t *testing.T) {
	dir := t.TempDir()
	asset := AssetName("fleet-plane", "darwin", "arm64")
	os.WriteFile(filepath.Join(dir, asset), []byte("plane v0.2.0"), 0o755)
	manifest, _, _ := Build(dir, "v0.2.0", []string{asset}, nil)
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	sig := Sign(key, manifest)
	f, _ := HashFile(filepath.Join(dir, asset))

	if m, err := CheckUpdate(pub, manifest, sig, asset, f, "v0.1.0", false); err != nil || m.Version != "v0.2.0" {
		t.Fatalf("upgrade: %v, %v", m, err)
	}
	if _, err := CheckUpdate(pub, manifest, sig, asset, f, "dev", false); err != nil {
		t.Errorf("from a development build: %v", err)
	}
	var de *DowngradeError
	if _, err := CheckUpdate(pub, manifest, sig, asset, f, "v0.3.0-beta.1", false); !errors.As(err, &de) || de.To != "v0.2.0" {
		t.Errorf("downgrade: %v", err)
	}
	if _, err := CheckUpdate(pub, manifest, sig, asset, f, "v0.3.0", true); err != nil {
		t.Errorf("allowed downgrade: %v", err)
	}
	other, _, _ := ed25519.GenerateKey(rand.Reader)
	if _, err := CheckUpdate(other, manifest, sig, asset, f, "v0.1.0", false); err == nil {
		t.Error("accepted a manifest signed by another key")
	}
	if _, err := CheckUpdate(pub, manifest, sig, AssetName("fleet-node", "darwin", "arm64"), f, "v0.1.0", false); err == nil {
		t.Error("accepted an asset the manifest does not list")
	}
	g := f
	g.SHA256 = strings.Repeat("0", 64)
	if _, err := CheckUpdate(pub, manifest, sig, asset, g, "v0.1.0", false); err == nil {
		t.Error("accepted a file with another hash")
	}
}

func TestPrerelease(t *testing.T) {
	for v, want := range map[string][2]bool{
		"v1.2.0":            {false, true},
		"v1.2.0-beta.1":     {true, true},
		"dev":               {false, false},
		"v1.2.0-3-gabcdef1": {false, false},
	} {
		if pre, ok := Prerelease(v); pre != want[0] || ok != want[1] {
			t.Errorf("Prerelease(%q) = %v, %v; want %v", v, pre, ok, want)
		}
	}
}

func TestProbe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script")
	}
	dir := t.TempDir()
	script := func(name, out string) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte("#!/bin/sh\necho '"+out+"'\n"), 0o755)
		return p
	}
	if line, err := Probe(context.Background(), script("plane", "fleet-plane v0.2.0 (commit abc), ui embedded"), "fleet-plane"); err != nil ||
		line != "fleet-plane v0.2.0 (commit abc), ui embedded" {
		t.Errorf("probe: %q, %v", line, err)
	}
	if _, err := Probe(context.Background(), script("node", "fleet-node v0.2.0"), "fleet-plane"); err == nil {
		t.Error("a node binary passed as the plane")
	}
	os.WriteFile(filepath.Join(dir, "junk"), []byte("\x7fELF garbage"), 0o755)
	if _, err := Probe(context.Background(), filepath.Join(dir, "junk"), "fleet-plane"); err == nil {
		t.Error("a binary that does not run passed")
	}
}

// oldManifest is the manifest type of releases before Compat existed, as
// deployed nodes (v0.1.0-beta.1) parse it.
type oldManifest struct {
	Version string          `json:"version"`
	Files   map[string]File `json:"files"`
}

func TestManifestCompatGolden(t *testing.T) {
	dir := t.TempDir()
	asset := AssetName("fleet-node", "linux", "amd64")
	os.WriteFile(filepath.Join(dir, asset), []byte("0123456789"), 0o755)
	const sha = "84d89877f0d4041efb6bf91a16f0248f2fd573e6af05c19f96bedb9f882f7882"
	manifest, _, err := Build(dir, "v0.2.1", []string{asset}, &Compat{Proto: [2]uint16{1, 1}, MinPlane: "v0.2.0"})
	if err != nil {
		t.Fatal(err)
	}
	want := `{
  "version": "v0.2.1",
  "compat": {
    "proto": [
      1,
      1
    ],
    "min_plane": "v0.2.0"
  },
  "files": {
    "fleet-node_linux_amd64": {
      "sha256": "` + sha + `",
      "size": 10
    }
  }
}
`
	if string(manifest) != want {
		t.Fatalf("manifest =\n%s\nwant\n%s", manifest, want)
	}
	// A deployed node parses it as before: the same version and files,
	// compat ignored.
	var old oldManifest
	if err := json.Unmarshal(manifest, &old); err != nil || old.Version != "v0.2.1" ||
		old.Files[asset] != (File{SHA256: sha, Size: 10}) || len(old.Files) != 1 {
		t.Fatalf("old parse: %+v, %v", old, err)
	}
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	m, err := CheckUpdate(pub, manifest, Sign(key, manifest), asset, File{SHA256: sha, Size: 10}, "v0.1.0-beta.1", false)
	if err != nil || m.Compat == nil || m.Compat.MinPlane != "v0.2.0" {
		t.Fatalf("CheckUpdate: %+v, %v", m, err)
	}

	// A manifest from before Compat still verifies, with no compat.
	oldBytes := []byte(`{
  "version": "v0.1.0-beta.1",
  "files": {
    "fleet-node_linux_amd64": {
      "sha256": "` + sha + `",
      "size": 10
    }
  }
}
`)
	m, err = Verify(pub, oldBytes, Sign(key, oldBytes))
	if err != nil || m.Compat != nil || m.Version != "v0.1.0-beta.1" {
		t.Fatalf("old manifest: %+v, %v", m, err)
	}
	if !m.CompatibleWith("v0.1.0-beta.1", 1, 1) || m.CompatibleWith("v0.2.0", 1, 1) {
		t.Error("an old manifest is compatible with its own plane only")
	}
}

func TestCompatibleWith(t *testing.T) {
	m := &Manifest{Version: "v0.2.1", Compat: &Compat{Proto: [2]uint16{1, 2}, MinPlane: "v0.2.0"},
		Files: map[string]File{"fleet-node_linux_amd64": {}}}
	for _, c := range []struct {
		plane    string
		min, max uint16
		want     bool
	}{
		{"v0.2.0", 1, 1, true},
		{"v0.3.0", 1, 1, true},
		{"v0.2.1", 1, 1, true},
		{"v0.1.9", 1, 1, false},        // older than min_plane
		{"v0.2.0-beta.1", 1, 1, false}, // a pre-release sorts before its release
		{"v0.3.0", 3, 4, false},        // no common protocol
		{"v0.3.0", 2, 3, true},
		{"dev", 1, 1, false},
	} {
		if got := m.CompatibleWith(c.plane, c.min, c.max); got != c.want {
			t.Errorf("CompatibleWith(%s, %d..%d) = %v", c.plane, c.min, c.max, got)
		}
	}
	m.Compat.MinPlane = ""
	if !m.CompatibleWith("v0.1.0", 1, 1) || m.CompatibleWith("dev", 1, 1) {
		t.Error("no min_plane: any release plane speaking the protocol")
	}
	if !m.Has("fleet-node", "linux", "amd64") || m.Has("fleet-node", "darwin", "arm64") || m.Has("fleet-plane", "linux", "amd64") {
		t.Error("Has")
	}
}

func TestParseCompat(t *testing.T) {
	sha := strings.Repeat("a", 64)
	for js, ok := range map[string]bool{
		`{"version":"v1.0.0","compat":{"proto":[1,1]},"files":{}}`:                                      true,
		`{"version":"v1.0.0","compat":{"proto":[1,2],"min_plane":"v0.9.0"},"files":{}}`:                 true,
		`{"version":"v1.0.0","compat":{"proto":[0,1]},"files":{}}`:                                      false,
		`{"version":"v1.0.0","compat":{"proto":[2,1]},"files":{}}`:                                      false,
		`{"version":"v1.0.0","compat":{"proto":[1,1],"min_plane":"latest"},"files":{}}`:                 false,
		`{"version":"v1.0.0","compat":{"proto":[1,1]},"files":{"x":{"sha256":"` + sha + `","size":1}}}`: true,
	} {
		if _, err := Parse([]byte(js)); (err == nil) != ok {
			t.Errorf("Parse(%s): %v", js, err)
		}
	}
	if _, _, err := Build(t.TempDir(), "v1.0.0", nil, &Compat{}); err == nil {
		t.Error("Build accepted an empty protocol range")
	}
}
