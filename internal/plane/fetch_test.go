package plane

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nedanwr/fleet/internal/release"
	"github.com/nedanwr/fleet/internal/release/fetch"
	"github.com/nedanwr/fleet/internal/version"
)

func TestFetchRelease(t *testing.T) {
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	defer func(k, v, b string) { release.PublicKey, version.Version, fetch.DownloadBase = k, v, b }(release.PublicKey, version.Version, fetch.DownloadBase)

	assets := t.TempDir()
	asset := release.AssetName("fleet-node", "linux", "arm64")
	os.WriteFile(filepath.Join(assets, asset), []byte("released node"), 0o755)
	manifest, _, _ := release.Build(assets, "v0.3.0", []string{asset})
	os.WriteFile(filepath.Join(assets, release.ManifestName), manifest, 0o644)
	os.WriteFile(filepath.Join(assets, release.SigName), release.Sign(key, manifest), 0o644)
	srv := httptest.NewServer(http.StripPrefix("/v0.3.0", http.FileServer(http.Dir(assets))))
	defer srv.Close()
	fetch.DownloadBase = srv.URL + "/"

	b := Binaries{Cache: filepath.Join(t.TempDir(), "bin")}
	ctx := context.Background()
	if err := b.fetchRelease(ctx, "linux", "arm64"); err != errNoFetch {
		t.Fatalf("dev build fetched: %v", err)
	}
	version.Version = "v0.3.0"
	release.PublicKey = base64.StdEncoding.EncodeToString(pub)
	if err := b.fetchRelease(ctx, "linux", "arm64"); err != nil {
		t.Fatal(err)
	}
	nb, err := b.Binary("linux", "arm64")
	if err != nil || nb.Version != "v0.3.0" || !strings.HasPrefix(nb.Path, b.Cache) {
		t.Fatalf("cached binary: %+v, %v", nb, err)
	}

	// Once the plane runs a newer release, the cached binaries of the old
	// one are not handed out.
	version.Version = "v0.4.0"
	if _, err := b.Find("linux", "arm64"); err == nil {
		t.Fatal("found the previous release's cached binary")
	}
	version.Version = "v0.3.0"

	// Signed by another key: nothing is kept.
	other, _, _ := ed25519.GenerateKey(rand.Reader)
	release.PublicKey = base64.StdEncoding.EncodeToString(other)
	b2 := Binaries{Cache: filepath.Join(t.TempDir(), "bin")}
	if err := b2.fetchRelease(ctx, "linux", "arm64"); err == nil {
		t.Fatal("fetched a release signed by another key")
	}
	if _, err := b2.Find("linux", "arm64"); err == nil {
		t.Fatal("kept an unverified binary")
	}
}
