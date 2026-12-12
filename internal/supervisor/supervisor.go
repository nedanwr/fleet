package supervisor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/user"
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/ipc"
	"github.com/nedanwr/fleet/internal/nodestate"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/version"
)

// SocketEnv names the environment variable that carries the supervisor's
// socket address to the worker and to commands run as the run identity.
const SocketEnv = "FLEET_SUPERVISOR"

// DefaultSocket is where the supervisor listens: a Unix socket under /run
// (or /var/run on macOS), or a named pipe on Windows.
func DefaultSocket() string {
	switch runtime.GOOS {
	case "windows":
		return `\\.\pipe\fleet-node-supervisor`
	case "darwin":
		return "/var/run/fleet-node/supervisor.sock"
	default:
		return "/run/fleet-node/supervisor.sock"
	}
}

// SocketFromEnv returns $FLEET_SUPERVISOR, or DefaultSocket.
func SocketFromEnv() string {
	if s := os.Getenv(SocketEnv); s != "" {
		return s
	}
	return DefaultSocket()
}

// errReload ends one run of the supervisor so Run starts again with fresh
// settings.
var errReload = errors.New("reload")

// Supervisor is the privileged half of a node.
type Supervisor struct {
	State  nodestate.State
	Socket string       // defaults to DefaultSocket()
	Logger *slog.Logger // defaults to slog.Default()
	// Output receives the worker's stdout and stderr. Defaults to os.Stderr.
	Output io.Writer
	// Exe is the binary started as the worker. Defaults to os.Executable().
	Exe string
	// Binary is the installed binary node.update replaces. Defaults to the
	// running executable.
	Binary string
	// ApprovalWait bounds how long an elevated command waits for approval
	// when the setting is "approve". Defaults to DefaultApprovalWait.
	ApprovalWait time.Duration

	// Test hooks.
	classify   func(ipc.Peer) level
	workerArgs func(socket string) []string
	extraEnv   []string

	mu        sync.Mutex
	ident     *identity
	worker    WorkerInfo
	reload    func()
	approvals map[string]*approval
	nonces    gateway.NonceCache // signed setting changes and updates

	updating   bool // node.update in progress, or done and awaiting restart
	restarting bool // node.update installed a binary; Run returns ErrRestart
}

func (s *Supervisor) log() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

func (s *Supervisor) socket() string {
	if s.Socket != "" {
		return s.Socket
	}
	return DefaultSocket()
}

// Run supervises until ctx is cancelled: it resolves the run identity
// (creating the fleet user if needed), listens for IPC, and keeps a worker
// running as that identity, restarting it with backoff if it exits.
func (s *Supervisor) Run(ctx context.Context) error {
	if nodestate.Privileged() {
		if err := s.State.Secure(); err != nil {
			return fmt.Errorf("securing %s: %w", s.State.Dir, err)
		}
	}
	if _, err := s.State.LoadConfig(); err != nil {
		return err
	}
	for {
		set, err := LoadSettings(s.State.Dir)
		if err != nil {
			return err
		}
		err = s.runOnce(ctx, set)
		if errors.Is(err, errReload) {
			s.mu.Lock()
			restarting := s.restarting
			s.mu.Unlock()
			if restarting {
				return ErrRestart
			}
			s.log().Info("reloading with new settings")
			continue
		}
		return err
	}
}

func (s *Supervisor) runOnce(ctx context.Context, set Settings) error {
	log := s.log()
	id, err := resolveIdentity(set.RunAs)
	if err != nil {
		return err
	}
	if !id.Root && !nodestate.Privileged() {
		return fmt.Errorf("the supervisor must run as root (Administrator on Windows) to start the worker as %s", id.Name)
	}
	access := ipc.Access{GID: -1}
	if runtime.GOOS == "windows" {
		// SYSTEM and Administrators always have access; grant the worker's
		// user too, unless it is SYSTEM (or, unprivileged, ourselves).
		if !id.Root || !nodestate.Privileged() {
			access.SID = id.UID
		}
	} else if gid, err := strconv.Atoi(id.GID); err == nil {
		access.GID = gid
	}
	ln, err := ipc.Listen(s.socket(), access)
	if err != nil {
		return err
	}

	rctx, cancel := context.WithCancel(ctx)
	reloading := false
	s.mu.Lock()
	s.ident = id
	s.reload = func() {
		s.mu.Lock()
		reloading = true
		s.mu.Unlock()
		cancel()
	}
	s.mu.Unlock()

	var conns sync.WaitGroup
	conns.Add(1)
	go func() {
		defer conns.Done()
		s.accept(rctx, ln, &conns)
	}()
	go func() {
		<-rctx.Done()
		ln.Close()
	}()

	log.Info("supervisor ready", "socket", s.socket(), "run_as", id.Name, "elevation", set.Elevation, "version", version.Version)
	backoff := time.Second
	for rctx.Err() == nil {
		started := time.Now()
		err := s.runWorker(rctx, id)
		if rctx.Err() != nil {
			break
		}
		if time.Since(started) > time.Minute {
			backoff = time.Second
		}
		log.Warn("worker exited", "err", err, "restart_in", backoff)
		select {
		case <-rctx.Done():
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, 30*time.Second)
	}
	cancel()
	conns.Wait()

	s.mu.Lock()
	defer s.mu.Unlock()
	s.reload = nil
	if reloading && ctx.Err() == nil {
		return errReload
	}
	return nil
}

func (s *Supervisor) accept(ctx context.Context, ln net.Listener, conns *sync.WaitGroup) {
	hello := proto.LocalHello(proto.RoleSupervisor, version.Version)
	for {
		nc, err := ln.Accept()
		if err != nil {
			if ctx.Err() == nil {
				s.log().Error("accepting IPC connection", "err", err)
			}
			return
		}
		peer, err := ipc.PeerOf(nc)
		if err != nil {
			s.log().Warn("rejecting IPC connection", "err", err)
			nc.Close()
			continue
		}
		conns.Add(1)
		go func() {
			defer conns.Done()
			if err := ipc.Serve(ctx, nc, peer, hello, s.handle); err != nil {
				s.log().Debug("IPC connection ended", "peer", peer, "err", err)
			}
		}()
	}
}

func (s *Supervisor) runWorker(ctx context.Context, id *identity) error {
	exe := s.Exe
	if exe == "" {
		var err error
		if exe, err = os.Executable(); err != nil {
			return err
		}
	}
	args := []string{"worker", "--socket", s.socket()}
	if s.workerArgs != nil {
		args = s.workerArgs(s.socket())
	}
	cmd := exec.Command(exe, args...)
	out := s.Output
	if out == nil {
		out = os.Stderr
	}
	cmd.Stdout, cmd.Stderr = out, out
	release, err := prepareWorker(cmd, id)
	if err != nil {
		return fmt.Errorf("preparing worker as %s: %w", id.Name, err)
	}
	defer release()
	cmd.Env = append(cmd.Env, SocketEnv+"="+s.socket())
	cmd.Env = append(cmd.Env, s.extraEnv...)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting worker as %s: %w", id.Name, err)
	}
	s.mu.Lock()
	s.worker = WorkerInfo{User: id.Name, PID: cmd.Process.Pid, Since: time.Now()}
	s.mu.Unlock()
	s.log().Info("worker started", "user", id.Name, "pid", cmd.Process.Pid)
	defer func() {
		s.mu.Lock()
		s.worker = WorkerInfo{User: id.Name}
		s.mu.Unlock()
	}()

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		// The IPC connections are closing too, which makes the worker exit
		// on every platform; the signal just speeds that up on Unix.
		stopWorker(cmd.Process)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			cmd.Process.Kill() //nolint:errcheck
			<-done
		}
		return nil
	}
}

func (s *Supervisor) levelOf(p ipc.Peer) level {
	if s.classify != nil {
		return s.classify(p)
	}
	if p.Admin {
		return levelAdmin
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ident != nil && p.UserID == s.ident.UID {
		return levelWorker
	}
	return levelNone
}

func (s *Supervisor) settings() Settings {
	set, err := LoadSettings(s.State.Dir)
	if err != nil {
		s.log().Warn("reading settings", "err", err)
	}
	return set
}

func badRequest(err error) error { return proto.Errorf(proto.CodeBadRequest, "%v", err) }

func (s *Supervisor) handle(ctx context.Context, call *ipc.Call) (any, error) {
	need, ok := required[call.Method]
	if !ok {
		return nil, proto.Errorf(proto.CodeUnsupported, "unknown method %q", call.Method)
	}
	if s.levelOf(call.Peer) < need {
		s.log().Warn("IPC call refused", "method", call.Method, "peer", call.Peer)
		return nil, proto.Errorf(proto.CodeUnauthorized, "%s is not permitted for this user", call.Method)
	}

	switch call.Method {
	case MethodUserCreate:
		var req UserCreate
		if err := call.Decode(&req); err != nil {
			return nil, err
		}
		if err := ValidUserName(req.Name); err != nil {
			return nil, badRequest(err)
		}
		if err := validHome(req.Home); err != nil {
			return nil, badRequest(err)
		}
		created, err := createUser(req.Name, req.Home)
		if err != nil {
			return nil, err
		}
		info, err := lookupUser(req.Name)
		if err != nil {
			return nil, err
		}
		info.Created = created
		if created {
			if u, err := user.Lookup(req.Name); err == nil {
				if err := ensureHome(&identity{Name: req.Name, UID: u.Uid, GID: u.Gid, Home: u.HomeDir}); err != nil {
					return nil, err
				}
			}
			s.log().Info("user created", "name", req.Name, "peer", call.Peer)
		}
		return info, nil

	case MethodUserDelete:
		var req UserDelete
		if err := call.Decode(&req); err != nil {
			return nil, err
		}
		if err := ValidUserName(req.Name); err != nil {
			return nil, badRequest(err)
		}
		s.mu.Lock()
		inUse := s.ident != nil && !s.ident.Root && s.ident.Name == req.Name
		s.mu.Unlock()
		if inUse {
			return nil, proto.Errorf(proto.CodeDenied, "%s is the worker's run identity", req.Name)
		}
		if err := deleteUser(req.Name, req.RemoveHome); err != nil {
			return nil, err
		}
		s.log().Info("user deleted", "name", req.Name, "peer", call.Peer)
		return nil, nil

	case MethodUserSetGroups:
		var req UserSetGroups
		if err := call.Decode(&req); err != nil {
			return nil, err
		}
		if err := ValidUserName(req.Name); err != nil {
			return nil, badRequest(err)
		}
		if err := validGroups(req.Groups); err != nil {
			return nil, badRequest(err)
		}
		if err := setGroups(req.Name, req.Groups); err != nil {
			return nil, err
		}
		s.log().Info("user groups set", "name", req.Name, "groups", req.Groups, "peer", call.Peer)
		return nil, nil

	case MethodWorkerSpawn:
		return on(call, func(req WorkerSpawn) (any, error) { return s.spawn(call, req) })

	case MethodElevateExec:
		return s.elevate(ctx, call)

	case MethodElevatePending:
		return s.pending(), nil

	case MethodElevateDecide:
		return on(call, func(req Decide) (any, error) {
			if !approvalIDRE.MatchString(req.ID) {
				return nil, badRequest(fmt.Errorf("invalid request id %q", req.ID))
			}
			return nil, s.decide(req, call.Peer)
		})

	case MethodWorkerInit:
		cfg, err := s.State.LoadConfig()
		if err != nil {
			return nil, err
		}
		set := s.settings()
		return WorkerInit{Config: *cfg, RunAs: set.RunAs.Name(), Elevation: set.Elevation}, nil

	case MethodSignProof:
		return on(call, func(req SignProof) (any, error) {
			cfg, err := s.State.LoadConfig()
			if err != nil {
				return nil, err
			}
			sig, err := s.State.SignProof(cfg, req.Nonce, req.Time, req.Pending)
			if errors.Is(err, nodestate.ErrNoPendingKey) {
				return nil, &proto.Error{Code: proto.CodeNotFound, Message: err.Error()}
			} else if err != nil {
				return nil, badRequest(err)
			}
			return Signature{Sig: sig}, nil
		})

	case MethodHasPendingKey:
		ok, err := nodestate.LocalKeys{State: s.State}.HasPendingKey(ctx)
		return HasPending{Pending: ok}, err

	case MethodPromoteKey:
		if err := (nodestate.LocalKeys{State: s.State}).PromotePendingKey(ctx); err != nil {
			return nil, err
		}
		s.log().Info("promoted the key left by an interrupted rotation")
		return nil, nil

	case MethodStatus:
		return s.status(), nil

	case MethodSetElevation:
		return on(call, func(req gateway.SetElevation) (any, error) { return s.setElevation(call, req) })

	case MethodNodeUpdate:
		return on(call, func(req NodeUpdate) (any, error) { return s.update(ctx, call, req) })
	case MethodServiceInstall:
		return nil, proto.Errorf(proto.CodeUnsupported, "use `fleet node service install` as an administrator")
	}
	return nil, proto.Errorf(proto.CodeUnsupported, "unknown method %q", call.Method)
}

// on decodes call's parameters into a T and passes them to f.
func on[T any](call *ipc.Call, f func(T) (any, error)) (any, error) {
	var req T
	if err := call.Decode(&req); err != nil {
		return nil, err
	}
	return f(req)
}

// spawn records a new run identity, if one is given, and restarts the worker
// once the reply is out.
func (s *Supervisor) spawn(call *ipc.Call, req WorkerSpawn) (any, error) {
	set := s.settings()
	if req.AsUser != "" {
		r, err := ParseRunAs(req.AsUser, req.AllowRoot)
		if err != nil {
			return nil, badRequest(err)
		}
		if _, err := resolveIdentity(r); err != nil {
			return nil, err
		}
		set.RunAs = r
		if err := SaveSettings(s.State.Dir, set); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	reload := s.reload
	s.mu.Unlock()
	if reload == nil {
		return nil, proto.Errorf(proto.CodeUnavailable, "the supervisor is not running a worker")
	}
	s.log().Info("restarting worker", "run_as", set.RunAs.Name(), "peer", call.Peer)
	call.AfterReply(reload)
	return WorkerInfo{User: set.RunAs.Name()}, nil
}

// setElevation changes the elevation setting. A worker caller must carry the
// plane's signature; see the package documentation.
func (s *Supervisor) setElevation(call *ipc.Call, req gateway.SetElevation) (any, error) {
	e, err := ParseElevation(req.Elevation)
	if err != nil {
		return nil, badRequest(err)
	}
	admin := s.levelOf(call.Peer) >= levelAdmin
	if !admin {
		cfg, err := s.State.LoadConfig()
		if err != nil {
			return nil, err
		}
		now := time.Now()
		if err := gateway.VerifyElevation(cfg.PlanePublicKey, cfg.PlaneID, cfg.NodeID, req, now); err != nil {
			s.log().Warn("elevation change refused", "err", err, "peer", call.Peer)
			return nil, proto.Errorf(proto.CodeUnauthorized, "elevation change not signed by the plane: %v", err)
		}
		if !s.nonces.Use(req.Nonce, now) {
			s.log().Warn("elevation change refused: replayed", "peer", call.Peer)
			return nil, proto.Errorf(proto.CodeUnauthorized, "elevation change replayed")
		}
	}
	set := s.settings()
	if set.ElevationLocked && !admin {
		return nil, proto.Errorf(proto.CodeDenied,
			"elevation is locked to %s on this node; an admin there can change it with 'fleet node config'", set.Elevation)
	}
	set.Elevation = e
	if err := SaveSettings(s.State.Dir, set); err != nil {
		return nil, err
	}
	s.log().Info("elevation setting changed", "elevation", e, "peer", call.Peer, "signed", !admin)
	return s.status(), nil
}

func (s *Supervisor) status() Status {
	set := s.settings()
	st := Status{RunAs: set.RunAs.Name(), Elevation: set.Elevation, Locked: set.ElevationLocked, Software: version.Version}
	if cfg, err := s.State.LoadConfig(); err == nil {
		st.NodeID = cfg.NodeID
	}
	s.mu.Lock()
	st.Worker = s.worker
	s.mu.Unlock()
	return st
}
