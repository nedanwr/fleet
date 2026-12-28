package runner

import (
	"archive/tar"
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/nedanwr/fleet/internal/keys"
	"github.com/nedanwr/fleet/internal/node"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/tools"
	"github.com/nedanwr/fleet/internal/xfer"
)

// sync serves both halves of a fleet.sync: plan compares the source
// manifest with the destination, apply writes what plan asked for.
func (r *Runner) sync(ctx context.Context, call *node.Call, req tools.SyncRequest) (any, error) {
	dest, err := r.syncDest(req)
	if err != nil {
		return nil, err
	}
	switch req.Action {
	case tools.SyncPlan:
		var man tools.SyncManifest
		if _, err := xfer.Unpack(call, &man, tools.MaxManifest); err != nil {
			return nil, badRequest("%v", err)
		}
		io.Copy(io.Discard, call) //nolint:errcheck // drain to EOF
		return r.syncPlan(dest, req.Delete, &man)
	case tools.SyncApply:
		var hdr tools.SyncApplyHeader
		tr, err := xfer.Unpack(call, &hdr, 1<<62)
		if err != nil {
			return nil, badRequest("%v", err)
		}
		// Not drained: on a failure the reply stops the plane sending.
		return r.syncApply(ctx, dest, &hdr, tr, call.Parts(req.Ticket).Fetch)
	}
	return nil, badRequest("unknown sync action %q", req.Action)
}

// syncDest resolves the destination directory.
func (r *Runner) syncDest(req tools.SyncRequest) (string, error) {
	if req.Dest != "" {
		return r.path(req.Dest)
	}
	name := req.Name
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\:`) || strings.ContainsRune(name, 0) {
		return "", badRequest("dest is required (no usable source name to default to)")
	}
	return filepath.Join(r.workspace, name), nil
}

// risky reports whether dest is a directory deletions must never touch,
// whatever it contains: the filesystem root, the home directory or the
// workspace itself.
func (r *Runner) risky(dest string) bool {
	d := filepath.Clean(dest)
	if d == filepath.Dir(d) { // a root, such as / or C:\
		return true
	}
	for _, p := range []string{r.home, r.workspace} {
		if p != "" && sameDir(p, d) {
			return true
		}
	}
	return false
}

func sameDir(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "linux" {
		return a == b
	}
	return strings.EqualFold(a, b)
}

// managed reports whether fleet_sync may delete in dest: it carries a
// marker fleet_sync wrote, or does not exist yet, or is empty. synced lists
// the files syncs wrote there, nil if there is no list yet.
func (r *Runner) managed(dest string) (synced map[string]bool, ok bool, err error) {
	if r.risky(dest) {
		return nil, false, nil
	}
	if synced, ok, err := readSynced(dest); ok || err != nil {
		return synced, ok, err
	}
	des, err := os.ReadDir(dest)
	return nil, errors.Is(err, fs.ErrNotExist) || err == nil && len(des) == 0, nil
}

func (r *Runner) syncMatcher(ignore map[string]string, exclude []string) (*xfer.Matcher, xfer.RulesFunc, error) {
	m, err := xfer.NewMatcher(exclude)
	if err != nil {
		return nil, nil, badRequest("exclude: %v", err)
	}
	return m, xfer.MapRules(ignore), nil
}

func (r *Runner) syncPlan(dest string, del bool, man *tools.SyncManifest) (*tools.SyncPlanResult, error) {
	synced, managed, err := r.managed(dest)
	if err != nil {
		return nil, fileError(err)
	}
	res := &tools.SyncPlanResult{Dest: dest, Managed: managed}
	fi, err := os.Stat(dest)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		for _, e := range man.Entries {
			if _, err := xfer.SafeRel(e.Path); err != nil {
				return nil, badRequest("%v", err)
			}
			res.Need = append(res.Need, e.Path)
		}
		return res, nil
	case err != nil:
		return nil, fileError(err)
	case !fi.IsDir():
		return nil, badRequest("%s exists and is not a directory", dest)
	}

	m, rules, err := r.syncMatcher(man.Ignore, man.Exclude)
	if err != nil {
		return nil, err
	}
	local := map[string]fs.FileInfo{}
	err = xfer.Walk(dest, m, rules, func(rel string, d fs.DirEntry) error {
		if fi, err := d.Info(); err == nil {
			local[rel] = fi
		}
		return nil
	})
	if err != nil {
		return nil, fileError(err)
	}
	res.Unlisted = managed && synced == nil && len(local) > 0 // an older node's marker
	inSource := make(map[string]bool, len(man.Entries))
	for _, e := range man.Entries {
		if _, err := xfer.SafeRel(e.Path); err != nil {
			return nil, badRequest("%v", err)
		}
		inSource[e.Path] = true
		full := filepath.Join(dest, filepath.FromSlash(e.Path))
		if r.syncSame(full, e, local[e.Path]) {
			res.Unchanged++
			continue
		}
		res.Need = append(res.Need, e.Path)
		if fi, err := os.Lstat(xfer.PartPath(dest, path.Clean(e.Path), e.Hash)); err == nil && fi.Size() > res.Offset && fi.Size() <= e.Size {
			res.Resume, res.Offset = e.Path, fi.Size()
		}
	}
	for rel, fi := range local {
		if fi.IsDir() || inSource[rel] {
			continue
		}
		if del && res.Managed && synced[rel] {
			res.Remove = append(res.Remove, rel)
		} else {
			res.Kept++
		}
	}
	// The apply refuses to replace a file in the way of a directory, unless
	// it removes that file first: say so now, where the walk can see it.
	for _, rel := range res.Need {
		for d := path.Dir(rel); d != "."; d = path.Dir(d) {
			if fi := local[d]; fi != nil && !fi.IsDir() && !(del && managed && synced[d]) {
				return nil, badRequest("%s on the node is a file where the source has a directory; move or delete it", d)
			}
		}
	}
	return res, nil
}

// syncSame reports whether the local file at full (with info fi, nil if
// absent) already matches the source entry.
func (r *Runner) syncSame(full string, e tools.SyncEntry, fi fs.FileInfo) bool {
	if fi == nil {
		return false
	}
	if e.Link != "" {
		if fi.Mode()&fs.ModeSymlink == 0 {
			return false
		}
		target, err := os.Readlink(full)
		return err == nil && filepath.ToSlash(target) == e.Link
	}
	if !fi.Mode().IsRegular() || fi.Size() != e.Size {
		return false
	}
	if runtime.GOOS != "windows" && xfer.Executable(fi.Mode()) != e.Exec {
		return false
	}
	h, err := r.hashes.Hash(full, fi)
	return err == nil && h == e.Hash
}

func (r *Runner) syncApply(ctx context.Context, dest string, hdr *tools.SyncApplyHeader, tr *tar.Reader, fetch xfer.FetchFunc) (res *tools.SyncResult, err error) {
	r.syncMu.Lock()
	synced, managed, err := r.managed(dest)
	if err == nil && managed && synced == nil { // claim it first, for a concurrent apply
		if err = xfer.MkdirAll(dest); err == nil {
			err = recordSynced(dest, map[string]bool{})
		}
	}
	r.syncMu.Unlock()
	if err != nil {
		return nil, fileError(err)
	}
	if len(hdr.Remove) > 0 && !managed {
		return nil, badRequest("refusing to delete in %s: it was not created by fleet_sync", dest)
	}
	m, _, err := r.syncMatcher(hdr.Ignore, hdr.Exclude)
	if err != nil {
		return nil, err
	}
	res = &tools.SyncResult{Dest: dest}
	x := &xfer.Extractor{Root: dest, Cache: &r.hashes, Keep: true, Resume: true, Fetch: fetch}
	wrote := map[string]bool{}
	if managed {
		defer func() { // even if this apply fails partway
			r.syncMu.Lock()
			defer r.syncMu.Unlock()
			if werr := recordSynced(dest, wrote); werr != nil && err == nil {
				res, err = nil, fileError(fmt.Errorf("listing the synced files in %s: %w", xfer.Marker, werr))
			}
		}()
	}
	for _, rel := range hdr.Remove {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		clean, err := xfer.SafeRel(rel)
		if err != nil {
			return nil, badRequest("%v", err)
		}
		if !synced[clean] || ignoredBy(m, hdr.Ignore, clean) {
			continue
		}
		if err := x.Remove(clean); err != nil {
			return nil, fileError(err)
		}
		res.Removed++
	}
	for {
		th, err := tr.Next()
		if err == nil {
			err = ctx.Err()
		}
		if errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, badRequest("reading files: %v", err)
		}
		// Only this node writes a marker.
		if xfer.IsMarker(th.Name) {
			res.Skipped = append(res.Skipped, th.Name+": a name fleet_sync keeps for itself")
			continue
		}
		w, err := x.Extract(th.Name, th, tr)
		if errors.Is(err, xfer.ErrSymlinkUnsupported) {
			res.Skipped = append(res.Skipped, err.Error())
			continue
		} else if err != nil {
			return nil, fileError(err)
		}
		wrote[w.Rel] = true
		res.Written++
		res.Bytes += w.Bytes
	}
	return res, nil
}

// syncNote heads the marker; the paths syncs wrote follow, one per line.
const syncNote = "This directory is kept in sync by fleet_sync. A sync deletes only the files listed below, which syncs wrote, once the source no longer has them."

// oldSyncNote is the whole marker of nodes before v0.1.0-beta.5.
const oldSyncNote = "This directory is kept in sync by fleet_sync. Files the source does not have are deleted on sync."

// readSynced reads dest's marker, ok if fleet_sync wrote it: the files syncs
// wrote, nil for an older node's. A link or any other file is not ours, and
// only a file under our note is read past it. err reports a marker that
// could not be reached or read.
func readSynced(dest string) (synced map[string]bool, ok bool, err error) {
	p := filepath.Join(dest, xfer.Marker)
	if fi, err := os.Lstat(p); errors.Is(err, fs.ErrPermission) {
		return nil, false, err
	} else if err != nil || !fi.Mode().IsRegular() {
		return nil, false, nil
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	head, err := io.ReadAll(io.LimitReader(f, int64(len(syncNote)+1)))
	if err != nil || string(head) != syncNote+"\n" {
		return nil, err == nil && strings.HasPrefix(string(head), oldSyncNote+"\n"), err
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return nil, false, err
	}
	synced = map[string]bool{}
	for _, rel := range strings.FieldsFunc(string(b), func(c rune) bool { return c == '\n' }) {
		synced[rel] = true
	}
	return synced, true, nil
}

// recordSynced rewrites dest's marker, unless it isn't fleet_sync's, with
// wrote and the listed files still there, no name with a newline. Hold syncMu.
func recordSynced(dest string, wrote map[string]bool) error {
	p := filepath.Join(dest, xfer.Marker)
	synced, ok, err := readSynced(dest)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(p); err == nil && !ok {
		return nil
	}
	for rel := range synced {
		if !wrote[rel] {
			fi, err := os.Lstat(filepath.Join(dest, filepath.FromSlash(rel)))
			wrote[rel] = err == nil && !fi.IsDir() || err != nil && !errors.Is(err, fs.ErrNotExist)
		}
	}
	maps.DeleteFunc(wrote, func(rel string, ok bool) bool { return !ok || strings.Contains(rel, "\n") })
	return keys.WriteFileAtomic(p, []byte(syncNote+"\n"+strings.Join(slices.Sorted(maps.Keys(wrote)), "\n")+"\n"), 0o644)
}

// ignoredBy reports whether rel is covered by the source's ignore rules,
// applying each directory's rules on the way down as Walk would.
func ignoredBy(m *xfer.Matcher, ignore map[string]string, rel string) bool {
	if text := ignore[""]; text != "" {
		m = m.With("", []byte(text))
	}
	parts := strings.Split(rel, "/")
	dir := ""
	for i, p := range parts {
		cur := path.Join(dir, p)
		last := i == len(parts)-1
		if m.Match(cur, !last) {
			return true
		}
		if !last {
			if text := ignore[cur]; text != "" {
				m = m.With(cur, []byte(text))
			}
		}
		dir = cur
	}
	return false
}

// receive writes a download stream from another node, the receiving half
// of fleet_copy.
func (r *Runner) receive(_ context.Context, call *node.Call, req tools.CopyRequest) (*tools.CopyResult, error) {
	if req.Dest == "" {
		return nil, badRequest("dest is required")
	}
	dest, err := r.path(req.Dest)
	if err != nil {
		return nil, err
	}
	files, skipped, root, err := xfer.ExtractDownload(call, dest, req.MaxBytes, call.Parts(req.Ticket).Fetch)
	if err != nil {
		return nil, fileError(err)
	}
	return &tools.CopyResult{Path: root, Files: len(files), Skipped: skipped}, nil
}

// download streams a file or directory to the plane.
func (r *Runner) download(ctx context.Context, call *node.Call, req tools.DownloadRequest) (*tools.DownloadResult, error) {
	if req.Path == "" {
		return nil, badRequest("path is required")
	}
	p, err := r.path(req.Path)
	if err != nil {
		return nil, err
	}
	limit := req.MaxBytes
	switch {
	case limit < 0 || limit > tools.MaxDownloadSize:
		return nil, badRequest("max_bytes must be between 0 and %d", int64(tools.MaxDownloadSize))
	case limit == 0:
		limit = tools.DefaultDownloadSize
	}
	fi, err := os.Stat(p)
	if err != nil {
		return nil, fileError(err)
	}
	m, err := xfer.NewMatcher(req.Exclude)
	if err != nil {
		return nil, badRequest("exclude: %v", err)
	}
	res := &tools.DownloadResult{Path: p, Dir: fi.IsDir()}
	bw := bufio.NewWriterSize(call.Writer(ctx, proto.ChannelData), 256<<10)
	pk, err := xfer.NewPacker(bw, tools.DownloadHeader{Path: p, Dir: res.Dir})
	if err != nil {
		return nil, err
	}
	var parts func(f *os.File, off, size int64) error
	if req.Ticket != "" {
		p := call.Parts(req.Ticket)
		parts = func(f *os.File, _, size int64) error {
			if err := bw.Flush(); err != nil {
				return err
			}
			return p.Send(f, size)
		}
	}
	add := func(rel, full string) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if lfi, err := os.Lstat(full); err == nil && lfi.Mode().IsRegular() && res.Bytes+lfi.Size() > limit {
			return badRequest("%s holds more than %d bytes; raise max_bytes or narrow the path", p, limit)
		}
		n, err := pk.Add(rel, full)
		if errors.Is(err, xfer.ErrUnreadable) {
			res.Skipped = append(res.Skipped, fmt.Sprintf("%s: %v", rel, err))
			return nil
		} else if err != nil {
			return err
		}
		res.Files++
		res.Bytes += n
		return nil
	}
	if res.Dir {
		var big []string // go last (see xfer.Packer.Parts)
		err = xfer.Walk(p, m, nil, func(rel string, d fs.DirEntry) error {
			if d.IsDir() {
				return nil
			}
			if t := d.Type(); t&fs.ModeSymlink == 0 && !t.IsRegular() {
				return nil // devices, sockets and pipes
			}
			if fi, err := d.Info(); err == nil && fi.Size() >= xfer.PartsFrom {
				big = append(big, rel)
				return nil
			}
			return add(rel, filepath.Join(p, filepath.FromSlash(rel)))
		})
		// By the size the walk saw: one that has changed since goes the
		// same way.
		pk.Parts = parts
		for _, rel := range big {
			if err == nil {
				err = add(rel, filepath.Join(p, filepath.FromSlash(rel)))
			}
		}
	} else {
		if fi.Size() >= xfer.PartsFrom {
			pk.Parts = parts
		}
		err = add(filepath.Base(p), p)
	}
	if err == nil {
		err = pk.Close()
	}
	if err == nil {
		err = bw.Flush()
	}
	if err != nil {
		var pe *proto.Error
		if errors.As(err, &pe) {
			return nil, pe
		}
		return nil, fileError(err)
	}
	return res, nil
}
