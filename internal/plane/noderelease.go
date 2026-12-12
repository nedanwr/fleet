package plane

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/release"
	"github.com/nedanwr/fleet/internal/release/fetch"
	"github.com/nedanwr/fleet/internal/version"
)

// Which node release the plane hands out (serve's --node-release).
//
// Releases share one tag stream, but a release may carry only node
// binaries (a node fix that needs no plane update) or only the plane's. A
// release build of the plane therefore hands nodes the newest node release
// whose signed manifest says it works with this plane (its compat:
// min_plane and protocol range), not just its own release's node.
const (
	// NodeReleaseLatest: the newest compatible node release (the default).
	NodeReleaseLatest = "latest"
	// NodeReleaseOwn: the plane's own release's node, as before node
	// releases existed.
	NodeReleaseOwn = "own"
)

// CheckNodeRelease checks a --node-release value: latest, own or a release
// version (vX.Y.Z[-pre]) to pin.
func CheckNodeRelease(s string) error {
	switch s {
	case "", NodeReleaseLatest, NodeReleaseOwn:
		return nil
	}
	if !isReleaseTag(s) {
		return fmt.Errorf("--node-release %q: want latest, own or a release version like v0.2.1", s)
	}
	return nil
}

// Test hooks.
var (
	listReleases  = fetch.Releases
	fetchManifest = fetch.FetchManifest
)

// maxManifestFetches bounds the manifests one resolution downloads.
const maxManifestFetches = 10

// lookup says how far nodeTarget may go to resolve a release.
type lookup int

const (
	lookupCached  lookup = iota // nothing from the network
	lookupNetwork               // ask GitHub when what it knows is stale
	lookupRefresh               // ask GitHub now
)

// nodeResolver remembers the release list and verified manifests. Network
// calls run without mu, which only guards publishing and reading what they
// found, so lookupCached readers never wait on GitHub.
type nodeResolver struct {
	mu        sync.Mutex
	list      []fetch.Release
	listErr   error
	checkedAt time.Time
	manifests map[string]manifestEntry
	// resolved is the last release found for each platform (os/arch).
	resolved map[string]string
	// local remembers the versions of local node binaries, by path.
	local map[string]localBinary
	// inflight holds a channel, closed when done, for each network call
	// under way, so concurrent lookups share it.
	inflight map[string]chan struct{}

	// cacheMu guards inUse, which counts the callers using each cached
	// release, and is held while pruning so none is removed under them.
	cacheMu sync.Mutex
	inUse   map[string]int
}

// hold marks cached release v in use, so pruneNodeCache keeps it, until
// the returned func is called.
func (r *nodeResolver) hold(v string) func() {
	r.cacheMu.Lock()
	if r.inUse == nil {
		r.inUse = map[string]int{}
	}
	r.inUse[v]++
	r.cacheMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			r.cacheMu.Lock()
			if r.inUse[v]--; r.inUse[v] <= 0 {
				delete(r.inUse, v)
			}
			r.cacheMu.Unlock()
		})
	}
}

// localBinary is the version of a local node binary, valid while the
// binary and the release files beside it (see binaryAt) are unchanged.
type localBinary struct {
	files   [5]fileStamp
	version string
}

// fileStamp identifies a file's contents by size and modification time;
// the zero value means the file is missing.
type fileStamp struct {
	ok   bool
	size int64
	mod  int64 // UnixNano
}

func stampOf(path string) fileStamp {
	fi, err := os.Stat(path)
	if err != nil {
		return fileStamp{}
	}
	return fileStamp{ok: true, size: fi.Size(), mod: fi.ModTime().UnixNano()}
}

// localStamps stamps the node binary at path and the release manifests and
// signatures binaryAt may read for it; ok is false if the binary is missing.
func localStamps(path string) (s [5]fileStamp, ok bool) {
	s[0] = stampOf(path)
	i := 1
	for _, dir := range []string{filepath.Dir(path), filepath.Dir(filepath.Dir(path))} {
		s[i] = stampOf(filepath.Join(dir, release.ManifestName))
		s[i+1] = stampOf(filepath.Join(dir, release.SigName))
		i += 2
	}
	return s, s[0].ok
}

type manifestEntry struct {
	m   *release.Manifest
	err error
	at  time.Time
}

// share runs fn, which publishes its result under r.mu, unless a call for
// key is already under way; then it waits for that one (or ctx) instead.
// r.mu must not be held.
func (r *nodeResolver) share(ctx context.Context, key string, fn func()) {
	r.mu.Lock()
	if ch, ok := r.inflight[key]; ok {
		r.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
		}
		return
	}
	if r.inflight == nil {
		r.inflight = map[string]chan struct{}{}
	}
	ch := make(chan struct{})
	r.inflight[key] = ch
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.inflight, key)
		r.mu.Unlock()
		close(ch)
	}()
	fn()
}

// nodeTarget returns the release whose node binary the plane hands out for
// goos/goarch, or "" if it hands out local binaries only (a development
// build). With --node-release latest that is the newest release with a node
// binary for the platform whose verified manifest accepts this plane; if
// GitHub cannot be asked, the one found last, or the newest such release in
// the cache, or else the plane's own. err is why the release list could not
// be read, if it could not.
func (p *Plane) nodeTarget(ctx context.Context, goos, goarch string, l lookup) (string, error) {
	own := version.Version
	ownRel := isReleaseTag(own)
	switch p.nodeRelease {
	case NodeReleaseOwn:
		if ownRel {
			return own, nil
		}
		return "", nil
	case "", NodeReleaseLatest:
	default:
		return p.nodeRelease, nil
	}
	key, _ := release.Key()
	if key == nil || !ownRel {
		if ownRel {
			return own, nil
		}
		return "", nil
	}

	r := &p.nodes
	now := p.now()
	r.mu.Lock()
	ttl := latestTTL
	if r.listErr != nil {
		ttl = latestErrorTTL
	}
	stale := r.checkedAt.IsZero() || now.Sub(r.checkedAt) > ttl
	r.mu.Unlock()
	if l == lookupRefresh || (l == lookupNetwork && stale) {
		r.share(ctx, "list", func() {
			lctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			list, err := listReleases(lctx)
			cancel()
			if err != nil && ctx.Err() != nil {
				// The caller went away: that says nothing about GitHub,
				// so what the plane knew stands.
				return
			}
			if err != nil {
				p.log.Warn("listing node releases", "err", err)
			}
			r.mu.Lock()
			r.checkedAt, r.listErr = now, err
			if err == nil {
				r.list = list
			}
			r.mu.Unlock()
		})
	}

	r.mu.Lock()
	list, listErr := r.list, r.listErr
	if r.resolved == nil {
		r.resolved = map[string]string{}
		r.manifests = map[string]manifestEntry{}
	}
	r.mu.Unlock()
	platform := goos + "/" + goarch
	asset := release.AssetName("fleet-node", goos, goarch)
	resolve := func(v string) (string, error) {
		r.mu.Lock()
		r.resolved[platform] = v
		r.mu.Unlock()
		return v, listErr
	}
	// confirmed is set when a good release list was read and every
	// candidate's manifest checked out without finding one to hand out:
	// then no published release fits, and one found before was withdrawn.
	confirmed := false
	if list != nil {
		confirmed = listErr == nil
		fetched := 0
	candidates:
		for _, v := range fetch.Candidates(list, own, asset) {
			r.mu.Lock()
			e, ok := r.manifests[v]
			r.mu.Unlock()
			switch {
			case ok && (e.err == nil || l == lookupCached || now.Sub(e.at) < latestErrorTTL):
			case l == lookupCached, fetched >= maxManifestFetches:
				// Not known yet: what was resolved before stands.
				confirmed = false
				break candidates
			default:
				fetched++
				r.share(ctx, "manifest "+v, func() {
					var e manifestEntry
					mctx, cancel := context.WithTimeout(ctx, 15*time.Second)
					e.m, _, _, e.err = fetchManifest(mctx, v, key)
					cancel()
					if e.err != nil && ctx.Err() != nil {
						return // the caller went away; see the list above
					}
					e.at = now
					if e.err != nil {
						p.log.Warn("reading a release manifest", "version", v, "err", e.err)
					}
					r.mu.Lock()
					r.manifests[v] = e
					r.mu.Unlock()
				})
				r.mu.Lock()
				e, ok = r.manifests[v]
				r.mu.Unlock()
				if !ok {
					// Waited on another lookup's fetch and gave up.
					confirmed = false
					break candidates
				}
			}
			if e.err != nil {
				confirmed = false
			}
			if e.err == nil && e.m.Has("fleet-node", goos, goarch) && e.m.CompatibleWith(own, proto.MinVersion, proto.Version) {
				return resolve(v)
			}
		}
	}
	if confirmed {
		// Neither the release found before nor one in the cache is
		// published any more: the plane's own stands in, also when later
		// lookups fail.
		return resolve(own)
	}
	r.mu.Lock()
	v, ok := r.resolved[platform]
	r.mu.Unlock()
	if ok {
		return v, listErr
	}
	if v := p.binaries.newestCached(key, own, goos, goarch); v != "" {
		r.mu.Lock()
		defer r.mu.Unlock()
		// A lookup that finished meanwhile knows better than the cache.
		if found, ok := r.resolved[platform]; ok {
			return found, listErr
		}
		r.resolved[platform] = v
		return v, listErr
	}
	return own, listErr
}

// newestCached returns the newest release in the cache with a verified
// node binary for goos/goarch that a plane running own may hand out.
func (b Binaries) newestCached(key ed25519.PublicKey, own, goos, goarch string) string {
	if b.Cache == "" {
		return ""
	}
	entries, err := os.ReadDir(b.Cache)
	if err != nil {
		return ""
	}
	best := ""
	for _, e := range entries {
		v := e.Name()
		if !e.IsDir() || !isReleaseTag(v) {
			continue
		}
		if c, ok := release.Compare(v, best); best != "" && (!ok || c <= 0) {
			continue
		}
		dir := b.cacheDir(v)
		manifest, err1 := os.ReadFile(filepath.Join(dir, release.ManifestName))
		sig, err2 := os.ReadFile(filepath.Join(dir, release.SigName))
		if err1 != nil || err2 != nil {
			continue
		}
		m, err := release.Verify(key, manifest, sig)
		if err != nil || m.Version != v || !m.CompatibleWith(own, proto.MinVersion, proto.Version) {
			continue
		}
		if b.cached(v, goos, goarch) != nil {
			best = v
		}
	}
	return best
}

// pruneNodeCache removes cached releases other than keep, the plane's own,
// those resolved for some platform and those a caller holds (see hold).
func (p *Plane) pruneNodeCache(keep string) {
	if p.binaries.Cache == "" {
		return
	}
	keepers := []string{keep, version.Version}
	p.nodes.mu.Lock()
	for _, v := range p.nodes.resolved {
		keepers = append(keepers, v)
	}
	p.nodes.mu.Unlock()
	p.nodes.cacheMu.Lock()
	defer p.nodes.cacheMu.Unlock()
	entries, err := os.ReadDir(p.binaries.Cache)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() && isReleaseTag(e.Name()) && !slices.Contains(keepers, e.Name()) && p.nodes.inUse[e.Name()] == 0 {
			if err := os.RemoveAll(filepath.Join(p.binaries.Cache, e.Name())); err != nil {
				p.log.Warn("removing an old cached node release", "version", e.Name(), "err", err)
			}
		}
	}
}

// NodeReleaseStatus says which node release the plane hands out.
type NodeReleaseStatus struct {
	// Policy is --node-release (latest, own or a pinned version), or
	// "binaries" when --node-binaries supplies them.
	Policy string `json:"policy"`
	// Targets is the release handed out for each platform (os/arch); empty
	// for a development build, which hands out local binaries.
	Targets map[string]string `json:"targets,omitempty"`
	// Error is why the release list could not be read; Targets are then
	// what the plane knew before, or its own release.
	Error string `json:"error,omitempty"`
}

// nodeReleaseStatus resolves the node release for every platform, asking
// GitHub if what the plane knows is stale (or now, with refresh).
func (p *Plane) nodeReleaseStatus(ctx context.Context, refresh bool) NodeReleaseStatus {
	st := NodeReleaseStatus{Policy: p.nodeRelease}
	if st.Policy == "" {
		st.Policy = NodeReleaseLatest
	}
	if len(p.binaries.Dirs) > 0 {
		st.Policy = "binaries"
		return st
	}
	l := lookupNetwork
	if refresh {
		l = lookupRefresh
	}
	var errs []error
	for _, pl := range platformList {
		goos, goarch, _ := strings.Cut(pl, "/")
		v, err := p.nodeTarget(ctx, goos, goarch, l)
		l = lookupNetwork // refreshed once
		if v != "" {
			if st.Targets == nil {
				st.Targets = map[string]string{}
			}
			st.Targets[pl] = v
		}
		if err != nil && !slices.ContainsFunc(errs, func(e error) bool { return e.Error() == err.Error() }) {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		st.Error = err.Error()
	}
	return st
}

// platformList is platforms, in a fixed order.
var platformList = func() []string {
	var l []string
	for pl := range platforms {
		l = append(l, pl)
	}
	slices.Sort(l)
	return l
}()
