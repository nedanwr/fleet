package runner

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nedanwr/fleet/internal/node"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/tools"
)

// StorageScanCommand is the hidden subcommand of the node binary a storage
// scan runs as a child process: as the node's user, or elevated through the
// supervisor, which already runs that binary as root/SYSTEM. It prints the
// result, or a proto.Error with exit code 1, as JSON.
const StorageScanCommand = "__storage-scan"

// StorageScan runs StorageScanCommand for at most the duration args[0] on
// the directory args[1].
func StorageScan(args []string) int {
	if len(args) != 2 {
		return 2
	}
	limit, err := time.ParseDuration(args[0])
	if err != nil {
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	// The process exits with the result even while the walk is stuck.
	res, err := Scan(ctx, args[1])
	if err != nil {
		pe, ok := err.(*proto.Error)
		if !ok {
			pe = proto.Errorf(proto.CodeInternal, "%v", err)
		}
		json.NewEncoder(os.Stdout).Encode(pe) //nolint:errcheck // nothing to tell
		return 1
	}
	json.NewEncoder(os.Stdout).Encode(res) //nolint:errcheck // nothing to tell
	return 0
}

// storageScan is a running storage scan.
type storageScan struct {
	auto   bool
	cancel context.CancelFunc
	done   chan struct{} // closed once another scan may run
}

// scanWait is how long a scan waits for the automatic one it cancelled,
// whose child a hung mount can keep from dying.
const scanWait = 10 * time.Second

// claimScan makes s the node's one storage scan until release is called. An
// automatic scan already running is cancelled if s is not automatic itself.
func (r *Runner) claimScan(ctx context.Context, s *storageScan) (release func(), err error) {
	ctx, cancel := context.WithTimeout(ctx, scanWait)
	defer cancel()
	for {
		r.mu.Lock()
		cur := r.scan
		if cur == nil {
			r.scan = s
		}
		r.mu.Unlock()
		if cur == nil {
			return func() {
				r.mu.Lock()
				r.scan = nil
				r.mu.Unlock()
				close(s.done)
			}, nil
		}
		if !s.auto && cur.auto {
			cur.cancel()
			select {
			case <-cur.done:
				continue
			case <-ctx.Done():
			}
		}
		return nil, proto.Errorf(proto.CodeUnavailable, "a storage scan is already running on this node")
	}
}

// killWait is how long a cancelled scan waits for its child to die.
const killWait = 2 * time.Second

func (r *Runner) storage(ctx context.Context, _ *node.Call, req tools.StorageRequest) (*tools.StorageResult, error) {
	path, err := r.join(req.Path)
	if err != nil {
		return nil, err
	}
	if req.Elevate && r.elevator == nil {
		return nil, proto.Errorf(proto.CodeDenied, "%v", errNoSupervisor)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s := &storageScan{req.Auto, cancel, make(chan struct{})}
	release, err := r.claimScan(ctx, s)
	if err != nil {
		return nil, err
	}
	// Close cancels the scan and waits for this call.
	defer r.track(&job{cancel: cancel})()
	// The scan runs as a child process, which can be killed even when a
	// filesystem call holds its walk.
	limit := tools.StorageLimit
	if req.Auto {
		limit = tools.StorageAutoLimit
	}
	argv := []string{r.self, StorageScanCommand, limit.String(), path}
	var out, errs bytes.Buffer
	var exit int
	var timedOut bool
	limit += 10 * time.Second // to kill a child stuck past its own limit
	go func() {
		defer release()
		if req.Elevate {
			exit, timedOut, err = r.elevator.Elevate(ctx, ElevateRequest{Argv: argv, Timeout: limit,
				Reason: cmp.Or(req.Reason, "storage scan requested through Fleet")}, &out, &errs)
			return
		}
		ctx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Stdout, cmd.Stderr = &out, &errs
		var ee *exec.ExitError
		if err = cmd.Run(); errors.As(err, &ee) {
			exit, err = ee.ExitCode(), nil
		}
		timedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
	}()
	select {
	case <-s.done:
	case <-ctx.Done():
		// A child stuck in the kernel dies late: until then it keeps the
		// node's scan slot, but not this call.
		select {
		case <-s.done:
		case <-time.After(killWait):
		}
	}
	if ctx.Err() != nil {
		return nil, proto.Errorf(proto.CodeUnavailable, "the storage scan was interrupted")
	} else if err != nil {
		return nil, err
	}
	var res tools.StorageResult
	var pe proto.Error
	switch {
	case exit == 0 && json.Unmarshal(out.Bytes(), &res) == nil && res.Path != "":
		return &res, nil
	case exit == 1 && json.Unmarshal(out.Bytes(), &pe) == nil && pe.Code != "":
		return nil, &pe
	case timedOut:
		return nil, proto.Errorf(proto.CodeTimeout, "storage scan killed after %s", limit)
	}
	return nil, proto.Errorf(proto.CodeInternal, "storage scan failed (exit code %d): %s", exit, strings.TrimSpace(errs.String()))
}

// maxLinks bounds the hard-linked files a scan remembers; past it, a file's
// further links each count in full.
const maxLinks = 100_000

// Scan measures each entry directly inside dir with everything beneath it,
// without following links or leaving dir's filesystem, and keeps the
// StorageTop largest. A dir that cannot be listed is an error; anything
// below it that cannot be read is counted. When ctx ends Scan returns what it
// has, even while the walk is stuck in a filesystem call.
func Scan(ctx context.Context, dir string) (*tools.StorageResult, error) {
	s := &scanner{ctx: ctx, seen: map[[2]uint64]bool{}, res: tools.StorageResult{Path: dir, Entries: []tools.StorageEntry{}}}
	errc := make(chan error, 1)
	go func() { errc <- s.scan(dir) }()
	select {
	case err := <-errc:
		if errors.Is(err, fs.ErrPermission) {
			return nil, proto.Errorf(proto.CodeDenied, "%v (scan it elevated, with elevate=true)", err)
		} else if err != nil {
			return nil, fileError(err)
		}
	case <-ctx.Done():
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	res := s.res
	res.Entries = slices.Clone(res.Entries)
	if s.cur.Name != "" {
		res.Total += s.cur.Size
		res.Entries = top(res.Entries, s.cur)
	}
	res.Partial = ctx.Err() != nil
	return &res, nil
}

type scanner struct {
	ctx  context.Context
	dev  uint64
	seen map[[2]uint64]bool // hard-linked files already counted
	mu   sync.Mutex         // guards res and cur, which Scan reads at ctx's end
	res  tools.StorageResult
	cur  tools.StorageEntry // the entry of dir being measured
}

func (s *scanner) scan(dir string) error {
	dir, err := final(dir)
	if err != nil {
		return err
	}
	// On macOS, / and the data volume are one filesystem joined by
	// firmlinks: the data volume holds the space and is counted once.
	if runtime.GOOS == "darwin" && dir == "/" {
		dir = "/System/Volumes/Data"
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return badRequest("%s is not a directory", dir)
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	_, s.dev, _, _ = usage(fi)
	s.mu.Lock()
	s.res.Path = dir
	s.mu.Unlock()
	return s.each(r, fi, func(r *os.Root, name string, fi fs.FileInfo, err error) {
		s.mu.Lock()
		s.cur.Name = name
		s.mu.Unlock()
		s.entry(r, name, fi, err)
		s.mu.Lock()
		s.res.Total += s.cur.Size
		s.res.Entries = top(s.res.Entries, s.cur)
		s.cur = tools.StorageEntry{}
		s.mu.Unlock()
	})
}

// top inserts e into es, which stays largest first and at most StorageTop
// long.
func top(es []tools.StorageEntry, e tools.StorageEntry) []tools.StorageEntry {
	i, _ := slices.BinarySearchFunc(es, e.Size, func(e tools.StorageEntry, n uint64) int { return cmp.Compare(n, e.Size) })
	if i < tools.StorageTop {
		es = slices.Insert(es, i, e)[:min(len(es)+1, tools.StorageTop)]
	}
	return es
}

// each calls f for every entry of the directory r, whose Lstat is fi, then
// closes r. It reads in batches so that a huge directory neither fills
// memory nor outlasts ctx. Entries are reached through r, not by path, so
// a parent swapped during the walk cannot redirect it.
func (s *scanner) each(r *os.Root, fi fs.FileInfo, f func(r *os.Root, name string, fi fs.FileInfo, err error)) error {
	defer r.Close()
	d, err := r.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	// OpenRoot follows a link that stays inside the parent: a directory
	// swapped for one since fi was read is not read.
	if hi, err := d.Stat(); err != nil {
		return err
	} else if !os.SameFile(fi, hi) {
		return badRequest("%s changed while it was scanned", r.Name())
	}
	for s.ctx.Err() == nil {
		err := list(r, d, func(name string, fi fs.FileInfo, err error) {
			if s.ctx.Err() == nil {
				f(r, name, fi, err)
			}
		})
		if err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
	}
	return nil
}

// entry adds the space name in r, described by fi or err, takes with
// everything beneath it to the entry being measured.
func (s *scanner) entry(r *os.Root, name string, fi fs.FileInfo, err error) {
	if errors.Is(err, fs.ErrNotExist) {
		return // gone since listed
	} else if err != nil {
		s.add(0, 1)
		return
	}
	n, dev, id, link := usage(fi)
	if link || dev != s.dev || s.seen[id] {
		return
	}
	if id != [2]uint64{} && len(s.seen) < maxLinks {
		s.seen[id] = true
	}
	s.add(n, 0)
	if fi.IsDir() {
		sub, err := r.OpenRoot(name)
		if err == nil {
			err = s.each(sub, fi, s.entry)
		}
		if err != nil {
			s.add(0, 1)
		}
	}
}

func (s *scanner) add(size uint64, unreadable int) {
	s.mu.Lock()
	s.cur.Size += size
	s.res.Unreadable += unreadable
	s.mu.Unlock()
}
