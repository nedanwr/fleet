package plane

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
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
	done     chan struct{} // closed when serve returns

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
			s.handle(f)
		case proto.KindPong, proto.KindResponse, proto.KindError, proto.KindStream, proto.KindCancel:
			// The plane opens no calls yet (Phase 3 adds exec and friends).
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

func (s *session) handle(f *proto.Frame) {
	var (
		result any
		perr   *proto.Error
	)
	switch f.Method {
	case gateway.MethodProfile:
		perr = s.setProfile(f.Body)
	case gateway.MethodRotateKey:
		perr = s.rotateKey(f.Body)
	default:
		perr = proto.Errorf(proto.CodeUnsupported, "unknown method %q", f.Method)
	}
	if perr != nil {
		s.send(proto.Fail(f.ID, perr))
		return
	}
	res, err := proto.Response(f.ID, result)
	if err != nil {
		s.send(proto.Fail(f.ID, proto.Errorf(proto.CodeInternal, "%v", err)))
		return
	}
	s.send(res)
}

func (s *session) setProfile(body json.RawMessage) *proto.Error {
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

func (s *session) rotateKey(body json.RawMessage) *proto.Error {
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
