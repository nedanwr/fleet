package node

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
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
	HTTPClient *http.Client  // to reach the plane; defaults to http.DefaultClient, and partsClient for parts
	MinBackoff time.Duration // first retry delay, default 1s
	MaxBackoff time.Duration // retry delay cap, default 1m
	// PingInterval overrides gateway.PingInterval (tests).
	PingInterval time.Duration
	// OnConnect, if set, is called after each successful handshake.
	OnConnect func(*Session)
	// Keys supplies the pairing record and signs handshakes. It defaults to
	// LocalKeys{State}; a worker uses its supervisor instead, so it never
	// reads the private key.
	Keys Keys
	// Profile describes this machine to the plane after each handshake,
	// and again whenever it changes. Defaults to CollectProfile.
	Profile func() gateway.Profile
	// ProfileInterval is how often the profile is recomputed to look for
	// changes. Defaults to DefaultProfileInterval.
	ProfileInterval time.Duration
	// MetricsInterval overrides DefaultMetricsInterval (tests).
	MetricsInterval time.Duration
	// Handler answers the plane's calls (the node's tools). Without one,
	// every call is refused as unsupported.
	Handler Handler
}

// DefaultProfileInterval is how often a connected node re-checks its profile.
const DefaultProfileInterval = 5 * time.Minute

func (c *Client) keys() Keys {
	if c.Keys != nil {
		return c.Keys
	}
	return LocalKeys{State: c.State}
}

func (c *Client) profile() gateway.Profile {
	if c.Profile != nil {
		return c.Profile()
	}
	return CollectProfile()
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
	metricsBusy := make(chan struct{}, 1)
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
		up := time.Now()
		log.Info("connected to plane", "node", s.cfg.NodeID, "plane", s.cfg.PlaneURL, "protocol", s.version)
		if c.OnConnect != nil {
			c.OnConnect(s)
		}
		go c.pushProfiles(ctx, s)
		go c.pushMetrics(ctx, s, metricsBusy)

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
		b.reset(time.Since(up))
		d := b.next()
		log.Info("reconnecting", "in", d.Round(100*time.Millisecond))
		if !sleep(ctx, d) {
			return nil
		}
	}
}

// pushProfiles sends the profile once, then again whenever it changes, until
// the session ends.
func (c *Client) pushProfiles(ctx context.Context, s *Session) {
	every := c.ProfileInterval
	if every <= 0 {
		every = DefaultProfileInterval
	}
	var last []byte
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		prof := c.profile()
		if b, err := json.Marshal(prof); err == nil && !bytes.Equal(b, last) {
			cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			err := s.Call(cctx, gateway.MethodProfile, prof, nil)
			cancel()
			if err != nil {
				c.log().Warn("sending profile", "err", err)
			} else {
				if last != nil {
					c.log().Info("profile changed; sent to plane")
				}
				last = b
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-s.Done():
			return
		case <-t.C:
		}
	}
}

// Dial connects and authenticates once. If the current key is rejected and a
// rotation was left half-done, it retries with the pending key and promotes it
// on success.
func (c *Client) Dial(ctx context.Context) (*Session, error) {
	k := c.keys()
	cfg, err := k.Config(ctx)
	if err != nil {
		return nil, err
	}
	s, err := c.dial(ctx, cfg, k, false)
	if errors.Is(err, ErrRejected) {
		s, perr := c.dial(ctx, cfg, k, true)
		if perr == nil {
			if err := k.PromotePendingKey(ctx); err != nil {
				s.Close()
				return nil, fmt.Errorf("promoting rotated key: %w", err)
			}
			c.log().Info("finished interrupted key rotation")
			return s, nil
		}
	}
	return s, err
}

func (c *Client) dial(ctx context.Context, cfg *Config, k Keys, pending bool) (*Session, error) {
	hctx, cancel := context.WithTimeout(ctx, gateway.HandshakeTimeout)
	defer cancel()
	if pending {
		// Check before dialling, so a node with no pending key does not
		// spend a handshake (and a log line on the plane) finding out.
		if ok, err := k.HasPendingKey(hctx); err != nil || !ok {
			return nil, cmp.Or(err, ErrNoPendingKey)
		}
	}
	base := cfg.PlaneURL
	ws, _, err := websocket.Dial(hctx, base+gateway.ConnectPath, &websocket.DialOptions{HTTPClient: c.HTTPClient})
	if plain := tailnetHTTP(cfg.PlaneURL); err != nil && plain != "" && ctx.Err() == nil {
		// Paired while the plane served HTTPS, which may since be off. A
		// fresh timeout, so a dropped HTTPS dial leaves this one its time.
		var fcancel context.CancelFunc
		hctx, fcancel = context.WithTimeout(ctx, gateway.HandshakeTimeout)
		defer fcancel()
		// Never redirected off the tailnet.
		hc := *cmp.Or(c.HTTPClient, http.DefaultClient)
		hc.CheckRedirect = noRedirect
		var ferr error
		if ws, _, ferr = websocket.Dial(hctx, plain+gateway.ConnectPath, &websocket.DialOptions{HTTPClient: &hc}); ferr != nil {
			err = errors.Join(err, ferr)
		} else {
			base, err = plain, nil
		}
	}
	if err != nil {
		return nil, err
	}
	conn := transport.Wrap(ws)
	sign := func(nonce []byte, ts int64) ([]byte, error) { return k.SignProof(hctx, nonce, ts, pending) }
	v, err := handshake(hctx, conn, cfg, sign)
	if err != nil {
		conn.CloseNow() //nolint:errcheck
		return nil, err
	}
	ping := c.PingInterval
	if ping <= 0 {
		ping = gateway.PingInterval
	}
	sctx, scancel := context.WithCancel(context.Background())
	s := &Session{
		cfg: cfg, conn: conn, version: v, log: c.log(),
		base: base, http: cmp.Or(c.HTTPClient, partsClient),
		ids:     proto.NewIDs(proto.RoleNode),
		inbound: map[uint64]*inbound{},
		handler: c.Handler,
		ctx:     sctx,
		cancel:  scancel,
		done:    make(chan struct{}),
	}
	// The handshake used IDs 1 and 3.
	s.ids.Next()
	s.ids.Next()
	go s.readLoop(ping)
	return s, nil
}

// Tailscale's address ranges.
var tailnetPrefixes = []netip.Prefix{netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("fd7a:115c:a1e0::/48")}

// tailnetHTTP is planeURL over HTTP on the default port if it is HTTPS to a
// tailnet name (MagicDNS, *.ts.net) or address, whose traffic the tailnet
// encrypts, and "" otherwise. Every plane serves nodes over HTTP.
func tailnetHTTP(planeURL string) string {
	u, err := url.Parse(planeURL)
	if err != nil || u.Scheme != "https" {
		return ""
	}
	host := u.Hostname()
	if a, err := netip.ParseAddr(host); err == nil {
		if !slices.ContainsFunc(tailnetPrefixes, func(p netip.Prefix) bool { return p.Contains(a) }) {
			return ""
		}
		if a.Is6() {
			host = "[" + host + "]"
		}
	} else if !strings.HasSuffix(strings.TrimSuffix(strings.ToLower(host), "."), ".ts.net") {
		return ""
	}
	return "http://" + host
}

// handshake runs the node side of the exchange described in package gateway.
func handshake(ctx context.Context, conn *transport.Conn, cfg *Config, sign func(nonce []byte, ts int64) ([]byte, error)) (uint16, error) {
	_, v, err := transport.Hello(ctx, conn, proto.LocalHello(proto.RoleNode, version.Version, proto.NodeFeatures()...), proto.RolePlane)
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
	ts := time.Now().Unix()
	sig, err := sign(chal.Nonce, ts)
	if err != nil {
		return 0, fmt.Errorf("signing proof: %w", err)
	}
	proof := gateway.Proof{Time: ts, Sig: sig}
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
	conn    *transport.Conn
	version uint16
	log     *slog.Logger
	ids     *proto.IDs

	handler Handler
	base    string          // the plane's address that worked
	http    *http.Client    // for parts
	ctx     context.Context // ends with the session; parent of inbound calls
	cancel  context.CancelFunc

	pending proto.Pending
	mu      sync.Mutex
	inbound map[uint64]*inbound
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

// Close ends the session.
func (s *Session) Close() {
	s.conn.Close(websocket.StatusNormalClosure, "") //nolint:errcheck
	<-s.done
}

func (s *Session) finish(err error) {
	s.once.Do(func() {
		s.mu.Lock()
		s.err = err
		s.mu.Unlock()
		s.pending.Close(fmt.Errorf("session closed: %w", err))
		s.cancel()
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
			s.pending.Deliver(f, 0)
		case proto.KindRequest:
			s.serveCall(s.ctx, f)
		case proto.KindCancel:
			s.mu.Lock()
			if in := s.inbound[f.ID]; in != nil {
				in.cancel()
			}
			s.mu.Unlock()
		case proto.KindStream:
			s.mu.Lock()
			in := s.inbound[f.ID]
			s.mu.Unlock()
			if in != nil && !in.call.deliver(f) {
				in.cancel()
			}
		case proto.KindPing:
			go s.send(&proto.Frame{Header: proto.Header{Kind: proto.KindPong, ID: f.ID}})
		}
	}
}

// write sends f under the session, never a caller's context: cancelling a
// write midway would close the whole connection.
func (s *Session) write(f *proto.Frame) error {
	ctx, cancel := context.WithTimeout(s.ctx, gateway.IdleTimeout)
	defer cancel()
	return s.conn.Send(ctx, f)
}

func (s *Session) send(f *proto.Frame) {
	s.write(f) //nolint:errcheck // a dead connection ends the read loop
}

// Call sends a request to the plane and waits for the answer.
func (s *Session) Call(ctx context.Context, method string, params, result any) error {
	id := s.ids.Next()
	req, err := proto.Request(id, method, params)
	if err != nil {
		return err
	}
	w, err := s.pending.Open(id, 1, nil)
	if err != nil {
		return err
	}
	defer w.Done()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.write(req); err != nil {
		return err
	}
	f, err := w.Wait(ctx, nil)
	if err == nil && result != nil {
		err = f.DecodeBody(result)
	}
	return err
}

// RotateKey replaces the node's key. The new key is written to a pending file
// first and promoted only after the plane confirms, so an interruption at any
// point leaves a key the plane accepts (see Client.Dial).
//
// It needs the key itself, so it uses the state directory directly and only
// works where that is readable (as root, or for an unsupervised node).
func (c *Client) RotateKey(ctx context.Context) (ed25519.PublicKey, error) {
	newKey, err := keys.Generate()
	if err != nil {
		return nil, err
	}
	local := *c
	local.Keys = LocalKeys{State: c.State}
	s, err := local.Dial(ctx)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	oldKey, err := c.State.LoadKey() // after Dial, which may have promoted a pending key
	if err != nil {
		return nil, err
	}
	newPub := keys.Public(newKey)
	if err := keys.Save(c.State.PendingKeyPath(), newKey); err != nil {
		return nil, err
	}
	req := gateway.RotateKey{
		PublicKey: newPub,
		Sig:       ed25519.Sign(oldKey, gateway.RotatePayload(s.cfg.NodeID, s.cfg.PlaneID, newPub)),
	}
	if err := s.Call(ctx, gateway.MethodRotateKey, req, nil); err != nil {
		var pe *proto.Error
		if errors.As(err, &pe) {
			// Definitely refused: the old key is still valid.
			c.State.RemovePendingKey()
		}
		return nil, fmt.Errorf("plane refused rotation: %w", err)
	}
	if err := c.State.PromotePendingKey(); err != nil {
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

// reset forgets past failures, but only after a session that outlived the
// delay cap (at most a minute), so a plane that accepts and then drops
// connections still gets backed-off retries.
func (b *backoff) reset(up time.Duration) {
	stable := b.max
	if stable <= 0 || stable > time.Minute {
		stable = time.Minute
	}
	if up >= stable {
		b.n = 0
	}
}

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
