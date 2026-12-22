package plane

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/keys"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/store"
	"github.com/nedanwr/fleet/internal/transport"
)

// session is one authenticated node connection.
type session struct {
	plane    *Plane
	conn     *transport.Conn
	nodeID   string
	peer     Peer
	since    time.Time
	software string
	// hello is the node's hello: its protocol range and the features it
	// advertises (proto.Feature*); proto is the negotiated version.
	hello proto.Hello
	proto uint16
	done  chan struct{} // closed when serve returns
	ids   *proto.IDs

	pending proto.Pending // calls the plane opened on the node
	// lastMetrics is when the node's last sample was taken; only the reader
	// touches it.
	lastMetrics time.Time

	mu     sync.Mutex
	why    string // why the session ended, if the plane ended it
	closed bool
}

// close ends the session from the plane side. It does not wait; receive from
// s.done for that.
func (s *session) close(code websocket.StatusCode, why string) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed, s.why = true, why
	s.mu.Unlock()
	go s.conn.Close(code, why) //nolint:errcheck // serve sees the close
}

func (s *session) reason() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.why
}

func (s *session) setReason(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.why == "" {
		s.why = err.Error()
	}
}

func (s *session) serve() {
	defer close(s.done)
	defer s.plane.unregister(s)
	defer s.conn.CloseNow() //nolint:errcheck
	// Secret lookups hit the database, so they run off the reader, 4 at a
	// time with up to 64 waiting their turn, and stop when the session ends.
	sctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	defer wg.Wait()
	// Before waiting for lookups, which may be stuck in the database.
	defer func() {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		s.pending.Close(&proto.Error{Code: proto.CodeUnavailable, Retryable: true,
			Message: fmt.Sprintf("node %s disconnected during the call", s.nodeID)})
	}()
	defer cancel()
	sem, queued := make(chan struct{}, 4), make(chan struct{}, 64)

	for {
		ctx, cancel := context.WithTimeout(context.Background(), gateway.IdleTimeout)
		f, err := s.conn.Recv(ctx)
		cancel()
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				err = errors.New("idle timeout")
			} else if st := websocket.CloseStatus(err); st != -1 {
				err = fmt.Errorf("closed by node (%d)", st)
			}
			s.setReason(err)
			return
		}
		switch f.Kind {
		case proto.KindPing:
			s.send(&proto.Frame{Header: proto.Header{Kind: proto.KindPong, ID: f.ID}})
		case proto.KindRequest:
			if f.Method != gateway.MethodSecrets {
				s.handle(sctx, f)
				break
			}
			select {
			case queued <- struct{}{}:
			default:
				s.send(proto.Fail(f.ID, proto.Errorf(proto.CodeUnavailable, "too many secret lookups waiting")))
				continue
			}
			wg.Go(func() {
				defer func() { <-queued }()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
					s.handle(sctx, f)
				case <-sctx.Done():
				}
			})
		case proto.KindResponse, proto.KindError, proto.KindStream:
			// A caller that stops reading has its call aborted alone.
			if proto.OpenedBy(f.ID) == proto.RolePlane && !s.pending.Deliver(f, gateway.StallTimeout) {
				go s.send(&proto.Frame{Header: proto.Header{Kind: proto.KindCancel, ID: f.ID}})
			}
		case proto.KindPong, proto.KindCancel:
			// The node opens no long calls the plane could cancel.
		default:
			s.setReason(fmt.Errorf("unexpected %s frame", f.Kind))
			return
		}
	}
}

func (s *session) send(f *proto.Frame) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.conn.Send(ctx, f); err != nil {
		s.plane.log.Debug("send failed", "node", s.nodeID, "err", err)
	}
}

func (s *session) handle(ctx context.Context, f *proto.Frame) {
	var (
		result any
		err    error
	)
	switch f.Method {
	case gateway.MethodProfile:
		err = s.setProfile(f.Body)
	case gateway.MethodRotateKey:
		err = s.rotateKey(f.Body)
	case gateway.MethodSecrets:
		result, err = s.resolveSecrets(ctx, f.Body)
	case gateway.MethodMetrics:
		err = s.putMetrics(f.Body)
	default:
		err = proto.Errorf(proto.CodeUnsupported, "unknown method %q", f.Method)
	}
	res := proto.Reply(f.ID, result, err)
	if len(res.Body) > proto.MaxBody {
		// Too big for one frame; fail the call rather than drop the reply.
		res = proto.Fail(f.ID, proto.Errorf(proto.CodeInternal, "%s result is %d bytes, over the %d-byte limit; split the request",
			f.Method, len(res.Body), proto.MaxBody))
	}
	s.send(res)
}

func (s *session) setProfile(body json.RawMessage) error {
	var prof gateway.Profile
	if err := json.Unmarshal(body, &prof); err != nil {
		return proto.Errorf(proto.CodeBadRequest, "bad profile: %v", err)
	}
	data, _ := json.Marshal(prof) // normalise: drop unknown fields
	if err := s.plane.store.SetProfile(context.Background(), s.nodeID, prof.Hostname, data, s.plane.now()); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return &proto.Error{Code: proto.CodeNotFound, Message: "node revoked"}
		}
		s.plane.log.Error("storing profile", "node", s.nodeID, "err", err)
		return proto.Errorf(proto.CodeInternal, "storing profile failed")
	}
	s.plane.log.Debug("profile updated", "node", s.nodeID, "hostname", prof.Hostname, "os", prof.OS, "arch", prof.Arch)
	return nil
}

func (s *session) rotateKey(body json.RawMessage) error {
	var req gateway.RotateKey
	if err := json.Unmarshal(body, &req); err != nil {
		return proto.Errorf(proto.CodeBadRequest, "bad request: %v", err)
	}
	newPub, err := keys.ParsePublic(req.PublicKey)
	if err != nil {
		return proto.Errorf(proto.CodeBadRequest, "%v", err)
	}
	ctx := context.Background()
	node, err := s.plane.store.Node(ctx, s.nodeID)
	if err != nil {
		return &proto.Error{Code: proto.CodeNotFound, Message: "node revoked"}
	}
	if !ed25519.Verify(node.PublicKey, gateway.RotatePayload(s.nodeID, s.plane.id, newPub), req.Sig) {
		s.plane.log.Warn("key rotation rejected: bad signature", "node", s.nodeID)
		return &proto.Error{Code: proto.CodeUnauthorized, Message: "rotation not signed by the current key"}
	}
	if newPub.Equal(node.PublicKey) {
		return &proto.Error{Code: proto.CodeBadRequest, Message: "new key equals the current key"}
	}
	if err := s.plane.store.RotateKey(ctx, s.nodeID, node.PublicKey, newPub, s.plane.now()); err != nil {
		s.plane.log.Error("key rotation", "node", s.nodeID, "err", err)
		return proto.Errorf(proto.CodeInternal, "rotation failed")
	}
	s.plane.log.Info("node key rotated", "node", s.nodeID,
		"old", keys.Fingerprint(node.PublicKey), "new", keys.Fingerprint(newPub))
	return nil
}

// StreamFunc receives a call's stream frames in order.
type StreamFunc func(ch proto.Channel, data []byte)

// inputChunk bounds the stream frames the plane sends.
const inputChunk = 256 << 10

// call sends a request to the node and waits for the result, decoding it
// into result and passing stream frames to stream. If input is non-nil it is
// streamed to the node on proto.ChannelData after the request. If ctx ends
// first, the call is cancelled on the node.
func (s *session) call(ctx context.Context, method string, params any, input io.Reader, stream StreamFunc, result any) error {
	id := s.ids.Next()
	req, err := proto.Request(id, method, params)
	if err != nil {
		return err
	}
	ictx, stopInput := context.WithCancel(ctx)
	defer stopInput()
	// Under s.mu, so a call cannot slip in once close has begun.
	s.mu.Lock()
	var w *proto.Waiter
	if !s.closed {
		w, _ = s.pending.Open(id, 64, stopInput)
	}
	s.mu.Unlock()
	if w == nil {
		return nodeOffline(s.nodeID)
	}
	defer w.Done()
	if err := ctx.Err(); err != nil {
		return err
	}
	// Not under ctx: cancelling mid-write would close the whole connection.
	wctx, wcancel := context.WithTimeout(context.Background(), gateway.IdleTimeout)
	err = s.conn.Send(wctx, req)
	wcancel()
	if err != nil {
		return err
	}
	if input != nil {
		go s.sendInput(ictx, id, input)
	}
	var big []byte // a result sent on proto.ChannelResult
	f, err := w.Wait(ctx, func(f *proto.Frame) error {
		if f.Channel != proto.ChannelResult {
			if stream != nil {
				stream(f.Channel, f.Payload)
			}
		} else if big = append(big, f.Payload...); len(big) > proto.MaxResult {
			return proto.Errorf(proto.CodeInternal, "node result exceeds %d bytes", proto.MaxResult)
		}
		return nil
	})
	if err != nil {
		if ctx.Err() != nil {
			cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			s.conn.Send(cctx, &proto.Frame{Header: proto.Header{Kind: proto.KindCancel, ID: id}}) //nolint:errcheck
			cancel()
		}
		return err
	}
	body := f.Body
	if len(body) == 0 {
		body = big
	}
	if result == nil || len(body) == 0 {
		return nil
	}
	return json.Unmarshal(body, result)
}

// sendInput streams r to the node until ctx ends, a frame per read, as the
// node may be waiting for what r has. ctx is checked between reads and writes
// only: cancelling a write midway would close the connection.
func (s *session) sendInput(ctx context.Context, id uint64, r io.Reader) {
	buf := make([]byte, inputChunk)
	for seq := uint64(1); ctx.Err() == nil; seq++ {
		n, err := io.ReadAtLeast(r, buf, 1)
		if ctx.Err() != nil {
			return
		}
		wctx, cancel := context.WithTimeout(context.Background(), gateway.IdleTimeout)
		serr := s.conn.Send(wctx, proto.Chunk(id, proto.ChannelData, seq, buf[:n], err != nil))
		cancel()
		if serr != nil || err != nil {
			return
		}
	}
}

func nodeOffline(id string) *proto.Error {
	return &proto.Error{Code: proto.CodeUnavailable, Retryable: true, Message: fmt.Sprintf("node %s is offline", id)}
}
