package plane

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"sync"
	"time"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/node"
	"github.com/nedanwr/fleet/internal/runner"
	"github.com/nedanwr/fleet/internal/store"
)

// The local node: the machine running the plane gets a node automatically,
// run inside the plane process as the plane's own user (the user the agent
// already runs as), without a supervisor, so it cannot elevate. It reaches
// the plane over an in-memory connection rather than the tailnet; the plane
// recognises that connection and gives it a device identity of its own, so
// it pairs and authenticates exactly like any other node.

type localNode struct {
	mu     sync.Mutex
	id     string
	dir    string
	cancel context.CancelFunc
	done   chan struct{}
}

// localConnKey marks requests that arrived over the local node's in-memory
// connection.
type localConnKey struct{}

// localPeer is the identity the local node has in place of a Tailscale
// device.
func (p *Plane) localPeer() Peer {
	host, _ := os.Hostname()
	return Peer{NodeID: "local:" + p.id, Name: host}
}

// whois resolves the peer behind a request: the local node, or a tailnet
// device.
func (p *Plane) whois(r *http.Request) (Peer, error) {
	if local, _ := r.Context().Value(localConnKey{}).(bool); local {
		return p.localPeer(), nil
	}
	return p.identity.WhoIs(r.Context(), r.RemoteAddr)
}

// localRevokedFile marks a local node the user revoked, so it is not paired
// again on the next start.
const localRevokedFile = "revoked"

// LocalNodeID returns the local node's ID, or "" if there is none.
func (p *Plane) LocalNodeID() string {
	p.local.mu.Lock()
	defer p.local.mu.Unlock()
	return p.local.id
}

// StartLocalNode pairs (on first use) and connects the local node, keeping
// its state in dir. It returns once the node is paired; the connection runs
// until ctx ends or the node is revoked.
func (p *Plane) StartLocalNode(ctx context.Context, dir string) error {
	if _, err := os.Stat(filepath.Join(dir, localRevokedFile)); err == nil {
		p.log.Info("local node was revoked; delete its directory to bring it back", "dir", dir)
		return nil
	}
	ln := newPipeListener()
	srv := &http.Server{
		Handler:           p.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ConnContext: func(ctx context.Context, _ net.Conn) context.Context {
			return context.WithValue(ctx, localConnKey{}, true)
		},
	}
	go srv.Serve(ln) //nolint:errcheck // ends when the listener closes
	hc := &http.Client{Transport: &http.Transport{DialContext: ln.DialContext}}

	st := node.State{Dir: dir}
	cfg, err := st.LoadConfig()
	if err == nil {
		// A wiped database or a new plane key leaves a stale pairing.
		if _, serr := p.store.Node(ctx, cfg.NodeID); errors.Is(serr, store.ErrNotFound) || cfg.PlaneID != p.id {
			p.log.Info("local node pairing is stale; pairing again", "node", cfg.NodeID)
			if err := st.Unpair(); err != nil {
				srv.Close()
				return err
			}
			err = node.ErrNotPaired
		}
	}
	if errors.Is(err, node.ErrNotPaired) {
		token, _, terr := p.IssueToken(ctx, time.Minute)
		if terr != nil {
			srv.Close()
			return terr
		}
		cfg, err = node.Pair(ctx, st, "http://fleet-local", token, hc)
		if err == nil {
			p.log.Info("local node paired", "node", cfg.NodeID)
		}
	}
	if err != nil {
		srv.Close()
		return err
	}

	log := p.log.With("proc", "local-node")
	r := runner.New(runner.Options{Logger: log})
	me := ""
	if u, err := user.Current(); err == nil {
		me = u.Username
	}
	c := &node.Client{
		State: st, Logger: log, HTTPClient: hc, Handler: r.Handle,
		MinBackoff: 200 * time.Millisecond, MaxBackoff: 5 * time.Second,
		Profile: func() gateway.Profile {
			prof := node.CollectProfile()
			r.Decorate(&prof)
			prof.RunAs = me
			return prof
		},
	}
	cctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	p.local.mu.Lock()
	p.local.id, p.local.dir, p.local.cancel, p.local.done = cfg.NodeID, dir, cancel, done
	p.local.mu.Unlock()
	go func() {
		defer close(done)
		defer srv.Close()
		if err := c.Run(cctx); err != nil {
			log.Warn("local node stopped", "err", err)
		}
		// Jobs outlive the connection; stop them with the node.
		r.Close()
	}()
	return nil
}

// closeLocal stops the local node, if it runs, and waits until it and its
// jobs have ended.
func (p *Plane) closeLocal() {
	p.local.mu.Lock()
	cancel, done := p.local.cancel, p.local.done
	p.local.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

// stopLocal stops the local node if nodeID is it, and remembers that it
// was revoked.
func (p *Plane) stopLocal(nodeID string, log *slog.Logger) {
	p.local.mu.Lock()
	if p.local.id == "" || p.local.id != nodeID {
		p.local.mu.Unlock()
		return
	}
	cancel, done, dir := p.local.cancel, p.local.done, p.local.dir
	p.local.id = ""
	p.local.mu.Unlock()
	cancel()
	<-done
	if err := os.WriteFile(filepath.Join(dir, localRevokedFile), []byte("revoked from the plane\n"), 0o600); err != nil {
		log.Warn("marking local node revoked", "err", err)
	}
}

// pipeListener is an in-memory net.Listener.
type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

// DialContext connects to the listener; the address is ignored.
func (l *pipeListener) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	server, client := net.Pipe()
	select {
	case l.conns <- newBufConn(server):
		return newBufConn(client), nil
	case <-l.closed:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// bufConn queues writes so neither end of a net.Pipe blocks until the other
// reads: both sides of the WebSocket handshake write before they read,
// which a kernel socket buffers and a bare pipe deadlocks on. Writers block
// once bufLimit bytes are queued, so a slow reader backpressures like a socket.
type bufConn struct {
	net.Conn
	mu     sync.Mutex
	cond   *sync.Cond
	queue  [][]byte
	queued int
	closed bool
	err    error
}

// bufLimit holds one maximum-size frame; the handshake and small writes are
// far below it.
const bufLimit = 1 << 20

func newBufConn(c net.Conn) *bufConn {
	b := &bufConn{Conn: c}
	b.cond = sync.NewCond(&b.mu)
	go b.drain()
	return b
}

func (b *bufConn) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for b.queued >= bufLimit && !b.closed && b.err == nil {
		b.cond.Wait()
	}
	if b.closed {
		return 0, net.ErrClosed
	}
	if b.err != nil {
		return 0, b.err
	}
	b.queue = append(b.queue, append([]byte(nil), p...))
	b.queued += len(p)
	b.cond.Broadcast()
	return len(p), nil
}

func (b *bufConn) drain() {
	for {
		b.mu.Lock()
		for len(b.queue) == 0 && !b.closed {
			b.cond.Wait()
		}
		if len(b.queue) == 0 {
			b.mu.Unlock()
			return
		}
		next := b.queue[0]
		b.queue = b.queue[1:]
		b.mu.Unlock()
		_, err := b.Conn.Write(next)
		b.mu.Lock()
		b.queued -= len(next)
		if err != nil {
			b.err, b.queue = err, nil
		}
		b.cond.Broadcast()
		b.mu.Unlock()
		if err != nil {
			return
		}
	}
}

func (b *bufConn) Close() error {
	b.mu.Lock()
	b.closed = true
	b.queue = nil
	b.cond.Broadcast()
	b.mu.Unlock()
	return b.Conn.Close()
}

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "fleet-local" }
