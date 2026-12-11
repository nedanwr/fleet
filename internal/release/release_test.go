package release

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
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
	manifest, sums, err := Build(dir, "v0.1.0-beta.1", names)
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
	manifest, _, _ := Build(dir, "v0.2.0", []string{asset})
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
