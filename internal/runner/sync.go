package runner

import (
	"archive/tar"
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"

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
		defer io.Copy(io.Discard, call) //nolint:errcheck // drain on error
		return r.syncApply(dest, &hdr, tr)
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

// managed reports whether fleet_sync may delete in dest: it carries the
// marker, or does not exist yet, or is empty.
func (r *Runner) managed(dest string) bool {
	if r.risky(dest) {
		return false
	}
	if _, err := os.Lstat(filepath.Join(dest, xfer.Marker)); err == nil {
		return true
	}
	des, err := os.ReadDir(dest)
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	return err == nil && len(des) == 0
}

func (r *Runner) syncMatcher(ignore map[string]string, exclude []string) (*xfer.Matcher, xfer.RulesFunc, error) {
	m, err := xfer.NewMatcher(exclude)
	if err != nil {
		return nil, nil, badRequest("exclude: %v", err)
	}
	return m, xfer.MapRules(ignore), nil
}

func (r *Runner) syncPlan(dest string, del bool, man *tools.SyncManifest) (*tools.SyncPlanResult, error) {
	res := &tools.SyncPlanResult{Dest: dest, Managed: r.managed(dest)}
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
	inSource := make(map[string]bool, len(man.Entries))
	for _, e := range man.Entries {
		if _, err := xfer.SafeRel(e.Path); err != nil {
			return nil, badRequest("%v", err)
		}
		inSource[e.Path] = true
		full := filepath.Join(dest, filepath.FromSlash(e.Path))
		if r.syncSame(full, e, local[e.Path]) {
			res.Unchanged++
		} else {
			res.Need = append(res.Need, e.Path)
		}
	}
	for rel, fi := range local {
		if fi.IsDir() || inSource[rel] {
			continue
		}
		if del && res.Managed {
			res.Remove = append(res.Remove, rel)
		} else {
			res.Kept++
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

func (r *Runner) syncApply(dest string, hdr *tools.SyncApplyHeader, tr *tar.Reader) (*tools.SyncResult, error) {
	managed := r.managed(dest)
	if len(hdr.Remove) > 0 && !managed {
		return nil, badRequest("refusing to delete in %s: it was not created by fleet_sync", dest)
	}
	m, _, err := r.syncMatcher(hdr.Ignore, hdr.Exclude)
	if err != nil {
		return nil, err
	}
	res := &tools.SyncResult{Dest: dest}
	x := &xfer.Extractor{Root: dest, Cache: &r.hashes}
	for _, rel := range hdr.Remove {
		clean, err := xfer.SafeRel(rel)
		if err != nil {
			return nil, badRequest("%v", err)
		}
		if ignoredBy(m, hdr.Ignore, clean) || clean == xfer.Marker {
			continue
		}
		if err := x.Remove(clean); err != nil {
			return nil, fileError(err)
		}
		res.Removed++
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return nil, fileError(err)
	}
	for {
		th, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, badRequest("reading files: %v", err)
		}
		w, err := x.Extract(th.Name, th, tr)
		if errors.Is(err, xfer.ErrSymlinkUnsupported) {
			res.Skipped = append(res.Skipped, err.Error())
			continue
		} else if err != nil {
			return nil, fileError(err)
		}
		res.Written++
		res.Bytes += w.Bytes
	}
	if managed {
		marker := filepath.Join(dest, xfer.Marker)
		if _, err := os.Lstat(marker); errors.Is(err, fs.ErrNotExist) {
			note := "This directory is kept in sync by fleet_sync. Files the source does not have are deleted on sync.\n"
			if err := os.WriteFile(marker, []byte(note), 0o644); err != nil {
				r.log.Warn("writing sync marker", "dest", dest, "err", err)
			}
		}
	}
	return res, nil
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
	files, root, err := xfer.ExtractDownload(call, dest, req.MaxBytes)
	if err != nil {
		return nil, fileError(err)
	}
	return &tools.CopyResult{Path: root, Files: len(files)}, nil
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
		err = xfer.Walk(p, m, nil, func(rel string, d fs.DirEntry) error {
			if d.IsDir() {
				return nil
			}
			if t := d.Type(); t&fs.ModeSymlink == 0 && !t.IsRegular() {
				return nil // devices, sockets and pipes
			}
			return add(rel, filepath.Join(p, filepath.FromSlash(rel)))
		})
	} else {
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
