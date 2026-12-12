package fetch

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/nedanwr/fleet/internal/release"
)

func pickLatest(list []Release, current string) string {
	if c := Candidates(list, current, ""); len(c) > 0 {
		return c[0]
	}
	return ""
}

func TestPickLatest(t *testing.T) {
	list := []Release{
		{Tag: "v0.3.0-beta.2", Prerelease: true},
		{Tag: "v0.4.0", Draft: true},
		{Tag: "v0.2.1"},
		{Tag: "v0.10.0-rc.1"}, // a pre-release by its tag alone
		{Tag: "nightly"},
		{Tag: "v0.2.0"},
	}
	for current, want := range map[string]string{
		"v0.2.0":        "v0.2.1",       // a full release is offered full releases
		"v0.2.0-beta.1": "v0.10.0-rc.1", // a pre-release is offered pre-releases too
		"dev":           "v0.10.0-rc.1", // so is a development build
		"v0.9.0":        "v0.2.1",       // the newest; deciding on a downgrade is the caller's
	} {
		if got := pickLatest(list, current); got != want {
			t.Errorf("pickLatest(%s) = %q, want %q", current, got, want)
		}
	}
	// Only pre-releases published: offered even to a full release.
	if got := pickLatest([]Release{{Tag: "v0.1.0-beta.1", Prerelease: true}}, "v0.0.9"); got != "v0.1.0-beta.1" {
		t.Errorf("pre-releases only: %q", got)
	}
	if got := pickLatest(nil, "v1.0.0"); got != "" {
		t.Errorf("no releases: %q", got)
	}
}

func TestLatestAndManifest(t *testing.T) {
	dir := t.TempDir()
	rel := filepath.Join(dir, "v0.2.0")
	os.MkdirAll(rel, 0o755)
	asset := release.AssetName("fleet-plane", "linux", "amd64")
	os.WriteFile(filepath.Join(rel, asset), []byte("plane"), 0o755)
	manifest, _, _ := release.Build(rel, "v0.2.0", []string{asset}, nil)
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	os.WriteFile(filepath.Join(rel, release.ManifestName), manifest, 0o644)
	os.WriteFile(filepath.Join(rel, release.SigName), release.Sign(key, manifest), 0o644)
	// A release whose manifest claims another version.
	os.MkdirAll(filepath.Join(dir, "v0.2.1"), 0o755)
	os.WriteFile(filepath.Join(dir, "v0.2.1", release.ManifestName), manifest, 0o644)
	os.WriteFile(filepath.Join(dir, "v0.2.1", release.SigName), release.Sign(key, manifest), 0o644)

	mux := http.NewServeMux()
	mux.Handle("/dl/", http.StripPrefix("/dl/", http.FileServer(http.Dir(dir))))
	mux.HandleFunc("/releases", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != "fleet-updater" {
			t.Errorf("User-Agent = %q", r.Header.Get("User-Agent"))
		}
		w.Write([]byte(`[{"tag_name":"v0.2.0"},{"tag_name":"v0.1.0"}]`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	defer func(a, b string) { DownloadBase, ReleasesAPI = a, b }(DownloadBase, ReleasesAPI)
	DownloadBase, ReleasesAPI = srv.URL+"/dl/", srv.URL+"/releases"
	ctx := context.Background()

	if v, err := Latest(ctx, "v0.1.0"); err != nil || v != "v0.2.0" {
		t.Fatalf("Latest = %q, %v", v, err)
	}
	m, _, _, err := FetchManifest(ctx, "v0.2.0", pub)
	if err != nil || m.Version != "v0.2.0" {
		t.Fatalf("FetchManifest: %v, %v", m, err)
	}
	other, _, _ := ed25519.GenerateKey(rand.Reader)
	if _, _, _, err := FetchManifest(ctx, "v0.2.0", other); err == nil {
		t.Error("accepted a manifest signed by another key")
	}
	if _, _, _, err := FetchManifest(ctx, "v0.2.1", pub); err == nil {
		t.Error("accepted another release's manifest")
	}
	if _, _, _, err := FetchManifest(ctx, "../v0.2.0", pub); err == nil {
		t.Error("accepted a version with a path in it")
	}
	if _, err := Download(ctx, "v0.2.0", asset, 2); err == nil {
		t.Error("Download ignored its size limit")
	}
}

func TestCandidatesAsset(t *testing.T) {
	node, plane := "fleet-node_linux_amd64", "fleet-plane_linux_amd64"
	list := []Release{
		{Tag: "v0.3.1", Assets: []string{node}},                          // node-only
		{Tag: "v0.3.0", Assets: []string{plane}},                         // plane-only
		{Tag: "v0.4.0-beta.1", Prerelease: true, Assets: []string{node}}, // a pre-release
		{Tag: "v0.2.0", Assets: []string{node, plane}},
	}
	for _, c := range []struct {
		current, asset string
		want           []string
	}{
		{"v0.2.0", plane, []string{"v0.3.0", "v0.2.0"}},
		{"v0.2.0", node, []string{"v0.3.1", "v0.2.0"}},
		{"v0.2.0-beta.1", node, []string{"v0.4.0-beta.1", "v0.3.1", "v0.2.0"}},
		{"v0.2.0", "", []string{"v0.3.1", "v0.3.0", "v0.2.0"}},
		{"v0.2.0", "fleet-node_windows_arm64.exe", nil},
	} {
		if got := Candidates(list, c.current, c.asset); !slices.Equal(got, c.want) {
			t.Errorf("Candidates(%s, %q) = %v, want %v", c.current, c.asset, got, c.want)
		}
	}
	// Only a pre-release has the asset: offered even to a full release.
	if got := Candidates(list[2:3], "v0.2.0", node); !slices.Equal(got, []string{"v0.4.0-beta.1"}) {
		t.Errorf("pre-release fallback: %v", got)
	}
}

func TestLatestWith(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`[
  {"tag_name": "v0.3.1", "prerelease": false, "assets": [{"name": "fleet-node_linux_amd64"}]},
  {"tag_name": "v0.3.0", "prerelease": false, "assets": [{"name": "fleet-plane_linux_amd64"}, {"name": "SHA256SUMS"}]}
]`))
	}))
	defer srv.Close()
	defer func(a string) { ReleasesAPI = a }(ReleasesAPI)
	ReleasesAPI = srv.URL
	ctx := context.Background()
	if v, err := LatestWith(ctx, "v0.2.0", "fleet-plane_linux_amd64"); err != nil || v != "v0.3.0" {
		t.Errorf("plane: %q, %v", v, err)
	}
	if v, err := Latest(ctx, "v0.2.0"); err != nil || v != "v0.3.1" {
		t.Errorf("any: %q, %v", v, err)
	}
	if _, err := LatestWith(ctx, "v0.2.0", "fleet-plane_darwin_arm64"); err == nil {
		t.Error("found a release without the asset")
	}
}

func TestLatestWithPages(t *testing.T) {
	plane := "fleet-plane_linux_amd64"
	pages := map[string]string{
		// Releases come newest-created first: a patch to an older line on
		// page 1 must not hide the higher release on page 2.
		"1": `[{"tag_name": "v0.3.2", "assets": [{"name": "fleet-node_linux_amd64"}]},
		       {"tag_name": "v0.2.1", "assets": [{"name": "fleet-plane_linux_amd64"}]},
		       {"tag_name": "v0.4.0-beta.1", "prerelease": true, "assets": [{"name": "fleet-plane_linux_amd64"}]}]`,
		"2": `[{"tag_name": "v0.3.0", "assets": [{"name": "fleet-plane_linux_amd64"}]}]`,
		"3": `[{"tag_name": "v0.3.1", "assets": [{"name": "fleet-node_linux_amd64"}]}]`,
		"4": `[{"tag_name": "v0.2.0", "assets": [{"name": "fleet-plane_linux_amd64"}]}]`,
	}
	var served []string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Query().Get("page")
		if p == "" {
			p = "1"
		}
		served = append(served, p)
		if next := map[string]string{"1": "2", "2": "3", "3": "4"}[p]; next != "" {
			w.Header().Set("Link", fmt.Sprintf(`<%s/?page=%s>; rel="next", <%s/?page=4>; rel="last"`, srv.URL, next, srv.URL))
		}
		w.Write([]byte(pages[p]))
	}))
	defer srv.Close()
	defer func(a string) { ReleasesAPI = a }(ReleasesAPI)
	ReleasesAPI = srv.URL + "/"
	ctx := context.Background()

	all := []string{"1", "2", "3", "4"}
	// A full release reads every page and picks v0.3.0 over the older
	// v0.2.1 patch and the pre-release on page 1.
	if v, err := LatestWith(ctx, "v0.2.0", plane); err != nil || v != "v0.3.0" {
		t.Errorf("full: %q, %v", v, err)
	}
	if !slices.Equal(served, all) {
		t.Errorf("full: read pages %v", served)
	}
	// A pre-release takes the highest release, pre-releases included.
	served = nil
	if v, err := LatestWith(ctx, "v0.2.0-beta.1", plane); err != nil || v != "v0.4.0-beta.1" {
		t.Errorf("pre: %q, %v", v, err)
	}
	if !slices.Equal(served, all) {
		t.Errorf("pre: read pages %v", served)
	}
	// No page has the asset: every page is read.
	served = nil
	if _, err := LatestWith(ctx, "v0.2.0", "fleet-plane_darwin_arm64"); err == nil {
		t.Error("found a release without the asset")
	}
	if !slices.Equal(served, all) {
		t.Errorf("missing: read pages %v", served)
	}
}

func TestNextLink(t *testing.T) {
	for h, want := range map[string]string{
		`<https://x/r?page=2>; rel="next", <https://x/r?page=5>; rel="last"`:  "https://x/r?page=2",
		`<https://x/r?page=1>; rel="prev", <https://x/r?page=1>; rel="first"`: "",
		``: "",
	} {
		if got := nextLink([]string{h}); got != want {
			t.Errorf("nextLink(%q) = %q, want %q", h, got, want)
		}
	}
}
