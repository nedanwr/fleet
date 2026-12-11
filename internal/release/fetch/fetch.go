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

// ghRelease is the part of a GitHub release Latest reads.
type ghRelease struct {
	Tag        string `json:"tag_name"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
}

// Latest returns the newest published release for a binary running
// current: the highest version, counting pre-releases only while current is
// one itself (or no full release exists yet).
func Latest(ctx context.Context, current string) (string, error) {
	res, err := get(ctx, ReleasesAPI)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var list []ghRelease
	if err := json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&list); err != nil {
		return "", fmt.Errorf("reading the release list: %w", err)
	}
	if v := pickLatest(list, current); v != "" {
		return v, nil
	}
	return "", errors.New("no published release found")
}

func pickLatest(list []ghRelease, current string) string {
	pre, ok := release.Prerelease(current)
	pre = pre || !ok
	best := func(includePre bool) string {
		v := ""
		for _, r := range list {
			isPre, ok := release.Prerelease(r.Tag)
			if r.Draft || !ok || (!includePre && (r.Prerelease || isPre)) {
				continue
			}
			if c, _ := release.Compare(r.Tag, v); v == "" || c > 0 {
				v = r.Tag
			}
		}
		return v
	}
	if v := best(pre); v != "" {
		return v
	}
	return best(true)
}
