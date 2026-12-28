package plane

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/tools"
	"github.com/nedanwr/fleet/internal/xfer"
)

// transfer is a ticket for the parts of the big files of one call (see
// gateway.PartsPath), good until the call ends. The kinds of transfer differ
// in put and get: for a sync the plane gives parts of its own files, for a
// download it writes them to one, and a copy goes through its memory.
type transfer struct {
	ctx      context.Context // ends with the call
	from, to string          // the Tailscale devices that may put and get parts
	put      func(ctx context.Context, id partID, pt xfer.Part) error
	get      func(ctx context.Context, id partID, got int64) (xfer.Part, error)
	busy     chan struct{} // bounds the requests served at a time

	mu   sync.Mutex
	cond *sync.Cond // what put and get wait for may have changed
}

type partID struct {
	file int64 // from 1
	i    int64
}

// maxPartRequests is for both nodes of a copy, with room for requests a node
// has given up but whose connection still hangs here.
const maxPartRequests = 3 * gateway.PartWorkers

var errNoPart = errors.New("no such part")

// newTransfer opens a transfer between two nodes, or between one and the
// plane, whose ID is "". It ends with ctx, with the session of either node,
// or when end is called. There is no ticket if a node can't do parts.
func (p *Plane) newTransfer(ctx context.Context, from, to string) (t *transfer, ticket string, end func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	t = &transfer{ctx: ctx, busy: make(chan struct{}, maxPartRequests)}
	t.cond = sync.NewCond(&t.mu)
	ticket = rand.Text()
	device := func(nodeID string) string {
		if nodeID == "" {
			return ""
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		s := p.sessions[nodeID]
		if s == nil || !slices.Contains(s.hello.Features, proto.FeatureParts) {
			ticket = ""
			return ""
		}
		go func() {
			select {
			case <-s.done:
				cancel(nodeOffline(nodeID))
			case <-ctx.Done():
			}
		}()
		return s.peer.NodeID
	}
	t.from, t.to = device(from), device(to)
	if ticket != "" {
		p.transfers.Store(ticket, t)
		context.AfterFunc(ctx, func() { p.transfers.Delete(ticket) })
	}
	return t, ticket, func() { cancel(nil) }
}

func (p *Plane) handlePart(w http.ResponseWriter, r *http.Request) {
	peer, err := p.whois(r)
	if err != nil {
		httpError(w, http.StatusServiceUnavailable, "cannot tell which device this is")
		return
	}
	v, _ := p.transfers.Load(r.PathValue("ticket"))
	t, _ := v.(*transfer)
	file, ferr := strconv.ParseInt(r.PathValue("file"), 10, 64)
	i, perr := strconv.ParseInt(r.PathValue("part"), 10, 64)
	put := r.Method == http.MethodPut
	if t == nil || t.ctx.Err() != nil || peer.NodeID == "" || ferr != nil || perr != nil || file < 1 || i < 0 ||
		put && (t.put == nil || peer.NodeID != t.from || r.ContentLength < 1 || r.ContentLength > xfer.PartSize) ||
		!put && (t.get == nil || peer.NodeID != t.to) {
		httpError(w, http.StatusNotFound, "no such part")
		return
	}

	// The end of the call ends this, whatever it is blocked in.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(t.ctx, cancel)()
	rc := http.NewResponseController(w)
	defer context.AfterFunc(ctx, func() {
		rc.SetReadDeadline(time.Now())  //nolint:errcheck
		rc.SetWriteDeadline(time.Now()) //nolint:errcheck
	})()
	var pt xfer.Part
	select {
	case t.busy <- struct{}{}:
		defer func() { <-t.busy }()
	case <-ctx.Done():
		httpError(w, http.StatusServiceUnavailable, "try again")
		return
	}
	if id := (partID{file, i}); put {
		data := make([]byte, r.ContentLength)
		if _, err = io.ReadFull(r.Body, data); err == nil {
			err = t.put(ctx, id, xfer.NewPart(data, r.Header.Get("Content-Encoding") == "gzip"))
		}
	} else {
		got, _ := strconv.ParseInt(r.FormValue("got"), 10, 64)
		pt, err = t.get(ctx, id, got)
	}
	var pe *fs.PathError
	switch {
	case errors.Is(err, errNoPart):
		httpError(w, http.StatusNotFound, "no such part")
	case errors.As(err, &pe):
		httpError(w, http.StatusConflict, "the plane could not read or write its file")
	case err != nil:
		httpError(w, http.StatusServiceUnavailable, "try again")
	case !put:
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.FormatInt(pt.Size(), 10))
		if pt.Gzip {
			w.Header().Set("Content-Encoding", "gzip")
		}
		io.Copy(w, pt) //nolint:errcheck // the node sees a short part
	}
}

// wait waits, with t.mu held, until ok or the end of ctx.
func (t *transfer) wait(ctx context.Context, ok func() bool) error {
	defer context.AfterFunc(ctx, func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.cond.Broadcast()
	})()
	for ctx.Err() == nil && !ok() {
		t.cond.Wait()
	}
	return context.Cause(ctx)
}

// serve gives out parts of the plane's files, in the order they are added.
func (t *transfer) serve() (add func(f *os.File, off, size int64) error) {
	type source struct {
		fi        fs.FileInfo
		path      string
		off, size int64
	}
	var (
		files []source
		pack  xfer.PartPacker
	)
	t.get = func(ctx context.Context, id partID, _ int64) (xfer.Part, error) {
		var s source
		t.mu.Lock()
		err := t.wait(ctx, func() bool { return id.file <= int64(len(files)) })
		if err == nil {
			s = files[id.file-1]
		}
		t.mu.Unlock()
		if err != nil {
			return xfer.Part{}, err
		}
		off, n := xfer.PartAt(s.size, id.i)
		if n == 0 {
			return xfer.Part{}, errNoPart
		}
		f, err := os.Open(s.path)
		if err != nil {
			return xfer.Part{}, err
		}
		context.AfterFunc(ctx, func() { f.Close() }) // once the part is sent
		if fi, err := f.Stat(); err != nil || !os.SameFile(fi, s.fi) {
			return xfer.Part{}, &fs.PathError{Op: "read", Path: s.path, Err: fs.ErrNotExist} // another by now
		}
		return pack.Pack(f, s.off+off, n)
	}
	return func(f *os.File, off, size int64) error {
		fi, err := f.Stat()
		if err != nil {
			return err
		}
		t.mu.Lock()
		defer t.mu.Unlock()
		files = append(files, source{fi, f.Name(), off, size})
		t.cond.Broadcast()
		return nil
	}
}

// receive returns the xfer.FetchFunc that writes the parts a node puts.
func (t *transfer) receive() xfer.FetchFunc {
	var (
		file, size, left int64
		to               io.WriterAt
		done             map[int64]bool
		failed           error // to write
	)
	t.put = func(ctx context.Context, id partID, pt xfer.Part) error {
		t.mu.Lock()
		defer t.mu.Unlock()
		if err := t.wait(ctx, func() bool { return file >= id.file }); err != nil {
			return err
		}
		if failed != nil || file > id.file || done[id.i] {
			return failed // or the answer to it was lost
		}
		off, n := xfer.PartAt(size, id.i)
		if n == 0 {
			return errNoPart
		}
		err := xfer.UnpackPart(io.NewOffsetWriter(to, off), pt, pt.Gzip, n)
		if pe := (*fs.PathError)(nil); errors.As(err, &pe) {
			failed = err
		} else if err == nil {
			done[id.i] = true
			left -= n
		}
		t.cond.Broadcast()
		return err
	}
	return func(n int64, w io.WriterAt) (int64, error) {
		t.mu.Lock()
		defer t.mu.Unlock()
		file++
		size, left, to, done = n, n, w, map[int64]bool{}
		t.cond.Broadcast()
		err := t.wait(t.ctx, func() bool { return left == 0 || failed != nil })
		if err = cmp.Or(failed, err); err != nil {
			return 0, err // a download is not resumed
		}
		return n, nil
	}
}

// relay passes parts from one node to another. A part waits in its request
// until the destination asks for it, and the plane then holds it until the
// destination has it, so each side can lose connections and try again
// without the other. sent is called once the source is done.
//
// The plane holds no more than gateway.PartWorkers parts, one for each worker
// of the destination, so there is always room for one that a worker waits for.
func (t *transfer) relay() (sent func()) {
	type slot struct {
		xfer.Part
		had bool // by the destination
	}
	var (
		slots   = map[partID]*slot{} // of the parts asked for
		held    int
		file    int64 // the destination is at
		allSent bool
	)
	drop := func(s *slot) {
		if s != nil && s.SectionReader != nil {
			s.SectionReader, s.had = nil, true
			held--
		}
	}
	t.put = func(ctx context.Context, id partID, pt xfer.Part) error {
		t.mu.Lock()
		defer t.mu.Unlock()
		repeated := func() bool {
			s := slots[id]
			return id.file < file || s != nil && (s.had || s.SectionReader != nil)
		}
		err := t.wait(ctx, func() bool { return repeated() || slots[id] != nil && held < gateway.PartWorkers })
		if err == nil && !repeated() {
			slots[id].Part = pt
			held++
			t.cond.Broadcast()
		}
		return err
	}
	t.get = func(ctx context.Context, id partID, got int64) (xfer.Part, error) {
		t.mu.Lock()
		defer t.mu.Unlock()
		if id.file < file || id.i >= tools.MaxDownloadSize/xfer.PartSize {
			return xfer.Part{}, errNoPart // bounds slots
		}
		drop(slots[partID{id.file, got}])
		if id.file > file {
			file = id.file
			for _, s := range slots {
				drop(s)
			}
			clear(slots)
		}
		s := slots[id]
		if s == nil {
			s = &slot{}
			slots[id] = s
		}
		t.cond.Broadcast()
		err := t.wait(ctx, func() bool { return s.SectionReader != nil || s.had || id.file < file || allSent })
		if err == nil && s.SectionReader == nil {
			err = errNoPart
		}
		if err != nil {
			return xfer.Part{}, err
		}
		// A reader of its own, not through s: a lost request may still be
		// reading when the part is dropped.
		return xfer.Part{SectionReader: io.NewSectionReader(s.SectionReader, 0, s.Size()), Gzip: s.Gzip}, nil
	}
	return func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		allSent = true
		t.cond.Broadcast()
	}
}
