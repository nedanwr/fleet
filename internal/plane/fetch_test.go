package plane

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nedanwr/fleet/internal/release"
	"github.com/nedanwr/fleet/internal/release/fetch"
	"github.com/nedanwr/fleet/internal/version"
)

// fakeReleases serves releases from dir/<version>/ and lists every one of
// them, as GitHub does, unless offline is set.
type fakeReleases struct {
	t       *testing.T
	dir     string
	key     ed25519.PrivateKey
	offline atomic.Bool
	lists   atomic.Int32
	// perPage, if set, splits the list into pages linked as GitHub does;
	// pages past the first fail while laterDown is set.
	perPage   int
	laterDown atomic.Bool
}

// newFakeReleases points the fetch package at a fake GitHub and makes this
// a release build of version plane with the fake's release key.
func newFakeReleases(t *testing.T, plane string) *fakeReleases {
	t.Helper()
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	f := &fakeReleases{t: t, dir: t.TempDir(), key: key}
	mux := http.NewServeMux()
	mux.Handle("/dl/", http.StripPrefix("/dl/", http.FileServer(http.Dir(f.dir))))
	var srv *httptest.Server
	mux.HandleFunc("/releases", func(w http.ResponseWriter, r *http.Request) {
		f.lists.Add(1)
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if f.offline.Load() || (page > 1 && f.laterDown.Load()) {
			http.Error(w, "offline", http.StatusServiceUnavailable)
			return
		}
		type asset struct {
			Name string `json:"name"`
		}
		var list []map[string]any
		entries, _ := os.ReadDir(f.dir)
		for _, e := range entries {
			var assets []asset
			files, _ := os.ReadDir(filepath.Join(f.dir, e.Name()))
			for _, a := range files {
				assets = append(assets, asset{a.Name()})
			}
			list = append(list, map[string]any{"tag_name": e.Name(), "assets": assets})
		}
		slices.Reverse(list) // newest first
		if f.perPage > 0 {
			page = max(page, 1)
			lo, hi := min((page-1)*f.perPage, len(list)), min(page*f.perPage, len(list))
			if hi < len(list) {
				w.Header().Set("Link", fmt.Sprintf(`<%s/releases?page=%d>; rel="next"`, srv.URL, page+1))
			}
			list = list[lo:hi]
		}
		json.NewEncoder(w).Encode(list)
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	base, api, v, k := fetch.DownloadBase, fetch.ReleasesAPI, version.Version, release.PublicKey
	t.Cleanup(func() { fetch.DownloadBase, fetch.ReleasesAPI, version.Version, release.PublicKey = base, api, v, k })
	fetch.DownloadBase, fetch.ReleasesAPI = srv.URL+"/dl/", srv.URL+"/releases"
	version.Version, release.PublicKey = plane, base64.StdEncoding.EncodeToString(pub)
	return f
}

// publish writes release v with linux/arm64 binaries of cmds, signed with
// compat (nil for a manifest from before compat).
func (f *fakeReleases) publish(v string, compat *release.Compat, cmds ...string) {
	dir := filepath.Join(f.dir, v)
	os.MkdirAll(dir, 0o755)
	var names []string
	for _, c := range cmds {
		n := release.AssetName(c, "linux", "arm64")
		os.WriteFile(filepath.Join(dir, n), []byte(c+" "+v), 0o755)
		names = append(names, n)
	}
	manifest, _, err := release.Build(dir, v, names, compat)
	if err != nil {
		f.t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, release.ManifestName), manifest, 0o644)
	os.WriteFile(filepath.Join(dir, release.SigName), release.Sign(f.key, manifest), 0o644)
}

func compatFrom(minPlane string) *release.Compat {
	return &release.Compat{Proto: [2]uint16{1, 1}, MinPlane: minPlane}
}

func TestNodeTarget(t *testing.T) {
	f := newFakeReleases(t, "v0.2.0")
	f.publish("v0.2.0", compatFrom("v0.2.0"), "fleet-node", "fleet-plane")
	f.publish("v0.2.1", compatFrom("v0.2.0"), "fleet-node")  // a node fix for v0.2.0 planes
	f.publish("v0.2.2", compatFrom("v0.2.2"), "fleet-plane") // plane-only
	f.publish("v0.3.0", compatFrom("v0.3.0"), "fleet-node")  // needs a newer plane
	ctx := context.Background()
	p, _ := newTestPlane(t, Config{Binaries: Binaries{Cache: filepath.Join(t.TempDir(), "bin")}})

	// Nothing known yet: the plane's own release, as before.
	if v, _ := p.nodeTarget(ctx, "linux", "arm64", lookupCached); v != "v0.2.0" {
		t.Errorf("before any lookup: %q", v)
	}
	if v, err := p.nodeTarget(ctx, "linux", "arm64", lookupNetwork); err != nil || v != "v0.2.1" {
		t.Errorf("newest compatible: %q, %v", v, err)
	}
	if p.UpdateTarget("linux", "arm64") != "v0.2.1" || p.UpdateTarget("darwin", "arm64") != "v0.2.0" {
		t.Errorf("targets: linux %q darwin %q", p.UpdateTarget("linux", "arm64"), p.UpdateTarget("darwin", "arm64"))
	}
	// A node-only release flags nodes; nodes on it, or newer, are not.
	for sw, want := range map[string]bool{"v0.2.0": true, "v0.1.0": true, "v0.2.1": false, "v0.3.0": false, "": false} {
		if got := p.UpdateAvailable("linux", "arm64", sw); got != want {
			t.Errorf("UpdateAvailable(%s) = %v", sw, got)
		}
	}
	// Cached for a while: GitHub is asked once.
	p.nodeTarget(ctx, "linux", "arm64", lookupNetwork)
	if n := f.lists.Load(); n != 1 {
		t.Errorf("listed releases %d times", n)
	}

	// The binary handed out comes from that release, into its own cache
	// directory.
	nb, target, err := p.nodeBinary(ctx, "linux", "arm64")
	if err != nil || nb.Version != "v0.2.1" || target != "v0.2.1" ||
		filepath.Dir(nb.Path) != filepath.Join(p.binaries.Cache, "v0.2.1") || len(nb.ManifestSig) == 0 {
		t.Fatalf("node binary: %+v, %q, %v", nb, target, err)
	}

	// Offline: what was found stands, even after a restart (the cache).
	f.offline.Store(true)
	if v, err := p.nodeTarget(ctx, "linux", "arm64", lookupRefresh); v != "v0.2.1" || err == nil {
		t.Errorf("offline: %q, %v", v, err)
	}
	p2, _ := newTestPlane(t, Config{Binaries: p.binaries})
	if v, _ := p2.nodeTarget(ctx, "linux", "arm64", lookupNetwork); v != "v0.2.1" {
		t.Errorf("offline after a restart: %q", v)
	}
	p3, _ := newTestPlane(t, Config{Binaries: Binaries{Cache: filepath.Join(t.TempDir(), "bin")}})
	if v, _ := p3.nodeTarget(ctx, "linux", "arm64", lookupNetwork); v != "v0.2.0" {
		t.Errorf("offline with nothing cached: %q", v)
	}
	// The release list is down but downloads work: the plane's own.
	if nb, _, err := p3.nodeBinary(ctx, "linux", "arm64"); err != nil || nb.Version != "v0.2.0" {
		t.Errorf("list down, nothing cached: %+v, %v", nb, err)
	}
	f.offline.Store(false)

	// Pinned.
	p.nodeRelease = NodeReleaseOwn
	if v, _ := p.nodeTarget(ctx, "linux", "arm64", lookupNetwork); v != "v0.2.0" {
		t.Errorf("own: %q", v)
	}
	p.nodeRelease = "v0.3.0"
	if v, _ := p.nodeTarget(ctx, "linux", "arm64", lookupNetwork); v != "v0.3.0" {
		t.Errorf("pinned: %q", v)
	}
	// A pinned release without a binary for the platform fails rather than
	// handing out another release's.
	p.nodeRelease = "v0.2.2"
	if nb, target, err := p.nodeBinary(ctx, "linux", "arm64"); err == nil || target != "v0.2.2" {
		t.Errorf("pinned, no binary: %+v, %q, %v", nb, target, err)
	}
	p.nodeRelease = ""

	// A plane-only release of the plane: its nodes still get v0.2.1, and
	// nodes on it are not flagged.
	version.Version = "v0.2.2"
	pp, _ := newTestPlane(t, Config{Binaries: Binaries{Cache: filepath.Join(t.TempDir(), "bin")}})
	st := pp.nodeReleaseStatus(ctx, true)
	if st.Policy != "latest" || st.Targets["linux/arm64"] != "v0.2.1" || st.Error != "" {
		t.Errorf("plane-only plane: %+v", st)
	}
	if pp.UpdateAvailable("linux", "arm64", "v0.2.1") || !pp.UpdateAvailable("linux", "arm64", "v0.2.0") {
		t.Error("plane-only plane flags the wrong nodes")
	}

	// --node-binaries: those, compared with the plane's version.
	pb, _ := newTestPlane(t, Config{Binaries: Binaries{Dirs: []string{t.TempDir()}}})
	if pb.UpdateTarget("linux", "arm64") != "v0.2.2" || pb.nodeReleaseStatus(ctx, false).Policy != "binaries" {
		t.Error("--node-binaries")
	}
	// A binary in --node-binaries for one platform does not stop the
	// --node-release policy for the others.
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "fleet-node_linux_arm64"), []byte("node"), 0o755)
	pd, _ := newTestPlane(t, Config{Binaries: Binaries{Dirs: []string{dir}}, NodeRelease: "v0.2.1"})
	if pd.UpdateTarget("linux", "arm64") != "v0.2.2" || pd.UpdateTarget("darwin", "arm64") != "v0.2.1" {
		t.Errorf("--node-binaries with a pin: linux %q darwin %q", pd.UpdateTarget("linux", "arm64"), pd.UpdateTarget("darwin", "arm64"))
	}
}

func TestNodeTargetCompat(t *testing.T) {
	f := newFakeReleases(t, "v0.2.0")
	f.publish("v0.2.0", nil, "fleet-node", "fleet-plane")
	f.publish("v0.2.1", nil, "fleet-node")                                                         // no compat: its own plane only
	f.publish("v0.2.2", &release.Compat{Proto: [2]uint16{2, 3}, MinPlane: "v0.1.0"}, "fleet-node") // another protocol
	f.publish("v0.2.3", compatFrom("v0.2.1"), "fleet-node")                                        // needs a newer plane
	p, _ := newTestPlane(t, Config{Binaries: Binaries{Cache: filepath.Join(t.TempDir(), "bin")}})
	if v, _ := p.nodeTarget(context.Background(), "linux", "arm64", lookupNetwork); v != "v0.2.0" {
		t.Errorf("only incompatible node releases: %q", v)
	}
	// A development build resolves nothing: local binaries only.
	version.Version = "dev"
	if v, _ := p.nodeTarget(context.Background(), "linux", "arm64", lookupNetwork); v != "" {
		t.Errorf("development build: %q", v)
	}
}

func TestFetchRelease(t *testing.T) {
	f := newFakeReleases(t, "v0.3.0")
	f.publish("v0.3.0", compatFrom("v0.3.0"), "fleet-node")
	f.publish("v0.4.0", compatFrom("v0.4.0"), "fleet-plane")
	ctx := context.Background()
	b := Binaries{Cache: filepath.Join(t.TempDir(), "bin")}
	if err := b.fetchRelease(ctx, "v0.3.0", "linux", "arm64"); err != nil {
		t.Fatal(err)
	}
	if nb := b.cached("v0.3.0", "linux", "arm64"); nb == nil || !strings.HasPrefix(nb.Path, b.cacheDir("v0.3.0")) {
		t.Fatalf("cached binary: %+v", nb)
	}
	if err := b.fetchRelease(ctx, "v0.4.0", "linux", "arm64"); err == nil || !strings.Contains(err.Error(), "no fleet-node") {
		t.Errorf("fetched a node from a plane-only release: %v", err)
	}

	// Signed by another key: nothing is kept.
	other, _, _ := ed25519.GenerateKey(rand.Reader)
	release.PublicKey = base64.StdEncoding.EncodeToString(other)
	b2 := Binaries{Cache: filepath.Join(t.TempDir(), "bin")}
	if err := b2.fetchRelease(ctx, "v0.3.0", "linux", "arm64"); err == nil {
		t.Fatal("fetched a release signed by another key")
	}
	if b2.cached("v0.3.0", "linux", "arm64") != nil {
		t.Fatal("kept an unverified binary")
	}
	// A development build fetches nothing.
	release.PublicKey = ""
	if err := b2.fetchRelease(ctx, "v0.3.0", "linux", "arm64"); err != errNoFetch {
		t.Fatalf("development build fetched: %v", err)
	}
}

// The cache's top directory as planes before per-version directories left
// it: another release's binaries there are not handed out.
func TestLegacyCache(t *testing.T) {
	newFakeReleases(t, "v0.4.0")
	cache := filepath.Join(t.TempDir(), "bin")
	os.MkdirAll(cache, 0o755)
	asset := release.AssetName("fleet-node", "linux", "arm64")
	os.WriteFile(filepath.Join(cache, asset), []byte("old node"), 0o755)
	manifest, _, _ := release.Build(cache, "v0.3.0", []string{asset}, nil)
	os.WriteFile(filepath.Join(cache, release.ManifestName), manifest, 0o644)
	b := Binaries{Defaults: []string{cache}, Cache: cache}
	if _, err := b.Find("linux", "arm64"); err == nil {
		t.Fatal("found the previous release's cached binary")
	}
	version.Version = "v0.3.0"
	if _, err := b.Find("linux", "arm64"); err != nil {
		t.Fatalf("the plane's own release in the old cache: %v", err)
	}
}

func TestDownloadVerified(t *testing.T) {
	f := newFakeReleases(t, "v0.2.0")
	f.publish("v0.2.0", compatFrom("v0.2.0"), "fleet-node", "fleet-plane")
	f.publish("v0.2.1", compatFrom("v0.2.0"), "fleet-node")
	p, _ := newTestPlane(t, Config{Binaries: Binaries{Cache: filepath.Join(t.TempDir(), "bin")}})
	do := func(p *Plane, method string) *http.Response {
		req := httptest.NewRequest(method, DownloadPath+"linux/arm64", nil)
		w := httptest.NewRecorder()
		p.Handler().ServeHTTP(w, req)
		return w.Result()
	}
	served := func(what string) {
		t.Helper()
		res := do(p, http.MethodGet)
		body, _ := io.ReadAll(res.Body)
		if res.StatusCode != http.StatusOK || string(body) != "fleet-node v0.2.1" {
			t.Fatalf("%s: %d %q %s", what, res.StatusCode, body, res.Header.Get("Location"))
		}
	}
	// Only the plane's own, older release cached: the selected one is
	// fetched, verified and served, never redirected to.
	if err := p.binaries.fetchRelease(context.Background(), "v0.2.0", "linux", "arm64"); err != nil {
		t.Fatal(err)
	}
	served("fetched")
	// Cached: served from the plane without fetching again.
	f.offline.Store(true)
	os.RemoveAll(filepath.Join(f.dir, "v0.2.1"))
	served("cached")
	if res := do(p, http.MethodHead); res.StatusCode != http.StatusOK {
		t.Fatalf("cached HEAD: %d", res.StatusCode)
	}
	// Swapped for other bytes of the same size and modification time,
	// which the remembered verification cannot tell apart: not served.
	bin := filepath.Join(p.binaries.cacheDir("v0.2.1"), release.AssetName("fleet-node", "linux", "arm64"))
	fi, err := os.Stat(bin)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(bin, []byte("fleet-node v6.6.6"), 0o755)
	os.Chtimes(bin, fi.ModTime(), fi.ModTime())
	res := do(p, http.MethodGet)
	if body, _ := io.ReadAll(res.Body); res.StatusCode == http.StatusOK || strings.Contains(string(body), "v6.6.6") {
		t.Fatalf("swapped binary: %d %q", res.StatusCode, body)
	}
	os.WriteFile(bin, []byte("fleet-node v0.2.1"), 0o755)
	os.Chtimes(bin, fi.ModTime(), fi.ModTime())
	served("restored")

	// A development build cannot verify a pinned release: it serves none
	// rather than send the installer to GitHub.
	version.Version, release.PublicKey = "dev", ""
	pd, _ := newTestPlane(t, Config{Binaries: Binaries{Cache: filepath.Join(t.TempDir(), "bin")}, NodeRelease: "v0.2.0"})
	if res := do(pd, http.MethodGet); res.StatusCode != http.StatusNotFound || res.Header.Get("Location") != "" {
		t.Fatalf("unverifiable pin: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
}

func TestUpdateAvailable(t *testing.T) {
	for _, c := range []struct {
		sw, target string
		want       bool
	}{
		{"v0.1.0", "v0.2.0", true},
		{"v0.2.0", "v0.2.0", false},
		{"v0.3.0", "v0.2.0", false}, // newer than the target
		{"", "v0.2.0", false},
		{"dev", "v0.2.0", true},
		{"v0.2.0", "dev", true},
		{"dev", "dev", false},
	} {
		if got := updateAvailable(c.sw, c.target); got != c.want {
			t.Errorf("updateAvailable(%q, %q) = %v", c.sw, c.target, got)
		}
	}
	for _, s := range []string{"", "latest", "own", "v0.2.1", "v1.0.0-beta.1"} {
		if CheckNodeRelease(s) != nil {
			t.Errorf("CheckNodeRelease(%q) refused", s)
		}
	}
	for _, s := range []string{"newest", "0.2.1", "v0.2"} {
		if CheckNodeRelease(s) == nil {
			t.Errorf("CheckNodeRelease(%q) accepted", s)
		}
	}
}

// A local copy is release v's only once the built-in key verifies its
// signature; a development build has no key, so signature bytes are not
// enough.
func TestLocalReleaseVerifies(t *testing.T) {
	defer func(k string) { release.PublicKey = k }(release.PublicKey)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	dir := t.TempDir()
	asset := release.AssetName("fleet-node", "linux", "arm64")
	os.WriteFile(filepath.Join(dir, asset), []byte("node"), 0o755)
	manifest, _, err := release.Build(dir, "v0.3.0", []string{asset}, nil)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, release.ManifestName), manifest, 0o644)
	os.WriteFile(filepath.Join(dir, release.SigName), release.Sign(priv, manifest), 0o644)
	b := Binaries{Defaults: []string{dir}}

	release.PublicKey = ""
	if nb := b.localRelease("v0.3.0", "linux", "arm64"); nb != nil {
		t.Fatal("development build trusted an unverified signature")
	}
	other, _, _ := ed25519.GenerateKey(rand.Reader)
	release.PublicKey = base64.StdEncoding.EncodeToString(other)
	if nb := b.localRelease("v0.3.0", "linux", "arm64"); nb != nil {
		t.Fatal("trusted a signature by another key")
	}
	release.PublicKey = base64.StdEncoding.EncodeToString(pub)
	if nb := b.localRelease("v0.3.0", "linux", "arm64"); nb == nil || nb.Version != "v0.3.0" {
		t.Fatalf("verified copy: %+v", nb)
	}
}

// A cached release, served to installers and copied to nodes, needs the
// built-in release key to verify it, like a local one.
func TestCachedVerifies(t *testing.T) {
	defer func(k string) { release.PublicKey = k }(release.PublicKey)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	cache := filepath.Join(t.TempDir(), "bin")
	dir := filepath.Join(cache, "v0.3.0")
	os.MkdirAll(dir, 0o755)
	asset := release.AssetName("fleet-node", "linux", "arm64")
	os.WriteFile(filepath.Join(dir, asset), []byte("node"), 0o755)
	manifest, _, err := release.Build(dir, "v0.3.0", []string{asset}, nil)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, release.ManifestName), manifest, 0o644)
	os.WriteFile(filepath.Join(dir, release.SigName), release.Sign(priv, manifest), 0o644)
	p, _ := newTestPlane(t, Config{Binaries: Binaries{Cache: cache}})

	release.PublicKey = ""
	if nb := p.binaries.cached("v0.3.0", "linux", "arm64"); nb != nil {
		t.Fatal("development build trusted an unverified cached release")
	}
	if _, _, ok := p.releasePath("v0.3.0", "linux", "arm64"); ok {
		t.Fatal("development build served an unverified cached release")
	}
	release.PublicKey = base64.StdEncoding.EncodeToString(pub)
	if nb := p.binaries.cached("v0.3.0", "linux", "arm64"); nb == nil || nb.Version != "v0.3.0" {
		t.Fatalf("verified cached release: %+v", nb)
	}
	if _, _, ok := p.releasePath("v0.3.0", "linux", "arm64"); !ok {
		t.Fatal("verified cached release not served")
	}
}

// A local binary's cached version follows its release files: adding a
// manifest and signature beside an unchanged binary is noticed.
func TestLocalVersionSidecars(t *testing.T) {
	defer func(k string) { release.PublicKey = k }(release.PublicKey)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	release.PublicKey = base64.StdEncoding.EncodeToString(pub)
	dir := t.TempDir()
	asset := release.AssetName("fleet-node", "linux", "arm64")
	path := filepath.Join(dir, asset)
	os.WriteFile(path, []byte("node"), 0o755)
	b := Binaries{Dirs: []string{dir}}
	var r nodeResolver
	if v := r.localVersion(b, path, "linux", "arm64"); v != "" {
		t.Fatalf("unsigned: %q", v)
	}
	manifest, _, err := release.Build(dir, "v0.2.1", []string{asset}, nil)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, release.ManifestName), manifest, 0o644)
	os.WriteFile(filepath.Join(dir, release.SigName), release.Sign(priv, manifest), 0o644)
	if v := r.localVersion(b, path, "linux", "arm64"); v != "v0.2.1" {
		t.Errorf("signed later: %q", v)
	}
	os.Remove(filepath.Join(dir, release.SigName))
	if v := r.localVersion(b, path, "linux", "arm64"); v != "" {
		t.Errorf("signature removed: %q", v)
	}
}

// A pin uses the same tag grammar as release.Compare, hyphens in the
// pre-release included, and is fetched and cached like any release.
func TestNodeReleaseTagGrammar(t *testing.T) {
	const tag = "v0.2.3-rc-hotfix.1"
	f := newFakeReleases(t, "v0.2.0")
	f.publish(tag, compatFrom("v0.2.0"), "fleet-node")
	if err := CheckNodeRelease(tag); err != nil {
		t.Fatal(err)
	}
	p, _ := newTestPlane(t, Config{Binaries: Binaries{Cache: filepath.Join(t.TempDir(), "bin")}, NodeRelease: tag})
	nb, target, err := p.nodeBinary(context.Background(), "linux", "arm64")
	if err != nil || target != tag || nb.Version != tag {
		t.Fatalf("pinned %s: %+v, %q, %v", tag, nb, target, err)
	}
	nb.Release()
	for _, bad := range []string{"v0.2.3-1-gabcdef0", "v01.2.3", "v0.2.3-dirty"} {
		if isReleaseTag(bad) || CheckNodeRelease(bad) == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

// A lookup whose caller went away records nothing, so the next one asks
// GitHub again rather than backing off.
func TestNodeTargetCanceled(t *testing.T) {
	f := newFakeReleases(t, "v0.2.0")
	f.publish("v0.2.0", compatFrom("v0.2.0"), "fleet-node", "fleet-plane")
	f.publish("v0.2.1", compatFrom("v0.2.0"), "fleet-node")
	p, _ := newTestPlane(t, Config{Binaries: Binaries{Cache: filepath.Join(t.TempDir(), "bin")}})
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	p.nodeTarget(canceled, "linux", "arm64", lookupRefresh)
	if !p.nodes.checkedAt.IsZero() || p.nodes.listErr != nil {
		t.Fatalf("canceled listing recorded: %v, %v", p.nodes.checkedAt, p.nodes.listErr)
	}
	// The list is read; the manifests are fetched with a canceled request.
	listPage = func(_ context.Context, url string) ([]fetch.Release, string, error) {
		return fetch.ReleasesPage(context.Background(), url)
	}
	t.Cleanup(func() { listPage = fetch.ReleasesPage })
	p.nodeTarget(canceled, "linux", "arm64", lookupNetwork)
	if p.nodes.listErr != nil || len(p.nodes.manifests) != 0 {
		t.Fatalf("canceled manifest fetches recorded: %v", p.nodes.manifests)
	}
	if v, err := p.nodeTarget(context.Background(), "linux", "arm64", lookupNetwork); err != nil || v != "v0.2.1" {
		t.Errorf("after a canceled lookup: %q, %v", v, err)
	}
}

// A release withdrawn from GitHub is no longer handed out once a lookup
// confirms it, even though it is still cached, nor after a failed one.
func TestNodeTargetWithdrawn(t *testing.T) {
	f := newFakeReleases(t, "v0.2.0")
	f.publish("v0.2.0", compatFrom("v0.2.0"), "fleet-plane") // no node to fall back on
	f.publish("v0.2.1", compatFrom("v0.2.0"), "fleet-node")
	ctx := context.Background()
	p, _ := newTestPlane(t, Config{Binaries: Binaries{Cache: filepath.Join(t.TempDir(), "bin")}})
	nb, target, err := p.nodeBinary(ctx, "linux", "arm64")
	if err != nil || target != "v0.2.1" {
		t.Fatalf("before: %+v, %q, %v", nb, target, err)
	}
	nb.Release()

	os.RemoveAll(filepath.Join(f.dir, "v0.2.1"))
	if v, err := p.nodeTarget(ctx, "linux", "arm64", lookupRefresh); err != nil || v != "v0.2.0" {
		t.Errorf("withdrawn: %q, %v", v, err)
	}
	f.offline.Store(true)
	if v, _ := p.nodeTarget(ctx, "linux", "arm64", lookupRefresh); v != "v0.2.0" {
		t.Errorf("withdrawn, then offline: %q", v)
	}

	// Nor after a restart on the same cache, offline: installers are not
	// handed the withdrawn binary still in it.
	p2, _ := newTestPlane(t, Config{Binaries: p.binaries})
	if v, _ := p2.nodeTarget(ctx, "linux", "arm64", lookupNetwork); v != "v0.2.0" {
		t.Errorf("withdrawn, restarted offline: %q", v)
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", DownloadPath+"linux/arm64", nil)
	req.SetPathValue("os", "linux")
	req.SetPathValue("arch", "arm64")
	p2.handleDownload(w, req)
	if w.Code == http.StatusOK {
		t.Errorf("withdrawn, restarted offline: served %q", w.Body.String())
	}

	// Published again: handed out, and cached for restarts, once more.
	f.offline.Store(false)
	f.publish("v0.2.1", compatFrom("v0.2.0"), "fleet-node")
	if v, _ := p2.nodeTarget(ctx, "linux", "arm64", lookupRefresh); v != "v0.2.1" {
		t.Errorf("republished: %q", v)
	}
	f.offline.Store(true)
	p3, _ := newTestPlane(t, Config{Binaries: p.binaries})
	if v, _ := p3.nodeTarget(ctx, "linux", "arm64", lookupNetwork); v != "v0.2.1" {
		t.Errorf("republished, restarted offline: %q", v)
	}
}

// A compatible node release past the first page of the list is found; a
// page that cannot be read keeps what was found before rather than
// counting the release withdrawn.
func TestNodeTargetPaged(t *testing.T) {
	f := newFakeReleases(t, "v0.3.0")
	f.perPage = 1
	f.publish("v0.2.9", compatFrom("v0.2.0"), "fleet-node")
	f.publish("v0.3.0", compatFrom("v0.3.0"), "fleet-plane") // no node of its own
	f.publish("v0.3.1", compatFrom("v0.3.1"), "fleet-plane")
	ctx := context.Background()
	p, _ := newTestPlane(t, Config{Binaries: Binaries{Cache: filepath.Join(t.TempDir(), "bin")}})
	if v, err := p.nodeTarget(ctx, "linux", "arm64", lookupNetwork); err != nil || v != "v0.2.9" {
		t.Fatalf("on the third page: %q, %v", v, err)
	}
	f.laterDown.Store(true)
	if v, err := p.nodeTarget(ctx, "linux", "arm64", lookupRefresh); err == nil || v != "v0.2.9" {
		t.Errorf("later pages down: %q, %v", v, err)
	}
}

// A shared lookup whose caller went away without a result is taken over
// by a waiter, which gets one; a waiter whose own caller goes away stops
// waiting.
func TestShareAbandoned(t *testing.T) {
	var r nodeResolver
	started, giveUp := make(chan struct{}), make(chan struct{})
	leader := make(chan bool)
	go func() {
		leader <- r.share(context.Background(), "k", func() bool {
			close(started)
			<-giveUp
			return false
		})
	}()
	<-started

	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if r.share(gone, "k", func() bool { t.Error("canceled waiter ran"); return true }) {
		t.Error("canceled waiter got a result")
	}

	var runs atomic.Int32
	results := make(chan bool, 2)
	for range 2 {
		go func() {
			results <- r.share(context.Background(), "k", func() bool { runs.Add(1); return true })
		}()
	}
	time.Sleep(20 * time.Millisecond) // let both wait on the leader
	close(giveUp)
	if <-leader {
		t.Error("abandoned call reported a result")
	}
	for range 2 {
		if !<-results {
			t.Error("waiter left without a result")
		}
	}
	if n := runs.Load(); n < 1 || n > 2 {
		t.Errorf("retried %d times", n)
	}
}

// Pruning leaves a cached release alone while a caller holds it.
func TestPruneKeepsHeld(t *testing.T) {
	newFakeReleases(t, "v0.2.0")
	p, _ := newTestPlane(t, Config{Binaries: Binaries{Cache: filepath.Join(t.TempDir(), "bin")}})
	old := p.binaries.cacheDir("v0.1.0")
	os.MkdirAll(old, 0o755)

	done := p.nodes.hold("v0.1.0")
	p.pruneNodeCache("v0.2.1")
	if _, err := os.Stat(old); err != nil {
		t.Fatalf("pruned a held release: %v", err)
	}
	done()
	done() // a second call is harmless
	p.pruneNodeCache("v0.2.1")
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("kept a released release: %v", err)
	}
}
