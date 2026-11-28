package node

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/keys"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/transport"
	"github.com/nedanwr/fleet/internal/version"
)

// ErrRejected wraps a handshake the plane refused: unknown or revoked node,
// wrong key, wrong Tailscale device or a stale clock.
var ErrRejected = errors.New("plane rejected the handshake")

// ErrBadPlane means the plane failed to prove it holds the key pinned at
// pairing. The node never talks to such a plane.
var ErrBadPlane = errors.New("plane failed verification")

// Client keeps a node connected to its plane.
type Client struct {
	State      State
	Logger     *slog.Logger  // defaults to slog.Default()
	HTTPClient *http.Client  // for the WebSocket dial; defaults to http.DefaultClient
	MinBackoff time.Duration // first retry delay, default 1s
	MaxBackoff time.Duration // retry delay cap, default 1m
	// PingInterval overrides gateway.PingInterval (tests).
	PingInterval time.Duration
	// OnConnect, if set, is called after each successful handshake.
	OnConnect func(*Session)
}

func (c *Client) log() *slog.Logger {
	if c.Logger != nil {
		return c.Logger
	}
	return slog.Default()
}

// Run connects and stays connected, reconnecting with exponential backoff
// and jitter, until ctx is cancelled. It returns early only if the node is
// not paired.
func (c *Client) Run(ctx context.Context) error {
	b := backoff{min: c.MinBackoff, max: c.MaxBackoff}
	log := c.log()
	for {
		s, err := c.Dial(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(err, ErrNotPaired) {
				return err
			}
			d := b.next()
			log.Warn("connect failed", "err", err, "retry_in", d.Round(100*time.Millisecond))
			if !sleep(ctx, d) {
				return nil
			}
			continue
		}
		b.reset()
		log.Info("connected to plane", "node", s.cfg.NodeID, "plane", s.cfg.PlaneURL, "protocol", s.version)
		if c.OnConnect != nil {
			c.OnConnect(s)
		}
		go func() {
			cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			if err := s.Call(cctx, gateway.MethodProfile, CollectProfile(), nil); err != nil {
				log.Warn("sending profile", "err", err)
			}
		}()

		select {
		case <-ctx.Done():
			s.Close()
			return nil
		case <-s.Done():
		}
		err = s.Err()
		if websocket.CloseStatus(err) == gateway.CloseRevoked {
			log.Error("plane revoked this node; pair it again to reconnect")
		} else {
			log.Warn("disconnected from plane", "err", err)
		}
		d := b.next()
		log.Info("reconnecting", "in", d.Round(100*time.Millisecond))
		if !sleep(ctx, d) {
			return nil
		}
	}
}

// Dial connects and authenticates once. If the current key is rejected and a
// rotation was left half-done, it retries with the pending key and promotes it
// on success.
func (c *Client) Dial(ctx context.Context) (*Session, error) {
	cfg, err := c.State.LoadConfig()
	if err != nil {
		return nil, err
	}
	key, err := c.State.LoadKey()
	if err != nil {
		return nil, err
	}
	s, err := c.dial(ctx, cfg, key)
	if errors.Is(err, ErrRejected) {
		if pending, perr := c.State.loadPendingKey(); perr == nil {
			s, perr := c.dial(ctx, cfg, pending)
			if perr == nil {
				if err := c.State.promotePendingKey(); err != nil {
					s.Close()
					return nil, fmt.Errorf("promoting rotated key: %w", err)
				}
				c.log().Info("finished interrupted key rotation", "key", keys.Fingerprint(keys.Public(pending)))
				return s, nil
			}
		}
	}
	return s, err
}

func (c *Client) dial(ctx context.Context, cfg *Config, key ed25519.PrivateKey) (*Session, error) {
	hctx, cancel := context.WithTimeout(ctx, gateway.HandshakeTimeout)
	defer cancel()
	ws, _, err := websocket.Dial(hctx, cfg.PlaneURL+gateway.ConnectPath, &websocket.DialOptions{HTTPClient: c.HTTPClient})
	if err != nil {
		return nil, err
	}
	conn := transport.Wrap(ws)
	v, err := handshake(hctx, conn, cfg, key)
	if err != nil {
		conn.CloseNow() //nolint:errcheck
		return nil, err
	}
	ping := c.PingInterval
	if ping <= 0 {
		ping = gateway.PingInterval
	}
	s := &Session{
		cfg: cfg, key: key, conn: conn, version: v, log: c.log(),
		ids:     proto.NewIDs(proto.RoleNode),
		pending: map[uint64]chan *proto.Frame{},
		done:    make(chan struct{}),
	}
	// The handshake used IDs 1 and 3.
	s.ids.Next()
	s.ids.Next()
	go s.readLoop(ping)
	return s, nil
}

// handshake runs the node side of the exchange described in package gateway.
func handshake(ctx context.Context, conn *transport.Conn, cfg *Config, key ed25519.PrivateKey) (uint16, error) {
	_, v, err := transport.Hello(ctx, conn, proto.LocalHello(proto.RoleNode, version.Version), proto.RolePlane)
	if err != nil {
		return 0, fmt.Errorf("hello: %w", err)
	}
	nonce := gateway.NewNonce()
	var chal gateway.Challenge
	if err := transport.Call(ctx, conn, 1, gateway.MethodBegin, gateway.Begin{NodeID: cfg.NodeID, Nonce: nonce}, &chal); err != nil {
		return 0, rejected(err)
	}
	if chal.PlaneID != cfg.PlaneID {
		return 0, fmt.Errorf("%w: plane ID %q, paired with %q", ErrBadPlane, chal.PlaneID, cfg.PlaneID)
	}
	if len(chal.Nonce) != gateway.NonceSize {
		return 0, fmt.Errorf("%w: bad nonce", ErrBadPlane)
	}
	proof := gateway.Sign(key, time.Now(), func(ts int64) []byte {
		return gateway.NodeProofPayload(chal.Nonce, cfg.NodeID, cfg.PlaneID, ts)
	})
	var theirs gateway.Proof
	if err := transport.Call(ctx, conn, 3, gateway.MethodProve, proof, &theirs); err != nil {
		return 0, rejected(err)
	}
	err = gateway.Verify(cfg.PlanePublicKey, theirs, time.Now(), func(ts int64) []byte {
		return gateway.PlaneProofPayload(nonce, cfg.PlaneID, cfg.NodeID, ts)
	})
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrBadPlane, err)
	}
	return v, nil
}

func rejected(err error) error {
	var pe *proto.Error
	if errors.As(err, &pe) && pe.Code == proto.CodeUnauthorized {
		return fmt.Errorf("%w: %s", ErrRejected, pe.Message)
	}
	return err
}

// Session is one authenticated connection to the plane.
type Session struct {
	cfg     *Config
	key     ed25519.PrivateKey
	conn    *transport.Conn
	version uint16
	log     *slog.Logger
	ids     *proto.IDs

	mu      sync.Mutex
	pending map[uint64]chan *proto.Frame
	err     error
	done    chan struct{}
	once    sync.Once
}

// Done is closed when the session ends.
func (s *Session) Done() <-chan struct{} { return s.done }

// Err reports why the session ended, once Done is closed.
func (s *Session) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// NodeID returns the authenticated node's ID.
func (s *Session) NodeID() string { return s.cfg.NodeID }

// Close ends the session.
func (s *Session) Close() {
	s.conn.Close(websocket.StatusNormalClosure, "") //nolint:errcheck
	<-s.done
}

func (s *Session) finish(err error) {
	s.once.Do(func() {
		s.mu.Lock()
		s.err = err
		for id, ch := range s.pending {
			close(ch)
			delete(s.pending, id)
		}
		s.mu.Unlock()
		s.conn.CloseNow() //nolint:errcheck
		close(s.done)
	})
}

func (s *Session) readLoop(ping time.Duration) {
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		t := time.NewTicker(ping)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				ctx, cancel := context.WithTimeout(context.Background(), ping)
				err := s.conn.Send(ctx, &proto.Frame{Header: proto.Header{Kind: proto.KindPing, ID: s.ids.Next()}})
				cancel()
				if err != nil {
					return // the read side notices
				}
			}
		}
	}()

	for {
		ctx, cancel := context.WithTimeout(context.Background(), 3*ping)
		f, err := s.conn.Recv(ctx)
		cancel()
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				err = errors.New("plane stopped responding")
			}
			s.finish(err)
			return
		}
		switch f.Kind {
		case proto.KindResponse, proto.KindError:
			s.mu.Lock()
			ch := s.pending[f.ID]
			delete(s.pending, f.ID)
			s.mu.Unlock()
			if ch != nil {
				ch <- f
			}
		case proto.KindRequest:
			// Phase 3 adds the node's tools. Until then, refuse politely.
			go s.send(proto.Fail(f.ID, proto.Errorf(proto.CodeUnsupported, "method %q not implemented", f.Method)))
		case proto.KindPing:
			go s.send(&proto.Frame{Header: proto.Header{Kind: proto.KindPong, ID: f.ID}})
		}
	}
}

func (s *Session) send(f *proto.Frame) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s.conn.Send(ctx, f) //nolint:errcheck // a dead connection ends the read loop
}

// Call sends a request to the plane and waits for the answer.
func (s *Session) Call(ctx context.Context, method string, params, result any) error {
	id := s.ids.Next()
	req, err := proto.Request(id, method, params)
	if err != nil {
		return err
	}
	ch := make(chan *proto.Frame, 1)
	s.mu.Lock()
	if s.err != nil {
		s.mu.Unlock()
		return fmt.Errorf("session closed: %w", s.err)
	}
	s.pending[id] = ch
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
	}()
	if err := s.conn.Send(ctx, req); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case f, ok := <-ch:
		if !ok {
			return fmt.Errorf("session closed: %w", s.Err())
		}
		if f.Kind == proto.KindError {
			return f.Error
		}
		if result != nil {
			return f.DecodeBody(result)
		}
		return nil
	}
}

// RotateKey replaces the node's key. The new key is written to a pending file
// first and promoted only after the plane confirms, so an interruption at any
// point leaves a key the plane accepts (see Client.Dial).
func (c *Client) RotateKey(ctx context.Context) (ed25519.PublicKey, error) {
	newKey, err := keys.Generate()
	if err != nil {
		return nil, err
	}
	s, err := c.Dial(ctx)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	newPub := keys.Public(newKey)
	if err := keys.Save(c.State.pendingKeyPath(), newKey); err != nil {
		return nil, err
	}
	req := gateway.RotateKey{
		PublicKey: newPub,
		Sig:       ed25519.Sign(s.key, gateway.RotatePayload(s.cfg.NodeID, s.cfg.PlaneID, newPub)),
	}
	if err := s.Call(ctx, gateway.MethodRotateKey, req, nil); err != nil {
		var pe *proto.Error
		if errors.As(err, &pe) {
			// Definitely refused: the old key is still valid.
			c.State.removePendingKey()
		}
		return nil, fmt.Errorf("plane refused rotation: %w", err)
	}
	if err := c.State.promotePendingKey(); err != nil {
		return nil, err
	}
	return newPub, nil
}

type backoff struct {
	min, max time.Duration
	n        int
}

func (b *backoff) next() time.Duration {
	lo, hi := b.min, b.max
	if lo <= 0 {
		lo = time.Second
	}
	if hi <= 0 {
		hi = time.Minute
	}
	d := lo << min(b.n, 30)
	if d > hi || d <= 0 {
		d = hi
	} else {
		b.n++
	}
	// Equal jitter: somewhere in [d/2, d], so a restarted plane is not hit by
	// every node at once.
	return d/2 + rand.N(d/2+1)
}

func (b *backoff) reset() { b.n = 0 }

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
