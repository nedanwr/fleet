package proto

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"
)

// Pending routes answers to the calls one end of a connection has open. The
// zero value is ready to use. Deliver and Close belong to the connection's
// read loop and must not run concurrently.
type Pending struct {
	mu    sync.Mutex
	calls map[uint64]*Waiter
	err   error // set by Close
}

// Waiter is an open call, as its caller sees it.
type Waiter struct {
	p     *Pending
	id    uint64
	ch    chan *Frame // closed, after err is set, if the call ends unanswered
	gone  chan struct{}
	abort func()
	err   error
}

// Open registers call id, with room for buf frames before Deliver waits for
// the caller. abort, if set, runs when Deliver gives up on a stalled caller.
// Once Close has run, Open fails with Close's error.
func (p *Pending) Open(id uint64, buf int, abort func()) (*Waiter, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return nil, p.err
	}
	if p.calls == nil {
		p.calls = map[uint64]*Waiter{}
	}
	w := &Waiter{p: p, id: id, ch: make(chan *Frame, buf), gone: make(chan struct{}), abort: abort}
	p.calls[id] = w
	return w, nil
}

// Len reports how many calls are open.
func (p *Pending) Len() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

// Deliver hands f, a response, error or stream frame, to its call if that is
// still open, waiting while the caller is behind. With stall > 0, a caller
// that takes nothing for that long has its call aborted alone, rather than
// hold up every other call on the connection, and Deliver reports false.
func (p *Pending) Deliver(f *Frame, stall time.Duration) bool {
	p.mu.Lock()
	w := p.calls[f.ID]
	if w != nil && f.Kind != KindStream {
		delete(p.calls, f.ID)
	}
	p.mu.Unlock()
	if w == nil {
		return true
	}
	select {
	case w.ch <- f:
		return true
	default:
	}
	var timeout <-chan time.Time
	if stall > 0 {
		t := time.NewTimer(stall)
		defer t.Stop()
		timeout = t.C
	}
	select {
	case w.ch <- f:
	case <-w.gone:
	case <-timeout:
		p.mu.Lock()
		delete(p.calls, f.ID)
		p.mu.Unlock()
		w.err = Errorf(CodeInternal, "call aborted: its caller stopped reading for %s", stall)
		close(w.ch)
		if w.abort != nil {
			w.abort()
		}
		return false
	}
	return true
}

// Close ends every open call with err, which must not be nil, and makes Open
// fail with it from now on.
func (p *Pending) Close(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return
	}
	p.err = err
	for id, w := range p.calls {
		w.err = err
		close(w.ch)
		delete(p.calls, id)
	}
}

// Wait returns the call's response frame, passing stream frames to stream (if
// set) until it returns an error. It returns the error an error frame carries;
// ctx's error if ctx ends first; or, if the call ends unanswered, Close's
// error or the stall that aborted it.
func (w *Waiter) Wait(ctx context.Context, stream func(*Frame) error) (*Frame, error) {
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case f, ok := <-w.ch:
			switch {
			case !ok:
				return nil, w.err
			case f.Kind == KindError:
				return nil, f.Error
			case f.Kind != KindStream:
				return f, nil
			case stream != nil:
				if err := stream(f); err != nil {
					return nil, err
				}
			}
		}
	}
}

// Done forgets the call, releasing a Deliver blocked on it. The caller runs
// it once, when it stops listening.
func (w *Waiter) Done() {
	w.p.mu.Lock()
	if w.p.calls[w.id] == w {
		delete(w.p.calls, w.id)
	}
	w.p.mu.Unlock()
	close(w.gone)
}

// Reply builds the frame answering call id with a handler's outcome: err as
// an error frame (a *Error as is, anything else as CodeInternal), otherwise a
// response carrying res.
func Reply(id uint64, res any, err error) *Frame {
	if err == nil {
		var f *Frame
		if f, err = Response(id, res); err == nil {
			return f
		}
	}
	var pe *Error
	if !errors.As(err, &pe) {
		pe = Errorf(CodeInternal, "%v", err)
	}
	return Fail(id, pe)
}

// Streamer sends a call's output as stream frames of at most chunk bytes,
// numbering each channel's frames. It is safe for concurrent use; frames on
// one channel keep their order.
type Streamer struct {
	id    uint64
	chunk int
	send  func(*Frame) error
	mu    sync.Mutex
	seq   map[Channel]uint64
}

// NewStreamer returns a Streamer for call id that writes frames with send.
func NewStreamer(id uint64, chunk int, send func(*Frame) error) *Streamer {
	return &Streamer{id: id, chunk: chunk, send: send, seq: map[Channel]uint64{}}
}

// Stream sends data on channel ch ahead of the call's final response. ctx is
// checked between frames only: cancelling a write midway may cost the
// connection.
func (s *Streamer) Stream(ctx context.Context, ch Channel, data []byte) error {
	for len(data) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := min(len(data), s.chunk)
		s.mu.Lock()
		s.seq[ch]++
		err := s.send(Chunk(s.id, ch, s.seq[ch], data[:n], false))
		s.mu.Unlock()
		if err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

// Writer returns an io.Writer that streams to channel ch. After a failed
// write it keeps returning that error.
func (s *Streamer) Writer(ctx context.Context, ch Channel) io.Writer {
	return &streamWriter{s: s, ctx: ctx, ch: ch}
}

type streamWriter struct {
	s   *Streamer
	ctx context.Context
	ch  Channel
	err error
}

func (w *streamWriter) Write(p []byte) (int, error) {
	if w.err == nil {
		w.err = w.s.Stream(w.ctx, w.ch, p)
	}
	if w.err != nil {
		return 0, w.err
	}
	return len(p), nil
}
