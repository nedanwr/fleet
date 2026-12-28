package plane_test

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/keys"
	"github.com/nedanwr/fleet/internal/node"
	"github.com/nedanwr/fleet/internal/plane"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/store"
	"github.com/nedanwr/fleet/internal/transport"
	"github.com/nedanwr/fleet/internal/version"
)

// device fakes Tailscale WhoIs: every connection appears to come from the
// device currently set, or the one in conns for its remote address, signed in
// as login (default owner@example.com), at addrs.
type device struct {
	id, login, addrs atomic.Value
	conns            sync.Map
}

var elsewhere = []netip.Addr{netip.MustParseAddr("192.0.2.1")} // TEST-NET-1: no machine's own

func (d *device) set(id string) { d.id.Store(id) }

func (d *device) WhoIs(_ context.Context, addr string) (plane.Peer, error) {
	id, _ := d.id.Load().(string)
	if v, ok := d.conns.Load(addr); ok {
		id = v.(string)
	}
	if id == "" {
		return plane.Peer{}, errors.New("not on tailnet")
	}
	login, _ := d.login.Load().(string)
	addrs, _ := d.addrs.Load().([]netip.Addr)
	return plane.Peer{NodeID: id, Name: "dev-" + id, Login: cmp.Or(login, "owner@example.com"), Addrs: addrs}, nil
}

func quietLogger() *slog.Logger {
	if testing.Verbose() {
		return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// harness runs a plane on a fixed loopback address so it can be restarted
// in place.
type harness struct {
	t      *testing.T
	dir    string
	key    ed25519.PrivateKey
	dev    *device
	addr   string
	st     *store.Store
	p      *plane.Plane
	srv    *http.Server
	served chan struct{}
	// extra configures the plane; URL is filled in with the harness's own
	// address when withURL is set.
	extra   plane.Config
	withURL bool
	// streamCap, if set, is the head and tail kept of each output stream
	// on nodes from startNode.
	streamCap int
}

func newHarness(t *testing.T) *harness { return startHarness(t, plane.Config{}, false) }

func startHarness(t *testing.T, extra plane.Config, withURL bool) *harness {
	t.Helper()
	key, _ := keys.Generate()
	h := &harness{t: t, dir: t.TempDir(), key: key, dev: &device{}, extra: extra, withURL: withURL}
	h.dev.set("ts-1")
	h.dev.addrs.Store(elsewhere)
	h.start()
	t.Cleanup(h.stop)
	return h
}

func (h *harness) url() string { return "http://" + h.addr }

func (h *harness) start() {
	h.t.Helper()
	st, err := store.Open(filepath.Join(h.dir, "plane.db"))
	if err != nil {
		h.t.Fatal(err)
	}
	addr := h.addr
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	var ln net.Listener
	for i := 0; i < 50; i++ { // the old socket may linger briefly
		if ln, err = net.Listen("tcp", addr); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		h.t.Fatal(err)
	}
	h.addr = ln.Addr().String()
	h.st = st
	cfg := h.extra
	cfg.Store, cfg.Key, cfg.Identity, cfg.Logger = st, h.key, h.dev, cmp.Or(cfg.Logger, quietLogger())
	if h.withURL {
		cfg.URL = h.url()
	}
	h.p = plane.New(cfg)
	h.srv = &http.Server{Handler: h.p.Handler()}
	h.served = make(chan struct{})
	go func() { h.srv.Serve(ln); close(h.served) }()
}

func (h *harness) stop() {
	if h.srv == nil {
		return
	}
	h.p.Close()
	h.srv.Close()
	<-h.served
	h.st.Close()
	h.srv = nil
}

func (h *harness) token() string {
	h.t.Helper()
	tok, _, err := h.p.IssueToken(context.Background(), 0)
	if err != nil {
		h.t.Fatal(err)
	}
	return tok
}

// pair pairs a fresh node state directory from the current device.
func (h *harness) pair() (node.State, *node.Config) {
	h.t.Helper()
	st := newState(h.t)
	cfg, err := node.Pair(context.Background(), st, h.url(), h.token(), nil)
	if err != nil {
		h.t.Fatal(err)
	}
	return st, cfg
}

func (h *harness) client(st node.State) *node.Client {
	return &node.Client{State: st, Logger: quietLogger(), MinBackoff: 20 * time.Millisecond, MaxBackoff: 200 * time.Millisecond}
}

// newState is a node state directory that does not exist yet: elevated on
// Windows, Pair refuses an existing one that it did not create.
func newState(t *testing.T) node.State {
	return node.State{Dir: filepath.Join(t.TempDir(), "state")}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func dial(t *testing.T, c *node.Client) (*node.Session, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return c.Dial(ctx)
}

func TestPairSurviveRestartRevoke(t *testing.T) {
	h := newHarness(t)
	st, cfg := h.pair()
	if cfg.PlaneID != h.p.ID() {
		t.Fatalf("plane id %q, want %q", cfg.PlaneID, h.p.ID())
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var connects atomic.Int32
	c := h.client(st)
	c.OnConnect = func(*node.Session) { connects.Add(1) }
	// The plane's tailnet name, with HTTPS switched off. h.start keeps the
	// address but rewrites the field.
	planeAddr := h.addr
	c.HTTPClient = &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		switch addr {
		case "fleet.example.ts.net:443":
			return nil, errors.New("connection refused")
		case "fleet.example.ts.net:80":
			addr = planeAddr
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}}}
	runDone := make(chan error, 1)
	go func() { runDone <- c.Run(ctx) }()

	waitFor(t, "node online", func() bool { return h.p.Online(cfg.NodeID) })
	waitFor(t, "profile stored", func() bool {
		ns, _ := h.p.Nodes(context.Background())
		return len(ns) == 1 && ns[0].Online && len(ns[0].Profile) > 0 && !ns[0].LastSeen.IsZero()
	})

	// Paired by a beta.5 plane that served HTTPS: once HTTPS is off, the
	// node falls back to HTTP on the same name.
	cfg.PlaneURL = "https://fleet.example.ts.net:443"
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	// Plane restart: same key and database, fresh process state.
	h.stop()
	h.start()
	waitFor(t, "node back online after plane restart", func() bool { return h.p.Online(cfg.NodeID) })
	waitFor(t, "second connect", func() bool { return connects.Load() == 2 })

	// Revocation drops the live session and blocks reconnects.
	if err := h.p.Revoke(context.Background(), cfg.NodeID); err != nil {
		t.Fatal(err)
	}
	if h.p.Online(cfg.NodeID) {
		t.Fatal("still online after revoke")
	}
	time.Sleep(500 * time.Millisecond) // several backoff periods
	if h.p.Online(cfg.NodeID) || connects.Load() != 2 {
		t.Fatalf("revoked node reconnected (connects=%d)", connects.Load())
	}
	if _, err := dial(t, c); !errors.Is(err, node.ErrRejected) {
		t.Fatalf("revoked dial: got %v, want ErrRejected", err)
	}
	if err := h.p.Revoke(context.Background(), cfg.NodeID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("double revoke: %v", err)
	}

	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func TestJoinTokenSingleUse(t *testing.T) {
	h := newHarness(t)
	tok := h.token()
	if _, err := node.Pair(context.Background(), newState(t), h.url(), tok, nil); err != nil {
		t.Fatal(err)
	}
	h.dev.set("ts-2")
	if _, err := node.Pair(context.Background(), newState(t), h.url(), tok, nil); err == nil {
		t.Fatal("token accepted twice")
	}
	if _, err := node.Pair(context.Background(), newState(t), h.url(), "fleet_jt_bogus", nil); err == nil {
		t.Fatal("bogus token accepted")
	}
	// Same device cannot pair twice, even with a fresh token.
	h.dev.set("ts-1")
	if _, err := node.Pair(context.Background(), newState(t), h.url(), h.token(), nil); err == nil {
		t.Fatal("device paired twice")
	}
	// Off-tailnet callers are refused outright.
	h.dev.set("")
	if _, err := node.Pair(context.Background(), newState(t), h.url(), h.token(), nil); err == nil {
		t.Fatal("off-tailnet pairing accepted")
	}
}

// TestJoinTokenRace races concurrent pairings on one fresh token: exactly one
// wins, every other is refused for the token (not the device, which would
// mean the token was consumed twice), and the token stays spent.
func TestJoinTokenRace(t *testing.T) {
	const n = 8
	h := newHarness(t)
	tok := h.token()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	start := make(chan struct{})
	cfgs := make([]*node.Config, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		st := newState(t)
		wg.Go(func() {
			<-start
			cfgs[i], errs[i] = node.Pair(ctx, st, h.url(), tok, nil)
		})
	}
	close(start)
	wg.Wait()

	var winner *node.Config
	for i, err := range errs {
		switch {
		case err == nil && winner != nil:
			t.Fatal("token accepted more than once")
		case err == nil:
			winner = cfgs[i]
		case !strings.Contains(err.Error(), "join token is invalid"):
			t.Errorf("attempt %d: %v, want token refusal", i, err)
		}
	}
	if winner == nil {
		t.Fatal("no attempt succeeded")
	}
	if ns, err := h.p.Nodes(ctx); err != nil || len(ns) != 1 || ns[0].ID != winner.NodeID {
		t.Fatalf("store holds %+v (err %v), want only node %s", ns, err, winner.NodeID)
	}

	// A different device cannot reuse the spent token either.
	h.dev.set("ts-2")
	if _, err := node.Pair(ctx, newState(t), h.url(), tok, nil); err == nil || !strings.Contains(err.Error(), "join token is invalid") {
		t.Fatalf("reuse after race: %v, want token refusal", err)
	}
}

type logLines chan string

func (l logLines) Write(b []byte) (int, error) { l <- string(b); return len(b), nil }

func TestWrongDeviceRejected(t *testing.T) {
	logs := make(logLines, 100)
	h := startHarness(t, plane.Config{Logger: slog.New(slog.NewTextHandler(logs, nil))}, false)
	st, cfg := h.pair()
	c := h.client(st)

	// A copied key on another Tailscale device fails.
	h.dev.set("ts-other")
	if _, err := dial(t, c); !errors.Is(err, node.ErrRejected) || !strings.Contains(err.Error(), "dev-ts-other") {
		t.Fatalf("wrong device: got %v, want ErrRejected naming the device", err)
	}
	if h.p.Online(cfg.NodeID) {
		t.Fatal("wrong device came online")
	}
	for !strings.Contains(recv(t, logs), "handshake rejected") {
	}
	attempt := func(nodeID, level string) string {
		_, err := beginRaw(t, h, nodeID, gateway.NewNonce())
		line := recv(t, logs)
		if !isUnauthorized(err) || !strings.Contains(line, "level="+level) {
			t.Fatalf("got %v, want unauthorized and %s in the log: %s", err, level, line)
		}
		return err.Error()
	}
	// The peer learns its own name, and not whether the node exists.
	wrong, unknown := attempt(cfg.NodeID, "WARN"), attempt("n-doesnotexist", "WARN")
	if !strings.Contains(wrong, "dev-ts-other") || wrong != unknown {
		t.Fatalf("wrong device: %s; unknown node: %s", wrong, unknown)
	}
	// Through the plane's own machine only the wrong device is no warning.
	h.dev.addrs.Store([]netip.Addr{netip.MustParseAddr("127.0.0.1")})
	attempt(cfg.NodeID, "INFO")
	attempt("n-doesnotexist", "WARN")
	h.dev.set("ts-1")
	s, err := dial(t, c)
	if err != nil {
		t.Fatalf("right device: %v", err)
	}
	s.Close()
}

func TestWrongKeyRejected(t *testing.T) {
	h := newHarness(t)
	st, _ := h.pair()
	// The right device without the right key fails.
	other, _ := keys.Generate()
	if err := keys.Save(st.KeyPath(), other); err != nil {
		t.Fatal(err)
	}
	if _, err := dial(t, h.client(st)); !errors.Is(err, node.ErrRejected) {
		t.Fatalf("wrong key: got %v, want ErrRejected", err)
	}
}

// rawHandshake drives the node side by hand so tests can tamper with it.
type rawHandshake struct {
	conn  *transport.Conn
	nonce []byte
	chal  gateway.Challenge
}

func beginRaw(t *testing.T, h *harness, nodeID string, nonce []byte) (*rawHandshake, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, h.url()+gateway.ConnectPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := &rawHandshake{conn: transport.Wrap(ws), nonce: nonce}
	t.Cleanup(func() { r.conn.CloseNow() })
	if _, _, err := transport.Hello(ctx, r.conn, proto.LocalHello(proto.RoleNode, version.Version), proto.RolePlane); err != nil {
		t.Fatal(err)
	}
	err = transport.Call(ctx, r.conn, 1, gateway.MethodBegin, gateway.Begin{NodeID: nodeID, Nonce: nonce}, &r.chal)
	return r, err
}

func (r *rawHandshake) prove(p gateway.Proof) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var theirs gateway.Proof
	return transport.Call(ctx, r.conn, 3, gateway.MethodProve, p, &theirs)
}

func isUnauthorized(err error) bool {
	var pe *proto.Error
	return errors.As(err, &pe) && pe.Code == proto.CodeUnauthorized
}

func TestReplayAndForgeryRejected(t *testing.T) {
	h := newHarness(t)
	st, cfg := h.pair()
	key, err := st.LoadKey()
	if err != nil {
		t.Fatal(err)
	}
	sign := func(chal gateway.Challenge, at time.Time) gateway.Proof {
		return gateway.Sign(key, at, func(ts int64) []byte {
			return gateway.NodeProofPayload(chal.Nonce, cfg.NodeID, cfg.PlaneID, ts)
		})
	}

	// A legitimate raw handshake succeeds; keep its proof.
	r1, err := beginRaw(t, h, cfg.NodeID, gateway.NewNonce())
	if err != nil {
		t.Fatal(err)
	}
	captured := sign(r1.chal, time.Now())
	if err := r1.prove(captured); err != nil {
		t.Fatalf("legit proof rejected: %v", err)
	}

	t.Run("replayed proof", func(t *testing.T) {
		r, err := beginRaw(t, h, cfg.NodeID, gateway.NewNonce())
		if err != nil {
			t.Fatal(err)
		}
		if err := r.prove(captured); !isUnauthorized(err) {
			t.Fatalf("got %v, want unauthorized", err)
		}
	})
	t.Run("replayed nonce", func(t *testing.T) {
		if _, err := beginRaw(t, h, cfg.NodeID, r1.nonce); !isUnauthorized(err) {
			t.Fatalf("got %v, want unauthorized", err)
		}
	})
	t.Run("wrong signature", func(t *testing.T) {
		r, err := beginRaw(t, h, cfg.NodeID, gateway.NewNonce())
		if err != nil {
			t.Fatal(err)
		}
		p := sign(r.chal, time.Now())
		p.Sig[0] ^= 0xff
		if err := r.prove(p); !isUnauthorized(err) {
			t.Fatalf("got %v, want unauthorized", err)
		}
	})
	t.Run("stale timestamp", func(t *testing.T) {
		r, err := beginRaw(t, h, cfg.NodeID, gateway.NewNonce())
		if err != nil {
			t.Fatal(err)
		}
		if err := r.prove(sign(r.chal, time.Now().Add(-2*gateway.ClockSkew))); !isUnauthorized(err) {
			t.Fatalf("got %v, want unauthorized", err)
		}
	})
	t.Run("unknown node", func(t *testing.T) {
		if _, err := beginRaw(t, h, "n-doesnotexist", gateway.NewNonce()); !isUnauthorized(err) {
			t.Fatalf("got %v, want unauthorized", err)
		}
	})
}

func TestImpostorPlaneRejected(t *testing.T) {
	h := newHarness(t)
	st, _ := h.pair()

	// Same database (so the node record exists) but a different plane key.
	h.stop()
	h.key, _ = keys.Generate()
	h.start()
	if _, err := dial(t, h.client(st)); !errors.Is(err, node.ErrBadPlane) {
		t.Fatalf("impostor plane: got %v, want ErrBadPlane", err)
	}
}

func TestNewerConnectionReplacesOlder(t *testing.T) {
	h := newHarness(t)
	st, cfg := h.pair()
	c := h.client(st)
	s1, err := dial(t, c)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := dial(t, c)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	select {
	case <-s1.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("old session not closed")
	}
	if websocket.CloseStatus(s1.Err()) != gateway.CloseReplaced {
		t.Fatalf("old session ended with %v", s1.Err())
	}
	if !h.p.Online(cfg.NodeID) {
		t.Fatal("node offline after replacement")
	}
}

func TestRotateKey(t *testing.T) {
	h := newHarness(t)
	st, _ := h.pair()
	oldKey, _ := st.LoadKey()
	c := h.client(st)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	newPub, err := c.RotateKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cur, _ := st.LoadKey()
	if !keys.Public(cur).Equal(newPub) {
		t.Fatal("new key not saved")
	}
	s, err := dial(t, c)
	if err != nil {
		t.Fatalf("dial with rotated key: %v", err)
	}
	s.Close()

	// The old key no longer works.
	if err := keys.Save(st.KeyPath(), oldKey); err != nil {
		t.Fatal(err)
	}
	if _, err := dial(t, c); !errors.Is(err, node.ErrRejected) {
		t.Fatalf("old key after rotation: got %v, want ErrRejected", err)
	}
}

func TestInterruptedRotationRecovers(t *testing.T) {
	h := newHarness(t)
	st, cfg := h.pair()
	ctx := context.Background()

	// Simulate: plane accepted the new key but the node crashed before
	// promoting node.key.new.
	n, _ := h.st.Node(ctx, cfg.NodeID)
	pending, _ := keys.Generate()
	if err := keys.Save(filepath.Join(st.Dir, "node.key.new"), pending); err != nil {
		t.Fatal(err)
	}
	if err := h.st.RotateKey(ctx, cfg.NodeID, n.PublicKey, keys.Public(pending), time.Now()); err != nil {
		t.Fatal(err)
	}
	s, err := dial(t, h.client(st))
	if err != nil {
		t.Fatalf("dial after interrupted rotation: %v", err)
	}
	s.Close()
	cur, _ := st.LoadKey()
	if !cur.Equal(pending) {
		t.Fatal("pending key not promoted")
	}
}

func TestAdminSocket(t *testing.T) {
	h := newHarness(t)
	dir, err := os.MkdirTemp("", "fl") // short path: Unix socket paths are limited
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "plane.sock")
	ln, err := plane.ListenAdmin(sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h.p.AdminHandler()}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); srv.Serve(ln) }()
	defer func() { srv.Close(); wg.Wait() }()

	if _, err := plane.ListenAdmin(sock); err == nil {
		t.Fatal("second plane allowed on the same socket")
	}

	ctx := context.Background()
	ac := plane.NewAdminClient(sock)
	tok, err := ac.Token(ctx, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if time.Until(tok.ExpiresAt) > 5*time.Minute {
		t.Fatalf("ttl ignored: %v", tok.ExpiresAt)
	}
	cfg, err := node.Pair(ctx, newState(t), h.url(), tok.Token, nil)
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := ac.Nodes(ctx)
	if err != nil || len(nodes) != 1 || nodes[0].ID != cfg.NodeID || nodes[0].Online {
		t.Fatalf("Nodes: %+v %v", nodes, err)
	}
	if err := ac.Revoke(ctx, cfg.NodeID); err != nil {
		t.Fatal(err)
	}
	if err := ac.Revoke(ctx, cfg.NodeID); err == nil {
		t.Fatal("revoking a missing node succeeded")
	}
}

// zeros is endless input that closes full once the node's input queue (16
// frames) must be full and its read loop waiting on it.
type zeros struct {
	n    *atomic.Int32
	full chan struct{}
}

func (z zeros) Read(p []byte) (int, error) {
	if z.n.Add(1) == 20 {
		close(z.full)
	}
	clear(p)
	return len(p), nil
}

// A call whose consumer stops reading its stream, on either side, is aborted
// alone; other calls on the connection keep working.
func TestStalledStreamDoesNotBlockSession(t *testing.T) {
	old := gateway.StallTimeout
	gateway.StallTimeout = 100 * time.Millisecond
	defer func() { gateway.StallTimeout = old }()

	h := newHarness(t)
	st, cfg := h.pair()
	c := h.client(st)
	sunk := make(chan struct{})
	c.Handler = func(ctx context.Context, call *node.Call) (any, error) {
		switch call.Method {
		case "push": // floods the plane, whose caller never reads
			for ctx.Err() == nil {
				call.Stream(ctx, proto.ChannelData, []byte("x")) //nolint:errcheck
			}
		case "sink": // never reads the plane's input
			<-ctx.Done()
			close(sunk)
		}
		return "ok", ctx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	waitFor(t, "node online", func() bool {
		ns, _ := h.p.Nodes(context.Background())
		return len(ns) == 1 && ns[0].Online
	})

	release, stuck := make(chan struct{}), make(chan struct{}, 1)
	errs := make(chan error, 1)
	go func() {
		errs <- h.p.Call(ctx, cfg.NodeID, "push", nil, nil, func(proto.Channel, []byte) {
			select {
			case stuck <- struct{}{}:
			default:
			}
			<-release
		}, nil)
	}()
	<-stuck

	// The sink's input fills its queue on the node, then it is cancelled
	// through the session.
	sctx, scancel := context.WithCancel(ctx)
	in := zeros{new(atomic.Int32), make(chan struct{})}
	go h.p.Call(sctx, cfg.NodeID, "sink", nil, in, nil, nil) //nolint:errcheck
	<-in.full
	scancel()
	select {
	case <-sunk:
	case <-time.After(5 * time.Second):
		t.Fatal("sink call never saw its cancel")
	}

	cctx, ccancel := context.WithTimeout(ctx, 5*time.Second)
	defer ccancel()
	var got string
	if err := h.p.Call(cctx, cfg.NodeID, "echo", nil, nil, nil, &got); err != nil || got != "ok" {
		t.Fatalf("echo during stalled streams: %q, %v", got, err)
	}
	close(release)
	if err := <-errs; err == nil {
		t.Error("stalled call succeeded")
	}
}
