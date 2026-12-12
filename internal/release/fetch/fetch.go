// Package fetch downloads Fleet releases from GitHub: the release list,
// signed manifests and binaries. It is kept apart from package release,
// which the node supervisor links, so the supervisor carries no HTTP client.
package fetch

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/nedanwr/fleet/internal/release"
)

// Where Fleet's releases are published. Variables so tests can point them
// at a local server.
var (
	// DownloadBase + "<version>/<asset>" is a release asset's URL.
	DownloadBase = "https://github.com/nedanwr/fleet/releases/download/"
	// ReleasesAPI lists the repository's releases, newest first.
	ReleasesAPI = "https://api.github.com/repos/nedanwr/fleet/releases?per_page=30"
)

// client is used for every download. Requests carry a generic user agent
// and no details of the machine or its owner.
var client = &http.Client{Timeout: 10 * time.Minute}

func get(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "fleet-updater")
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, fmt.Errorf("GET %s: %s", url, res.Status)
	}
	return res, nil
}

// Download fetches a release file of at most limit bytes into memory.
func Download(ctx context.Context, version, name string, limit int64) ([]byte, error) {
	if err := release.ValidVersion(version); err != nil {
		return nil, err
	}
	url := DownloadBase + version + "/" + name
	res, err := get(ctx, url)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = fmt.Errorf("GET %s: larger than %d bytes", url, limit)
	}
	return data, err
}

// DownloadTo streams a release binary into w, at most release.MaxBinarySize
// bytes, and returns its hash. Check it against a verified manifest before
// trusting it.
func DownloadTo(ctx context.Context, version, name string, w io.Writer) (release.File, error) {
	if err := release.ValidVersion(version); err != nil {
		return release.File{}, err
	}
	url := DownloadBase + version + "/" + name
	res, err := get(ctx, url)
	if err != nil {
		return release.File{}, err
	}
	defer res.Body.Close()
	f, err := release.Hash(io.TeeReader(io.LimitReader(res.Body, release.MaxBinarySize+1), w))
	if err == nil && f.Size > release.MaxBinarySize {
		err = fmt.Errorf("GET %s: larger than %d bytes", url, release.MaxBinarySize)
	}
	return f, err
}

// FetchManifest downloads a release's manifest and signature and verifies
// them with key. With a nil key (a build without one) the manifest is only
// parsed: its hashes still catch a corrupt download, but nothing proves who
// made it, so callers must treat the result as unsigned.
func FetchManifest(ctx context.Context, version string, key ed25519.PublicKey) (m *release.Manifest, manifest, sig []byte, err error) {
	if manifest, err = Download(ctx, version, release.ManifestName, 64<<10); err != nil {
		return nil, nil, nil, err
	}
	if sig, err = Download(ctx, version, release.SigName, 1024); err != nil {
		return nil, nil, nil, err
	}
	if key != nil {
		m, err = release.Verify(key, manifest, sig)
	} else {
		m, err = release.Parse(manifest)
	}
	if err != nil {
		return nil, nil, nil, err
	}
	if m.Version != version {
		return nil, nil, nil, fmt.Errorf("release: the manifest of %s is for %s", version, m.Version)
	}
	return m, manifest, sig, nil
}

// Release is the part of a published GitHub release the updaters read.
type Release struct {
	Tag        string
	Draft      bool
	Prerelease bool
	// Assets are the names of the release's files.
	Assets []string
}

// HasAsset reports whether the release has a file called name.
func (r Release) HasAsset(name string) bool {
	return slices.Contains(r.Assets, name)
}

// ghRelease is a release as the GitHub API lists it.
type ghRelease struct {
	Tag        string `json:"tag_name"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
	Assets     []struct {
		Name string `json:"name"`
	} `json:"assets"`
}

// ReleasesPage reads one page of the release list, newest first, from url
// (ReleasesAPI for the first) and returns the URL of the next page, or ""
// if it is the last.
func ReleasesPage(ctx context.Context, url string) ([]Release, string, error) {
	return releasesPage(ctx, url)
}

// MaxReleasePages bounds the pages a search of the release list reads. The
// API allows an unauthenticated client 60 requests an hour, so a search
// must not spend them all.
const MaxReleasePages = 10

// releasesPage reads one page of the release list from url and returns the
// URL of the next page, if the API names one.
func releasesPage(ctx context.Context, url string) ([]Release, string, error) {
	res, err := get(ctx, url)
	if err != nil {
		return nil, "", err
	}
	defer res.Body.Close()
	var list []ghRelease
	if err := json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&list); err != nil {
		return nil, "", fmt.Errorf("reading the release list: %w", err)
	}
	out := make([]Release, len(list))
	for i, r := range list {
		out[i] = Release{Tag: r.Tag, Draft: r.Draft, Prerelease: r.Prerelease}
		for _, a := range r.Assets {
			out[i].Assets = append(out[i].Assets, a.Name)
		}
	}
	return out, nextLink(res.Header.Values("Link")), nil
}

// nextLink returns the rel="next" URL of a Link header, or "".
func nextLink(headers []string) string {
	for _, h := range headers {
		for link := range strings.SplitSeq(h, ",") {
			target, params, ok := strings.Cut(strings.TrimSpace(link), ";")
			target = strings.TrimSpace(target)
			if !ok || !strings.HasPrefix(target, "<") || !strings.HasSuffix(target, ">") {
				continue
			}
			for p := range strings.SplitSeq(params, ";") {
				if k, v, _ := strings.Cut(strings.TrimSpace(p), "="); k == "rel" && slices.Contains(strings.Fields(strings.Trim(v, `"`)), "next") {
					return target[1 : len(target)-1]
				}
			}
		}
	}
	return ""
}

// Latest returns the newest published release for a binary running
// current: the highest version, counting pre-releases only while current is
// one itself (or no full release exists yet).
func Latest(ctx context.Context, current string) (string, error) {
	return LatestWith(ctx, current, "")
}

// LatestPlane is LatestWith for this platform's fleet-plane binary, so a
// node-only release is never offered as a plane update.
func LatestPlane(ctx context.Context, current string) (string, error) {
	return LatestWith(ctx, current, release.AssetName("fleet-plane", runtime.GOOS, runtime.GOARCH))
}

// LatestWith is Latest among the releases that have the file asset (any
// release if asset is empty).
func LatestWith(ctx context.Context, current, asset string) (string, error) {
	// A run of releases without the asset (node-only releases, say) can
	// fill the first page, so read on until a release this binary would
	// settle for turns up.
	var list []Release
	url := ReleasesAPI
	for range MaxReleasePages {
		page, next, err := releasesPage(ctx, url)
		if err != nil {
			return "", err
		}
		list = append(list, page...)
		if next == "" || settled(list, current, asset) {
			break
		}
		url = next
	}
	if c := Candidates(list, current, asset); len(c) > 0 {
		return c[0], nil
	}
	if asset != "" {
		return "", fmt.Errorf("no published release has %s", asset)
	}
	return "", errors.New("no published release found")
}

// settled reports whether list already holds the release Candidates would
// pick for current: any candidate if current is a pre-release, otherwise a
// full release, since a later page could still hold one that outranks a
// pre-release fallback.
func settled(list []Release, current, asset string) bool {
	c := Candidates(list, current, asset)
	if len(c) == 0 {
		return false
	}
	if pre, ok := release.Prerelease(current); pre || !ok {
		return true
	}
	for _, r := range list {
		if isPre, _ := release.Prerelease(r.Tag); r.Tag == c[0] && !r.Prerelease && !isPre {
			return true
		}
	}
	return false
}

// Candidates returns the releases in list a binary running current may
// move to, newest first: published releases with the file asset (if not
// empty), counting pre-releases only while current is one itself (or none
// of them is a full release). Whether one is older than current is the
// caller's to decide.
func Candidates(list []Release, current, asset string) []string {
	pre, ok := release.Prerelease(current)
	pre = pre || !ok
	pick := func(includePre bool) []string {
		var out []string
		for _, r := range list {
			isPre, ok := release.Prerelease(r.Tag)
			if r.Draft || !ok || (!includePre && (r.Prerelease || isPre)) || (asset != "" && !r.HasAsset(asset)) {
				continue
			}
			if !slices.Contains(out, r.Tag) {
				out = append(out, r.Tag)
			}
		}
		slices.SortFunc(out, func(a, b string) int {
			c, _ := release.Compare(b, a)
			return c
		})
		return out
	}
	if out := pick(pre); len(out) > 0 {
		return out
	}
	return pick(true)
}
