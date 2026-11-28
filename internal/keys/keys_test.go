package keys

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestSaveLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "node.key")
	k, created, err := LoadOrCreate(path)
	if err != nil || !created {
		t.Fatalf("LoadOrCreate: %v created=%v", err, created)
	}
	k2, created, err := LoadOrCreate(path)
	if err != nil || created {
		t.Fatalf("second LoadOrCreate: %v created=%v", err, created)
	}
	if !k.Equal(k2) {
		t.Fatal("reloaded key differs")
	}
	if Fingerprint(Public(k)) != Fingerprint(Public(k2)) {
		t.Fatal("fingerprint differs")
	}
}

func TestLoadRejectsOpenPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permissions only")
	}
	path := filepath.Join(t.TempDir(), "node.key")
	k, _ := Generate()
	if err := Save(path, k); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("expected error for world-readable key")
	}
}

func TestParsePublic(t *testing.T) {
	k, _ := Generate()
	if _, err := ParsePublic(Public(k)); err != nil {
		t.Fatal(err)
	}
	if _, err := ParsePublic([]byte("short")); err == nil {
		t.Fatal("expected error")
	}
}
