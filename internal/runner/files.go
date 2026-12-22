package runner

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/nedanwr/fleet/internal/node"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/tools"
)

func fileError(err error) error {
	// On Windows, MkdirAll's error for a file in the way says "not found".
	var pe *fs.PathError
	if errors.As(err, &pe) && pe.Op == "mkdir" {
		if fi, serr := os.Stat(pe.Path); serr == nil && !fi.IsDir() {
			return badRequest("a file is in the way: %s", pe.Path)
		}
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return proto.Errorf(proto.CodeNotFound, "%v", err)
	case errors.Is(err, fs.ErrPermission):
		return proto.Errorf(proto.CodeDenied, "%v (the worker runs as an unprivileged user; read it with fleet_exec and elevate)", err)
	case errors.Is(err, fs.ErrExist):
		return proto.Errorf(proto.CodeBadRequest, "%v", err)
	}
	return err
}

func (r *Runner) read(ctx context.Context, call *node.Call, req tools.ReadRequest) (*tools.ReadResult, error) {
	if req.Path == "" {
		return nil, badRequest("path is required")
	}
	p, err := r.path(req.Path)
	if err != nil {
		return nil, err
	}
	length := req.Length
	switch {
	case length < 0 || req.Offset < 0:
		return nil, badRequest("offset and length must not be negative")
	case length == 0:
		length = tools.DefaultReadLength
	case length > tools.MaxReadLength:
		return nil, badRequest("length must be at most %d bytes", tools.MaxReadLength)
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, fileError(err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, fileError(err)
	}
	if fi.IsDir() {
		return nil, badRequest("%s is a directory; list it with fleet_ls", p)
	}
	res := &tools.ReadResult{Path: p, Size: fi.Size(), Offset: req.Offset, ModTime: fi.ModTime(), Mode: fi.Mode().String()}
	if !fi.Mode().IsRegular() {
		// Devices and pipes have no size; read what is there, bounded.
		res.Size = -1
	} else if req.Offset > fi.Size() {
		return nil, badRequest("offset %d is past the end of the file (%d bytes)", req.Offset, fi.Size())
	}
	buf := make([]byte, length)
	n, err := f.ReadAt(buf, req.Offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fileError(err)
	}
	res.Length = int64(n)
	if err := call.Stream(ctx, proto.ChannelData, buf[:n]); err != nil {
		return nil, err
	}
	return res, nil
}

func (r *Runner) write(call *node.Call, req tools.WriteRequest) (*tools.WriteResult, error) {
	if req.Path == "" {
		return nil, badRequest("path is required")
	}
	p, err := r.path(req.Path)
	if err != nil {
		return nil, err
	}
	if req.Size < 0 || req.Size > tools.MaxWriteSize {
		return nil, badRequest("size must be between 0 and %d bytes", tools.MaxWriteSize)
	}
	perm := fs.FileMode(0o644)
	if req.Perm != "" {
		v, err := strconv.ParseUint(req.Perm, 8, 32)
		if err != nil || v > 0o777 {
			return nil, badRequest("perm must be octal, such as 0644")
		}
		perm = fs.FileMode(v)
	}
	mode := req.Mode
	if mode == "" {
		mode = tools.WriteOverwrite
	}
	dir := filepath.Dir(p)
	if req.Mkdirs {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fileError(err)
		}
	}
	src := io.LimitReader(call, req.Size+1)
	res := &tools.WriteResult{Path: p}
	existing, statErr := os.Stat(p)
	if statErr == nil && existing.IsDir() {
		return nil, badRequest("%s is a directory", p)
	}
	res.Created = statErr != nil

	switch mode {
	case tools.WriteAppend, tools.WriteCreate:
		flags := os.O_WRONLY | os.O_CREATE | os.O_APPEND
		if mode == tools.WriteCreate {
			flags = os.O_WRONLY | os.O_CREATE | os.O_EXCL
		}
		f, err := os.OpenFile(p, flags, perm)
		if err != nil {
			return nil, fileError(err)
		}
		n, err := io.Copy(f, src)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return nil, fileError(err)
		}
		if n != req.Size {
			return nil, badRequest("received %d bytes, expected %d", n, req.Size)
		}
		res.Bytes = n
	case tools.WriteOverwrite:
		// Write beside the target and rename, so readers never see a
		// half-written file.
		tmp, err := os.CreateTemp(dir, "."+filepath.Base(p)+".fleet-*")
		if err != nil {
			return nil, fileError(err)
		}
		defer os.Remove(tmp.Name())
		n, err := io.Copy(tmp, src)
		if cerr := tmp.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return nil, fileError(err)
		}
		if n != req.Size {
			return nil, badRequest("received %d bytes, expected %d", n, req.Size)
		}
		if statErr == nil {
			perm = existing.Mode().Perm()
		}
		if err := os.Chmod(tmp.Name(), perm); err != nil {
			return nil, fileError(err)
		}
		if err := os.Rename(tmp.Name(), p); err != nil {
			return nil, fileError(err)
		}
		res.Bytes = n
	default:
		return nil, badRequest("unknown write mode %q; use overwrite, append or create", mode)
	}
	return res, nil
}

func (r *Runner) ls(req tools.LsRequest) (*tools.LsResult, error) {
	root, err := r.path(req.Path)
	if err != nil {
		return nil, err
	}
	depth := req.Depth
	if depth <= 0 {
		depth = 1
	}
	depth = min(depth, 6)
	limit := req.Limit
	if limit <= 0 {
		limit = 500
	}
	limit = min(limit, 5000)
	fi, err := os.Stat(root)
	if err != nil {
		return nil, fileError(err)
	}
	res := &tools.LsResult{Path: root, Entries: []tools.Entry{}}
	if !fi.IsDir() {
		res.Entries = append(res.Entries, entry(filepath.Base(root), root, fi))
		return res, nil
	}
	var walk func(dir, rel string, level int) error
	walk = func(dir, rel string, level int) error {
		des, err := os.ReadDir(dir)
		if err != nil {
			if level == 1 {
				return fileError(err)
			}
			return nil // unreadable subdirectory: list what we can
		}
		sort.Slice(des, func(a, b int) bool { return des[a].Name() < des[b].Name() })
		for _, de := range des {
			if !req.All && strings.HasPrefix(de.Name(), ".") {
				continue
			}
			if len(res.Entries) >= limit {
				res.Truncated = true
				return nil
			}
			full := filepath.Join(dir, de.Name())
			name := de.Name()
			if rel != "" {
				name = rel + "/" + de.Name()
			}
			info, err := de.Info()
			if err != nil {
				continue
			}
			res.Entries = append(res.Entries, entry(name, full, info))
			if de.IsDir() && level < depth {
				if err := walk(full, name, level+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(root, "", 1); err != nil {
		return nil, err
	}
	return res, nil
}

func entry(name, full string, fi fs.FileInfo) tools.Entry {
	e := tools.Entry{Name: name, Size: fi.Size(), Mode: fi.Mode().String(), ModTime: fi.ModTime()}
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		e.Type = "link"
		e.Target, _ = os.Readlink(full)
	case fi.IsDir():
		e.Type, e.Size = "dir", 0
	case fi.Mode().IsRegular():
		e.Type = "file"
	default:
		e.Type = "other"
	}
	return e
}
