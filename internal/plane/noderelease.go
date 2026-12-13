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
	listPage      = fetch.ReleasesPage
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
	mu sync.Mutex
	// list holds the pages of the release list read so far (pages of
	// them), newest first; next is the URL of the page after them, or ""
	// once the whole list is read.
	list      []fetch.Release
	next      string
	pages     int
	listErr   error
	checkedAt time.Time
	// gen counts changes to the list, so a resolution made from an older
	// one is not published.
	gen       uint64
	manifests map[string]manifestEntry
	// resolved is the last release found for each platform (os/arch).
	resolved map[string]string
	// noted is, per platform, 1 + the gen whose resolution was last
	// recorded in the cache (see noteWithdrawn).
	noted map[string]uint64
	// local remembers the versions of local node binaries, by path.
	local map[string]localBinary
	// inflight holds each network call under way, so concurrent lookups
	// share it.
	inflight map[string]*flight

	// cacheMu guards inUse, which counts the callers using each cached
	// release, and is held while pruning so none is removed under them.
	cacheMu sync.Mutex
	inUse   map[string]int
}

// flight is a network call under way; done is closed when it ends, and ok
// then says whether it published a result.
type flight struct {
	done chan struct{}
	ok   bool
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
	file    release.File // the binary's hash when version was verified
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

// share runs fn, which publishes its result under r.mu and reports whether
// it did, unless a call for key is already under way; then it waits for
// that one (or ctx) instead. A call that gives up without a result (its
// caller went away) is retried by one of its live waiters, with its own fn,
// while the others wait on that. share reports whether a result was
// published: false only once ctx is done. r.mu must not be held.
func (r *nodeResolver) share(ctx context.Context, key string, fn func() bool) bool {
	for {
		r.mu.Lock()
		if f, ok := r.inflight[key]; ok {
			r.mu.Unlock()
			select {
			case <-f.done:
				if f.ok {
					return true
				}
				if ctx.Err() != nil {
					return false
				}
				continue // abandoned: take it over, or wait on who did
			case <-ctx.Done():
				return false
			}
		}
		if r.inflight == nil {
			r.inflight = map[string]*flight{}
		}
		f := &flight{done: make(chan struct{})}
		r.inflight[key] = f
		r.mu.Unlock()
		func() {
			defer func() {
				r.mu.Lock()
				delete(r.inflight, key)
				r.mu.Unlock()
				close(f.done)
			}()
			f.ok = fn()
		}()
		return f.ok
	}
}

// listSnapshot is the release list as one resolution saw it.
type listSnapshot struct {
	list  []fetch.Release
	next  string
	pages int
	err   error
	gen   uint64
}

// nodeTarget returns the release whose node binary the plane hands out for
// goos/goarch, or "" if it hands out local binaries only (a development
// build). With --node-release latest that is the newest release with a node
// binary for the platform whose verified manifest accepts this plane; if
// GitHub cannot be asked, the one found last, or the newest such release in
// the cache not known to be withdrawn, or else the plane's own. err is why
// the release list could not be read, if it could not.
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
	// lookupErr is why this lookup could not finish: its caller went away
	// or the list was too long to search.
	var lookupErr error
	r.mu.Lock()
	ttl := latestTTL
	if r.listErr != nil {
		ttl = latestErrorTTL
	}
	stale := r.checkedAt.IsZero() || now.Sub(r.checkedAt) > ttl
	r.mu.Unlock()
	if l == lookupRefresh || (l == lookupNetwork && stale) {
		ok := r.share(ctx, "list", func() bool {
			lctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			list, next, err := listPage(lctx, fetch.ReleasesAPI)
			cancel()
			if err != nil && ctx.Err() != nil {
				// The caller went away: that says nothing about GitHub,
				// so what the plane knew stands.
				return false
			}
			if err != nil {
				p.log.Warn("listing node releases", "err", err)
			}
			r.mu.Lock()
			r.checkedAt, r.listErr = now, err
			if err == nil {
				r.list, r.next, r.pages = list, next, 1
			}
			r.gen++
			r.mu.Unlock()
			return true
		})
		if !ok {
			lookupErr = ctx.Err()
		}
	}

	platform := goos + "/" + goarch
	asset := release.AssetName("fleet-node", goos, goarch)
	fetched := 0
	for {
		r.mu.Lock()
		s := listSnapshot{list: r.list, next: r.next, pages: r.pages, err: r.listErr, gen: r.gen}
		if r.resolved == nil {
			r.resolved = map[string]string{}
			r.manifests = map[string]manifestEntry{}
			r.noted = map[string]uint64{}
		}
		r.mu.Unlock()
		if s.pages == 0 {
			break // nothing listed yet
		}
		// clean is false once a candidate's manifest could not be read:
		// then the search proves nothing about the releases past it.
		clean, found, known := true, "", true
		candidates := fetch.Candidates(s.list, own, asset)
	candidates:
		for _, v := range candidates {
			r.mu.Lock()
			e, ok := r.manifests[v]
			r.mu.Unlock()
			switch {
			case ok && (e.err == nil || l == lookupCached || now.Sub(e.at) < latestErrorTTL):
			case l == lookupCached, fetched >= maxManifestFetches:
				// Not known yet: what was resolved before stands.
				known = false
				break candidates
			default:
				fetched++
				if !r.share(ctx, "manifest "+v, func() bool {
					var e manifestEntry
					mctx, cancel := context.WithTimeout(ctx, 15*time.Second)
					e.m, _, _, e.err = fetchManifest(mctx, v, key)
					cancel()
					if e.err != nil && ctx.Err() != nil {
						return false // the caller went away; see the list above
					}
					e.at = now
					if e.err != nil {
						p.log.Warn("reading a release manifest", "version", v, "err", e.err)
					}
					r.mu.Lock()
					r.manifests[v] = e
					r.mu.Unlock()
					return true
				}) {
					lookupErr = ctx.Err()
					known = false
					break candidates
				}
				r.mu.Lock()
				e = r.manifests[v]
				r.mu.Unlock()
			}
			if e.err != nil {
				clean = false
				continue
			}
			if e.m.Has("fleet-node", goos, goarch) && e.m.CompatibleWith(own, proto.MinVersion, proto.Version) {
				found = v
				break
			}
		}
		if !known {
			break
		}
		if found == "" && s.next != "" && s.err == nil {
			// None on the pages read: the next may hold one.
			if l == lookupCached {
				break
			}
			if s.pages >= fetch.MaxReleasePages {
				lookupErr = fmt.Errorf("no compatible node release for %s in the newest %d pages of releases", platform, s.pages)
				break
			}
			if !r.share(ctx, "page "+s.next, func() bool {
				pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
				page, next, err := listPage(pctx, s.next)
				cancel()
				if err != nil && ctx.Err() != nil {
					return false
				}
				r.mu.Lock()
				defer r.mu.Unlock()
				if r.next != s.next {
					return true // the list was read again meanwhile
				}
				if err != nil {
					p.log.Warn("listing node releases", "err", err)
					r.checkedAt, r.listErr = now, err
				} else {
					// Clipped, so lookups reading the shorter list keep it.
					r.list, r.next = append(slices.Clip(r.list), page...), next
					r.pages++
				}
				r.gen++
				return true
			}) {
				lookupErr = ctx.Err()
				break
			}
			continue
		}
		// The whole list was read, every candidate checked and none fits:
		// no published release does, and one found before was withdrawn.
		// The plane's own stands in, also when later lookups fail.
		confirmed := found == "" && clean && s.err == nil && s.next == ""
		if found == "" && !confirmed {
			break
		}
		v := found
		if confirmed {
			v = own
		}
		r.mu.Lock()
		if r.gen != s.gen {
			// The list changed meanwhile: resolve again from that.
			r.mu.Unlock()
			continue
		}
		r.resolved[platform] = v
		note := r.noted[platform] != s.gen+1
		r.noted[platform] = s.gen + 1
		r.mu.Unlock()
		if note {
			if found != "" {
				p.binaries.unwithdraw(found, goos, goarch)
			}
			if clean && s.err == nil && s.next == "" {
				p.binaries.noteWithdrawn(goos, goarch, v, candidates)
			}
		}
		return v, errors.Join(s.err, lookupErr)
	}

	r.mu.Lock()
	listErr := r.listErr
	v, ok := r.resolved[platform]
	r.mu.Unlock()
	err := errors.Join(listErr, lookupErr)
	if ok {
		return v, err
	}
	if v := p.binaries.newestCached(key, own, goos, goarch); v != "" {
		r.mu.Lock()
		defer r.mu.Unlock()
		// A lookup that finished meanwhile knows better than the cache.
		if found, ok := r.resolved[platform]; ok {
			return found, err
		}
		r.resolved[platform] = v
		return v, err
	}
	return own, err
}

// withdrawnName names the file that marks a cached release's node binary
// for goos/goarch withdrawn, so newestCached passes it over after a
// restart.
func withdrawnName(goos, goarch string) string {
	return "withdrawn_" + goos + "_" + goarch
}

// noteWithdrawn marks the node binaries for goos/goarch of cached releases
// withdrawn, once the whole release list was read and v resolved from it:
// those of releases newer than v, or no longer published (among
// published).
func (b Binaries) noteWithdrawn(goos, goarch, v string, published []string) {
	if b.Cache == "" {
		return
	}
	entries, err := os.ReadDir(b.Cache)
	if err != nil {
		return
	}
	for _, e := range entries {
		c := e.Name()
		if !e.IsDir() || !isReleaseTag(c) || c == v {
			continue
		}
		if newer, ok := release.Compare(c, v); (ok && newer > 0) || !slices.Contains(published, c) {
			mark := filepath.Join(b.cacheDir(c), withdrawnName(goos, goarch))
			if _, err := os.Stat(mark); os.IsNotExist(err) {
				os.WriteFile(mark, nil, 0o644)
			}
		}
	}
}

// unwithdraw clears the mark noteWithdrawn left on cached release v's node
// binary for goos/goarch, now that v is published again.
func (b Binaries) unwithdraw(v, goos, goarch string) {
	if b.Cache != "" {
		os.Remove(filepath.Join(b.cacheDir(v), withdrawnName(goos, goarch)))
	}
}

// newestCached returns the newest release in the cache with a verified
// node binary for goos/goarch that a plane running own may hand out and
// that was not found withdrawn (see noteWithdrawn).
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
		if _, err := os.Stat(filepath.Join(dir, withdrawnName(goos, goarch))); err == nil {
			continue
		}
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
