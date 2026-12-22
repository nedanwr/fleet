// Package plane implements the control plane's node gateway: pairing with
// join tokens, the authenticated WebSocket handshake, live sessions,
// revocation and key rotation.
package plane

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/keys"
	"github.com/nedanwr/fleet/internal/mcp"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/release"
	"github.com/nedanwr/fleet/internal/store"
	"github.com/nedanwr/fleet/internal/tools"
	"github.com/nedanwr/fleet/internal/transport"
	"github.com/nedanwr/fleet/internal/version"
	"github.com/nedanwr/fleet/internal/xfer"
)

// DefaultTokenTTL is how long a join token stays valid.
const DefaultTokenTTL = 15 * time.Minute

// Peer is the tailnet identity behind a connection.
type Peer struct {
	NodeID string // stable Tailscale node ID
	Name   string // Tailscale machine name, for logs
	// Login is the device's user's login, or its tags if it is tagged.
	Login string
	Addrs []netip.Addr // its tailnet addresses
}

// Identity resolves the tailnet peer behind a remote address.
type Identity interface {
	WhoIs(ctx context.Context, remoteAddr string) (Peer, error)
}

// Config configures a Plane.
type Config struct {
	Store    *store.Store
	Key      ed25519.PrivateKey
	Identity Identity
	Logger   *slog.Logger     // defaults to slog.Default()
	Now      func() time.Time // defaults to time.Now
	// URL is the address nodes use to reach the plane, shown in pairing
	// instructions. Optional.
	URL string
	// OutputLimit is the size above which a tool result's output stream is
	// trimmed to head and tail. Defaults to DefaultOutputLimit.
	OutputLimit int
	// OutputRetention is how long full output is kept for fleet_output.
	// Defaults to DefaultOutputRetention.
	OutputRetention time.Duration
	// VaultKey seals the secrets vault (VaultKeySize bytes). Without one, a
	// random key is used and stored secrets do not survive a restart.
	VaultKey []byte
	// Binaries locates node binaries for the install scripts, push install
	// and node updates. Its Defaults are DefaultBinaryDirs of no state
	// directory if neither Dirs nor Defaults are set.
	Binaries Binaries
	// NodeRelease is which node release a release build hands out:
	// NodeReleaseLatest (the default), NodeReleaseOwn, or a version to pin.
	NodeRelease string
	// SSH runs push installs. Defaults to the system ssh and scp.
	SSH SSH
	// Devices lists tailnet devices to offer as push install targets.
	// Optional.
	Devices func(context.Context) ([]Device, error)
	// Executable is the plane's own binary (absolute, symlinks resolved),
	// which UpdatePlane replaces. Empty disables updating the plane through
	// the admin API.
	Executable string
	// Restart, if set, restarts the plane process on Executable. Serve
	// sets it.
	Restart func()
	// HTTPS is whether the plane wants and serves HTTPS on the tailnet.
	HTTPS HTTPSStatus
	// SwitchHTTPS, if set, stores whether to serve HTTPS from the next
	// start, or returns why it cannot be switched on. Serve sets it.
	SwitchHTTPS func(ctx context.Context, on bool) (refusal string, err error)
	// LocalURL is the dashboard on localhost, for messages.
	LocalURL string
	// AutoScanPath is the file that holds the setting of automatic storage
	// scans, an AutoScanSetting as JSON.
	AutoScanPath string
}

// Plane serves the node gateway.
type Plane struct {
	store     *store.Store
	key       ed25519.PrivateKey
	id        string
	identity  Identity
	log       *slog.Logger
	now       func() time.Time
	url       string
	nonces    gateway.NonceCache
	limit     int
	retention time.Duration
	mcp       *mcp.Server
	vaultKey  []byte
	redact    redactor
	hashes    xfer.HashCache // sync sources
	transfers sync.Map       // open *transfer by ticket
	binaries  Binaries
	// nodeRelease and nodes choose the node release handed out; see
	// nodeTarget.
	nodeRelease string
	nodes       nodeResolver
	ssh         SSH
	devices     func(context.Context) ([]Device, error)
	installs    installJobs
	local       localNode
	exe         string
	restart     func()
	switchHTTPS func(context.Context, bool) (string, error)
	localURL    string
	self        selfUpdater
	started     time.Time
	// samples holds the metrics waiting for keepMetrics to store them.
	samples     chan sample
	stopMetrics context.CancelFunc
	metricsDone chan struct{}

	autoScanPath string
	autoScanMu   sync.Mutex     // held while setAutoScan changes the setting
	autoScans    sync.WaitGroup // the runAutoScan loop and its rounds

	mu        sync.Mutex
	sessions  map[string]*session
	revoking  map[string]*revocation // in flight per node: no session meanwhile
	revokes   int                    // revocations ever started, to spot one during register
	closed    bool
	lastPrune time.Time
	// refused holds the tailnet devices refused the dashboard, by Tailscale
	// ID, for AllowDashboard.
	refused map[string]Peer
	https   HTTPSStatus
	// onMachine says, by node ID, whether a node's last connection came from
	// an address of the plane's own machine. It is unset until the node first
	// connects after the plane starts.
	onMachine map[string]bool
	autoScan  AutoScanSetting
	stopAuto  context.CancelFunc    // set while automatic storage scans are on
	scans     map[string][]AutoScan // each disk's latest automatic scan, by node ID
}

// New returns a Plane. Call Close to drop all sessions.
func New(cfg Config) *Plane {
	p := &Plane{
		store:       cfg.Store,
		key:         cfg.Key,
		id:          gateway.PlaneID(keys.Public(cfg.Key)),
		identity:    cfg.Identity,
		log:         cfg.Logger,
		now:         cfg.Now,
		url:         cfg.URL,
		limit:       cfg.OutputLimit,
		retention:   cfg.OutputRetention,
		vaultKey:    cfg.VaultKey,
		binaries:    cfg.Binaries,
		nodeRelease: cfg.NodeRelease,
		ssh:         cfg.SSH,
		devices:     cfg.Devices,
		exe:         cfg.Executable,
		restart:     cfg.Restart,
		switchHTTPS: cfg.SwitchHTTPS,
		localURL:    cfg.LocalURL,
		https:       cfg.HTTPS,
		sessions:    make(map[string]*session),
		revoking:    make(map[string]*revocation),
		onMachine:   make(map[string]bool),
		scans:       make(map[string][]AutoScan),

		autoScanPath: cfg.AutoScanPath,
	}
	if len(p.binaries.Dirs) == 0 && len(p.binaries.Defaults) == 0 {
		p.binaries.Defaults = DefaultBinaryDirs("")
	}
	if p.ssh == nil {
		p.ssh = SystemSSH{}
	}
	if len(p.vaultKey) != VaultKeySize {
		p.vaultKey = make([]byte, VaultKeySize)
		rand.Read(p.vaultKey) //nolint:errcheck // never fails
	}
	if p.limit <= 0 {
		p.limit = DefaultOutputLimit
	}
	if p.retention <= 0 {
		p.retention = DefaultOutputRetention
	}
	p.mcp = p.MCP()
	if p.log == nil {
		p.log = slog.Default()
	}
	if p.now == nil {
		p.now = time.Now
	}
	p.started = p.now()
	ctx, cancel := context.WithCancel(context.Background())
	p.samples, p.stopMetrics, p.metricsDone = make(chan sample, 64), cancel, make(chan struct{})
	go p.keepMetrics(ctx)
	p.autoScan = p.loadAutoScan()
	if p.autoScan.Enabled {
		p.startAutoScan()
	}
	return p
}

// ID returns the plane's ID.
func (p *Plane) ID() string { return p.id }

// MCPPath is where the MCP endpoint is served, on the tailnet (with a bearer
// token) and on the admin socket (for the stdio bridge).
const MCPPath = "/mcp"

// Handler serves the node-facing endpoints and the token-protected MCP
// endpoint. It must only be exposed on the tailnet, since Identity resolves
// callers by their tailnet address.
func (p *Plane) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+gateway.PairPath, p.handlePair)
	mux.HandleFunc("GET "+gateway.ConnectPath, p.handleConnect)
	mux.HandleFunc("GET "+gateway.PartsPath+"{ticket}/{file}/{part}", p.handlePart)
	mux.HandleFunc("PUT "+gateway.PartsPath+"{ticket}/{file}/{part}", p.handlePart)
	mux.Handle(MCPPath, p.tokenAuth(p.mcp.HTTPHandler()))
	mux.HandleFunc("GET "+InstallPath, p.handleInstallScript(shTemplate, "text/x-shellscript; charset=utf-8"))
	mux.HandleFunc("GET "+InstallPath+".sh", p.handleInstallScript(shTemplate, "text/x-shellscript; charset=utf-8"))
	mux.HandleFunc("GET "+InstallPS1Path, p.handleInstallScript(ps1Template, "text/plain; charset=utf-8"))
	mux.HandleFunc("GET "+DownloadPath+"{os}/{arch}", p.handleDownload)
	return mux
}

// Close stops the local node, waiting for its jobs, then drops every
// session and refuses new ones.
func (p *Plane) Close() {
	p.closeLocal()
	p.mu.Lock()
	p.closed = true
	ss := p.sessions
	p.sessions = map[string]*session{}
	if p.stopAuto != nil {
		p.stopAuto()
	}
	p.mu.Unlock()
	for _, s := range ss {
		s.close(gateway.CloseShutdown, "plane shutting down")
	}
	for _, s := range ss {
		<-s.done
	}
	p.autoScans.Wait()
	p.stopMetrics()
	<-p.metricsDone
}

// IssueToken creates a single-use join token valid for ttl.
func (p *Plane) IssueToken(ctx context.Context, ttl time.Duration) (string, time.Time, error) {
	if ttl <= 0 {
		ttl = DefaultTokenTTL
	}
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		return "", time.Time{}, err
	}
	token := "fleet_jt_" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))
	now := p.now()
	exp := now.Add(ttl)
	if err := p.store.PruneTokens(ctx, now); err != nil {
		p.log.Warn("pruning join tokens", "err", err)
	}
	if err := p.store.AddToken(ctx, tokenHash(token), now, exp); err != nil {
		return "", time.Time{}, err
	}
	p.log.Info("join token issued", "expires", exp.Format(time.RFC3339))
	return token, exp, nil
}

func tokenHash(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

// Revoke drops a node's live session and deletes its key record. The session
// goes first, and no new one is admitted meanwhile, so a slow database cannot
// keep a revoked node connected.
func (p *Plane) Revoke(ctx context.Context, nodeID string) error {
	s, done := p.beginRevoke(nodeID)
	defer done()
	if s != nil {
		s.close(gateway.CloseRevoked, "node revoked")
		<-s.done
	}
	if err := p.store.DeleteNode(ctx, nodeID); err != nil {
		return err
	}
	p.mu.Lock()
	delete(p.scans, nodeID)
	p.mu.Unlock()
	p.stopLocal(nodeID, p.log)
	p.log.Info("node revoked", "node", nodeID)
	return nil
}

// NodeStatus is a paired node and whether it is connected now.
type NodeStatus struct {
	ID           string          `json:"id"`
	Hostname     string          `json:"hostname"`
	TailscaleID  string          `json:"tailscale_id"`
	Fingerprint  string          `json:"key_fingerprint"`
	Online       bool            `json:"online"`
	Since        time.Time       `json:"since,omitzero"` // connected since, when online
	LastSeen     time.Time       `json:"last_seen,omitzero"`
	PairedAt     time.Time       `json:"paired_at"`
	KeyRotatedAt time.Time       `json:"key_rotated_at,omitzero"`
	Profile      json.RawMessage `json:"profile,omitempty"`
	Tags         []string        `json:"tags,omitempty"`
	Note         string          `json:"note,omitempty"` // FLEET.md
	// UpdateAvailable means the node runs a different (or, for releases,
	// older) version than the node release the plane hands out for its
	// platform, UpdateTarget; see UpdateNode. Never set for the plane's own
	// machine, whose node updates with the plane.
	UpdateAvailable bool   `json:"update_available,omitempty"`
	UpdateTarget    string `json:"update_target,omitempty"`
	// NewerThanPlane means the node runs a newer release than the plane,
	// as it does after a node-only release.
	NewerThanPlane bool `json:"newer_than_plane,omitempty"`
}

// planeTag is the built-in tag of the plane's own machine, the local node.
// It is derived, never stored: a stored "plane" tag is ignored.
const planeTag = "plane"

func isPlaneTag(t string) bool { return strings.EqualFold(strings.TrimSpace(t), planeTag) }

// nodeTags returns a node's tags: the stored ones, with planeTag for the
// local node only. Secret scopes use the stored ones.
func nodeTags(stored []string, local bool) []string {
	tags := slices.DeleteFunc(slices.Clone(stored), isPlaneTag)
	if local {
		tags = append([]string{planeTag}, tags...)
	}
	return tags
}

// Nodes lists every paired node with its online status.
func (p *Plane) Nodes(ctx context.Context) ([]NodeStatus, error) {
	nodes, err := p.store.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	localID := p.LocalNodeID()
	// What each node would be updated to, worked out before taking the
	// lock: it may read the node release cache.
	type versions struct{ software, target string }
	vs := make([]versions, len(nodes))
	for i, n := range nodes {
		var prof struct {
			OS       string `json:"os"`
			Arch     string `json:"arch"`
			Software string `json:"software"`
		}
		if json.Unmarshal(n.Profile, &prof) == nil && n.ID != localID && prof.Software != "" {
			vs[i] = versions{prof.Software, p.UpdateTarget(prof.OS, prof.Arch)}
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]NodeStatus, 0, len(nodes))
	for i, n := range nodes {
		st := NodeStatus{
			ID: n.ID, Hostname: n.Hostname, TailscaleID: n.TailscaleID,
			Fingerprint: keys.Fingerprint(n.PublicKey), LastSeen: n.LastSeen,
			PairedAt: n.PairedAt, KeyRotatedAt: n.KeyRotatedAt, Profile: n.Profile,
			Tags: nodeTags(n.Tags, n.ID == localID), Note: n.Note,
		}
		if s := p.sessions[n.ID]; s != nil {
			st.Online, st.Since = true, s.since
		}
		if v := vs[i]; v.software != "" {
			st.UpdateTarget = v.target
			st.UpdateAvailable = updateAvailable(v.software, v.target)
			if c, ok := release.Compare(v.software, version.Version); ok && c > 0 {
				st.NewerThanPlane = true
			}
		}
		out = append(out, st)
	}
	return out, nil
}

// Online reports whether nodeID has a live session.
func (p *Plane) Online(nodeID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sessions[nodeID] != nil
}

func (p *Plane) handlePair(w http.ResponseWriter, r *http.Request) {
	peer, err := p.whois(r)
	if err != nil {
		p.log.Warn("pair: unknown peer", "addr", r.RemoteAddr, "err", err)
		httpError(w, http.StatusForbidden, "not a tailnet peer")
		return
	}
	var req gateway.PairRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		httpError(w, http.StatusBadRequest, "bad request body")
		return
	}
	pub, err := keys.ParsePublic(req.PublicKey)
	if err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Profile.Hostname == "" {
		req.Profile.Hostname = peer.Name
	}
	profile, _ := json.Marshal(req.Profile)
	n := store.Node{
		ID:          gateway.NewNodeID(),
		PublicKey:   pub,
		TailscaleID: peer.NodeID,
		Hostname:    req.Profile.Hostname,
		Profile:     profile,
	}
	switch err := p.store.PairNode(r.Context(), tokenHash(req.Token), n, p.now()); {
	case errors.Is(err, store.ErrTokenInvalid):
		p.log.Warn("pair: rejected token", "peer", peer.Name, "tailscale_id", peer.NodeID)
		httpError(w, http.StatusForbidden, "join token is invalid, expired or already used")
		return
	case errors.Is(err, store.ErrDeviceTaken):
		p.log.Warn("pair: device already paired", "peer", peer.Name, "tailscale_id", peer.NodeID)
		httpError(w, http.StatusConflict, "this Tailscale device is already paired; revoke the existing node first")
		return
	case err != nil:
		p.log.Error("pair: store", "err", err)
		httpError(w, http.StatusInternalServerError, "internal error")
		return
	}
	p.log.Info("node paired", "node", n.ID, "hostname", n.Hostname, "peer", peer.Name,
		"tailscale_id", peer.NodeID, "key", keys.Fingerprint(pub))
	writeJSON(w, http.StatusOK, gateway.PairResponse{
		NodeID:         n.ID,
		PlaneID:        p.id,
		PlanePublicKey: keys.Public(p.key),
	})
}

func (p *Plane) handleConnect(w http.ResponseWriter, r *http.Request) {
	peer, err := p.whois(r)
	if err != nil {
		p.log.Warn("connect: unknown peer", "addr", r.RemoteAddr, "err", err)
		httpError(w, http.StatusForbidden, "not a tailnet peer")
		return
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return // Accept has already written an HTTP error
	}
	conn := transport.Wrap(ws)

	hctx, cancel := context.WithTimeout(context.Background(), gateway.HandshakeTimeout)
	node, hello, pv, err := p.handshake(hctx, conn, peer)
	cancel()
	onMachine := ownAddress(peer.Addrs)
	if err != nil {
		log, msg := p.log.Warn, "handshake rejected"
		if onMachine && errors.Is(err, errWrongDevice) {
			log, msg = p.log.Info, "handshake rejected: a node connected through the plane's own machine, "+
				"as a virtual machine here does until its own Tailscale is up"
		}
		log(msg, "peer", peer.Name, "tailscale_id", peer.NodeID,
			"addr", r.RemoteAddr, "err", err)
		conn.Close(websocket.StatusPolicyViolation, "authentication failed")
		return
	}
	p.mu.Lock()
	p.onMachine[node.ID] = onMachine
	p.mu.Unlock()

	s := &session{
		plane: p, conn: conn, nodeID: node.ID, peer: peer,
		since: p.now(), software: hello.Software, hello: hello, proto: pv, done: make(chan struct{}),
		ids: proto.NewIDs(proto.RolePlane),
	}
	if err := p.register(s); err != nil {
		p.log.Warn("handshake rejected", "node", node.ID, "err", err)
		conn.Close(websocket.StatusPolicyViolation, err.Error())
		return
	}
	s.serve()
}

var errWrongDevice = errors.New("wrong Tailscale device")

// handshake runs the plane side of the authentication exchange described in
// package gateway. Failures send gateway.Unauthorized to the peer and return
// the detailed reason for the local log.
//
// It returns the node's hello and the negotiated protocol version.
func (p *Plane) handshake(ctx context.Context, conn *transport.Conn, peer Peer) (store.Node, proto.Hello, uint16, error) {
	hello, pv, err := transport.Hello(ctx, conn, proto.LocalHello(proto.RolePlane, version.Version, proto.PlaneFeatures()...), proto.RoleNode)
	if err != nil {
		return store.Node{}, hello, pv, fmt.Errorf("hello: %w", err)
	}

	var begin gateway.Begin
	id, err := transport.Expect(ctx, conn, gateway.MethodBegin, &begin)
	if err != nil {
		return store.Node{}, hello, pv, p.reject(ctx, conn, peer, id, err)
	}
	if len(begin.Nonce) != gateway.NonceSize {
		return store.Node{}, hello, pv, p.reject(ctx, conn, peer, id, fmt.Errorf("node nonce is %d bytes", len(begin.Nonce)))
	}
	if !p.nonces.Use(begin.Nonce, p.now()) {
		return store.Node{}, hello, pv, p.reject(ctx, conn, peer, id, errors.New("replayed node nonce"))
	}
	node, err := p.store.Node(ctx, begin.NodeID)
	if errors.Is(err, store.ErrNotFound) {
		return node, hello, pv, p.reject(ctx, conn, peer, id, fmt.Errorf("unknown or revoked node %q", begin.NodeID))
	} else if err != nil {
		return node, hello, pv, p.reject(ctx, conn, peer, id, err)
	}
	if node.TailscaleID != peer.NodeID {
		return node, hello, pv, p.reject(ctx, conn, peer, id, fmt.Errorf(
			"%w: node %s is paired to %s, but connected from %s", errWrongDevice, node.ID, node.TailscaleID, peer.NodeID))
	}

	planeNonce := gateway.NewNonce()
	if err := transport.Reply(ctx, conn, id, gateway.Challenge{PlaneID: p.id, Nonce: planeNonce}); err != nil {
		return node, hello, pv, err
	}

	var proof gateway.Proof
	id, err = transport.Expect(ctx, conn, gateway.MethodProve, &proof)
	if err != nil {
		return node, hello, pv, p.reject(ctx, conn, peer, id, err)
	}
	err = gateway.Verify(node.PublicKey, proof, p.now(), func(ts int64) []byte {
		return gateway.NodeProofPayload(planeNonce, node.ID, p.id, ts)
	})
	if err != nil {
		return node, hello, pv, p.reject(ctx, conn, peer, id, fmt.Errorf("node %s proof: %w", node.ID, err))
	}

	mine := gateway.Sign(p.key, p.now(), func(ts int64) []byte {
		return gateway.PlaneProofPayload(begin.Nonce, p.id, node.ID, ts)
	})
	if err := transport.Reply(ctx, conn, id, mine); err != nil {
		return node, hello, pv, err
	}
	return node, hello, pv, nil
}

func (p *Plane) reject(ctx context.Context, conn *transport.Conn, peer Peer, id uint64, reason error) error {
	if id != 0 {
		conn.Send(ctx, proto.Fail(id, gateway.Unauthorized(peer.Name))) //nolint:errcheck // best effort before closing
	}
	return reason
}

// revocation is a node's revocations in flight and the session they drop.
type revocation struct {
	n int
	s *session
}

// beginRevoke takes the node's live session, shared with any revocation of it
// already in flight, and refuses the node a new one until done is called.
func (p *Plane) beginRevoke(nodeID string) (*session, func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	r := p.revoking[nodeID]
	if r == nil {
		r = &revocation{s: p.sessions[nodeID]}
		delete(p.sessions, nodeID)
		p.revoking[nodeID] = r
	}
	r.n++
	p.revokes++
	return r.s, func() {
		p.mu.Lock()
		if r.n--; r.n == 0 {
			delete(p.revoking, nodeID)
		}
		p.mu.Unlock()
	}
}

// register makes s the node's live session, replacing any older one. It
// re-checks the store so a node revoked mid-handshake cannot slip in, without
// holding the lock across that read: a revocation started meanwhile makes it
// read again.
func (p *Plane) register(s *session) error {
	var err error
	p.mu.Lock()
	for {
		revokes, revoking := p.revokes, p.revoking[s.nodeID] != nil
		p.mu.Unlock()
		if revoking {
			return errors.New("node being revoked")
		}
		_, err = p.store.Node(context.Background(), s.nodeID)
		p.mu.Lock()
		if p.revokes == revokes || p.closed {
			break
		}
	}
	switch {
	case p.closed:
		err = errors.New("plane shutting down")
	case err != nil:
		err = fmt.Errorf("node gone: %w", err)
	}
	if err != nil {
		p.mu.Unlock()
		return err
	}
	old := p.sessions[s.nodeID]
	p.sessions[s.nodeID] = s
	p.mu.Unlock()

	if old != nil {
		old.close(gateway.CloseReplaced, "replaced by a newer connection")
		<-old.done
	}
	if err := p.store.Touch(context.Background(), s.nodeID, s.since); err != nil {
		p.log.Warn("recording last seen", "node", s.nodeID, "err", err)
	}
	p.log.Info("node online", "node", s.nodeID, "peer", s.peer.Name, "software", s.software,
		"proto", s.proto, "features", strings.Join(s.hello.Features, ","))
	return nil
}

func (p *Plane) unregister(s *session) {
	p.mu.Lock()
	current := p.sessions[s.nodeID] == s
	if current {
		delete(p.sessions, s.nodeID)
	}
	p.mu.Unlock()
	if err := p.store.Touch(context.Background(), s.nodeID, p.now()); err != nil && !errors.Is(err, store.ErrNotFound) {
		p.log.Warn("recording last seen", "node", s.nodeID, "err", err)
	}
	p.log.Info("node offline", "node", s.nodeID, "reason", s.reason())
}

func httpError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v) //nolint:errcheck // client went away
}

// Call forwards a tool call to a connected node; see session.call.
func (p *Plane) Call(ctx context.Context, nodeID, method string, params any, input io.Reader, stream StreamFunc, result any) error {
	p.mu.Lock()
	s := p.sessions[nodeID]
	p.mu.Unlock()
	if s == nil {
		return nodeOffline(nodeID)
	}
	// A node from before v0.1.0-beta.2, the first to send features, does not
	// say where it cut command output, so part of a secret could show there.
	if r, ok := params.(tools.JobRequest); ok && len(s.hello.Features) == 0 && method == tools.Job && r.Action == "cancel" {
		// A job from before the plane's upgrade can be stopped, output unseen.
		return s.call(ctx, method, params, nil, nil, nil)
	}
	if len(s.hello.Features) == 0 && (method == tools.Exec || method == tools.Job || method == tools.Shell || method == tools.Snapshot) {
		return &proto.Error{Code: proto.CodeDenied, Message: "its fleet-node is older than v0.1.0-beta.2 and could show part of a secret " +
			"in command output; update it first: fleet node update " + nodeID}
	}
	return s.call(ctx, method, params, input, stream, result)
}
