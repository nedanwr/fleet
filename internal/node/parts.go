package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/xfer"
)

const partTries = 5

// partsClient keeps a connection per worker. HTTP/2 would send all parts
// over one.
var partsClient = func() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConnsPerHost = gateway.PartWorkers
	t.Protocols = new(http.Protocols)
	t.Protocols.SetHTTP1(true)
	return &http.Client{Transport: t, CheckRedirect: noRedirect}
}()

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// Parts moves the big files of a call apart from its stream, with the ticket
// the plane gave for it. Both ends count the files in the order they come.
type Parts struct {
	c      *Call
	ticket string
	file   int
	pack   xfer.PartPacker
}

// Parts returns the call's big files.
func (c *Call) Parts(ticket string) *Parts { return &Parts{c: c, ticket: ticket} }

// Fetch is an xfer.FetchFunc.
func (p *Parts) Fetch(size int64, w io.WriterAt) (int64, error) {
	p.file++
	return p.each(size, func(ctx context.Context, i, got int64) error {
		res, err := p.do(ctx, http.MethodGet, fmt.Sprintf("%d?got=%d", i, got), nil, 0, false)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		off, n := xfer.PartAt(size, i)
		return xfer.UnpackPart(io.NewOffsetWriter(w, off), res.Body, res.Header.Get("Content-Encoding") == "gzip", n)
	})
}

// Send sends the size bytes of f.
func (p *Parts) Send(f *os.File, size int64) error {
	p.file++
	_, err := p.each(size, func(ctx context.Context, i, _ int64) error {
		off, n := xfer.PartAt(size, i)
		part, err := p.pack.Pack(f, off, n)
		if err != nil {
			return err
		}
		res, err := p.do(ctx, http.MethodPut, fmt.Sprint(i), part, part.Size(), part.Gzip)
		if err != nil {
			return err
		}
		return res.Body.Close()
	})
	return err
}

// do makes a request for a part. A refusal is a *proto.Error.
func (p *Parts) do(ctx context.Context, method, part string, body io.Reader, size int64, gz bool) (*http.Response, error) {
	url := fmt.Sprintf("%s%s%s/%d/%s", p.c.s.base, gateway.PartsPath, p.ticket, p.file, part)
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	req.ContentLength = size
	req.Header.Set("Accept-Encoding", "gzip") // or the transport would unpack it, without a limit
	if gz {
		req.Header.Set("Content-Encoding", "gzip")
	}
	res, err := p.c.s.http.Do(req)
	if err != nil || res.StatusCode == http.StatusOK {
		return res, err
	}
	res.Body.Close()
	if res.StatusCode >= 500 {
		return nil, fmt.Errorf("the plane answered %s", res.Status)
	}
	return nil, proto.Errorf(proto.CodeUnavailable, "the plane refused a part of a file (%s)", res.Status)
}

// each runs do for the parts of size bytes, in ascending order and
// gateway.PartWorkers at a time, and returns how many bytes from the start
// on are done. got is the part the same worker did before, or -1.
func (p *Parts) each(size int64, do func(ctx context.Context, i, got int64) error) (int64, error) {
	ctx, fail := context.WithCancelCause(p.c.ctx)
	defer fail(nil)
	var (
		mu    sync.Mutex
		wg    sync.WaitGroup
		next  atomic.Int64
		done  = map[int64]bool{}
		spent time.Duration // on the parts done
	)
	// A part that takes far longer than the others is dropped, as its
	// connection may hang without closing. Until enough are done to tell, the
	// limit is that of a silent session. It doubles with each try and is off
	// in the last, so that parts still arrive over a slow link.
	attempt := func(i, got int64, try int) error {
		ctx, stop := context.WithCancel(ctx)
		defer stop()
		start := time.Now()
		go func() {
			for try < partTries-1 && sleep(ctx, time.Second) {
				limit := gateway.IdleTimeout
				mu.Lock()
				if n := len(done); n >= gateway.PartWorkers/2 {
					limit = 3*time.Second + 4*spent/time.Duration(n)
				}
				mu.Unlock()
				if time.Since(start) > limit<<try {
					stop()
				}
			}
		}()
		err := do(ctx, i, got)
		if err == nil {
			mu.Lock()
			defer mu.Unlock()
			done[i] = true
			spent += time.Since(start)
		}
		return err
	}
	for range gateway.PartWorkers {
		wg.Go(func() {
			got := int64(-1)
			for i := next.Add(1) - 1; i*xfer.PartSize < size && ctx.Err() == nil; i = next.Add(1) - 1 {
				err := attempt(i, got, 0)
				for try := 1; err != nil && ctx.Err() == nil; try++ {
					var refused *proto.Error
					var file *fs.PathError
					if errors.As(err, &refused) || errors.As(err, &file) {
						fail(err)
					} else if try == partTries {
						fail(proto.Errorf(proto.CodeUnavailable, "part of a file failed %d times, last with: %v; try again", try, err))
					} else if sleep(ctx, time.Duration(try)*time.Second/2) {
						err = attempt(i, got, try)
					}
				}
				got = i
			}
		})
	}
	wg.Wait()
	var whole int64
	for i := int64(0); done[i]; i++ {
		_, n := xfer.PartAt(size, i)
		whole += n
	}
	return whole, context.Cause(ctx)
}
