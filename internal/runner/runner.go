// Package runner implements the tools a node runs for agents: commands
// (single, batched or scripts, in the foreground or as background jobs),
// persistent shell sessions, health snapshots and file operations. The
// worker serves them on its plane connection; everything runs as the
// worker's own user, except steps the supervisor runs elevated.
package runner

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/node"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/tools"
	"github.com/nedanwr/fleet/internal/xfer"
)

// Elevator runs a command as root/SYSTEM. The worker's is its supervisor; an
// unsupervised node has none and cannot elevate.
type Elevator interface {
	Elevate(ctx context.Context, req ElevateRequest, stdout, stderr io.Writer) (exitCode int, timedOut bool, err error)
}

// ElevateRequest is one elevated command.
type ElevateRequest struct {
	Argv    []string
	Cwd     string
	Env     map[string]string
	Timeout time.Duration
	Reason  string
}

// Options configures a Runner.
type Options struct {
	// Workspace is the default working directory and the base for
	// relative paths. Defaults to ~/workspace.
	Workspace string
	// Self is an executable that implements EnvDumpCommand (the node
	// binary). Without it, shell sessions cannot carry state between
	// commands. Defaults to os.Executable().
	Self     string
	Elevator Elevator
	Logger   *slog.Logger
	// Per-stream output caps; see DefaultHeadCap and DefaultTailCap.
	HeadCap, TailCap int
}

// Runner serves node tool calls.
type Runner struct {
	workspace string
	home      string
	self      string
	elevator  Elevator
	log       *slog.Logger
	headCap   int
	tailCap   int
	hashes    xfer.HashCache // file hashes of sync destinations

	envMu   sync.Mutex
	envAt   time.Time
	envFor  string
	baseEnv []string

	mu       sync.Mutex
	jobs     map[string]*job
	sessions map[string]*session
	inline   map[*job]struct{} // shell and snapshot commands, run in their handlers
	closed   bool              // Close was called
	running  sync.WaitGroup    // background job goroutines and inline commands
}

// New returns a Runner, creating the workspace if needed.
func New(o Options) *Runner {
	r := &Runner{
		workspace: o.Workspace, self: o.Self, elevator: o.Elevator, log: o.Logger,
		headCap: o.HeadCap, tailCap: o.TailCap,
		jobs: map[string]*job{}, sessions: map[string]*session{}, inline: map[*job]struct{}{},
	}
	if r.log == nil {
		r.log = slog.Default()
	}
	if r.headCap <= 0 {
		r.headCap = DefaultHeadCap
	}
	if r.tailCap <= 0 {
		r.tailCap = DefaultTailCap
	}
	r.home, _ = os.UserHomeDir()
	if r.workspace == "" {
		base := r.home
		if base == "" {
			base = os.TempDir()
		}
		r.workspace = filepath.Join(base, "workspace")
	}
	if err := os.MkdirAll(r.workspace, 0o750); err != nil {
		r.log.Warn("creating workspace", "dir", r.workspace, "err", err)
	}
	if r.self == "" {
		if exe, err := os.Executable(); err == nil {
			r.self = exe
		}
	}
	return r
}

// Workspace returns the default working directory.
func (r *Runner) Workspace() string { return r.workspace }

// Decorate adds what the runner knows to a profile: the shell commands run
// in and the workspace.
func (r *Runner) Decorate(p *gateway.Profile) {
	if sh, err := findShell(""); err == nil {
		p.Shell = sh.Name
	}
	p.Workspace = r.workspace
}

// Handle serves one call from the plane. It is a node.Handler.
func (r *Runner) Handle(ctx context.Context, call *node.Call) (any, error) {
	switch call.Method {
	case tools.Exec:
		var req tools.ExecRequest
		if err := call.Decode(&req); err != nil {
			return nil, err
		}
		return r.exec(ctx, call, req)
	case tools.Job:
		var req tools.JobRequest
		if err := call.Decode(&req); err != nil {
			return nil, err
		}
		return r.job(ctx, call, req)
	case tools.Shell:
		var req tools.ShellRequest
		if err := call.Decode(&req); err != nil {
			return nil, err
		}
		return r.shell(ctx, call, req)
	case tools.Snapshot:
		var req tools.SnapshotRequest
		if err := call.Decode(&req); err != nil {
			return nil, err
		}
		return r.snapshot(ctx, call, req)
	case tools.Read:
		var req tools.ReadRequest
		if err := call.Decode(&req); err != nil {
			return nil, err
		}
		return r.read(ctx, call, req)
	case tools.Write:
		var req tools.WriteRequest
		if err := call.Decode(&req); err != nil {
			return nil, err
		}
		return r.write(call, req)
	case tools.Ls:
		var req tools.LsRequest
		if err := call.Decode(&req); err != nil {
			return nil, err
		}
		return r.ls(req)
	case tools.Sync:
		var req tools.SyncRequest
		if err := call.Decode(&req); err != nil {
			return nil, err
		}
		return r.sync(ctx, call, req)
	case tools.Download:
		var req tools.DownloadRequest
		if err := call.Decode(&req); err != nil {
			return nil, err
		}
		return r.download(ctx, call, req)
	}
	return nil, proto.Errorf(proto.CodeUnsupported, "method %q not implemented by this node", call.Method)
}

// path resolves p against the workspace, expanding a leading ~.
func (r *Runner) path(p string) (string, error) {
	if strings.ContainsRune(p, 0) {
		return "", badRequest("path contains a NUL byte")
	}
	switch {
	case p == "":
		return r.workspace, nil
	case p == "~":
		p = r.home
	case strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`):
		p = filepath.Join(r.home, p[2:])
	case !filepath.IsAbs(p):
		p = filepath.Join(r.workspace, p)
	}
	return filepath.Clean(p), nil
}

// env returns the environment commands start from: a login shell's, cached
// for a few minutes, or the worker's own.
func (r *Runner) env(sh shell) []string {
	r.envMu.Lock()
	defer r.envMu.Unlock()
	if r.baseEnv != nil && r.envFor == sh.Path && time.Since(r.envAt) < 5*time.Minute {
		return r.baseEnv
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	env, err := loginEnv(ctx, sh, r.self)
	if err != nil {
		env = os.Environ()
	}
	env = slicesDeleteTransient(env)
	r.baseEnv, r.envFor, r.envAt = env, sh.Path, time.Now()
	return env
}

func slicesDeleteTransient(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		keep := true
		for _, t := range transientEnv {
			if envKeyEqual(t, k) {
				keep = false
				break
			}
		}
		if keep {
			out = append(out, kv)
		}
	}
	return out
}

// resolveSecrets returns env with every secret:// reference replaced by the
// secret's value, fetched from the plane. The plane only answers for
// secrets scoped to this node. Values live only in the command's
// environment: they are never logged, and output is scrubbed of them on the
// plane before an agent sees it.
func (r *Runner) resolveSecrets(ctx context.Context, call *node.Call, env map[string]string) (map[string]string, error) {
	var names []string
	for _, v := range env {
		if name, ok := tools.SecretRef(v); ok && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return env, nil
	}
	if call == nil {
		return nil, badRequest("secret references need a plane connection")
	}
	var res gateway.SecretsResponse
	if err := call.CallPlane(ctx, gateway.MethodSecrets, gateway.SecretsRequest{Names: names}, &res); err != nil {
		var pe *proto.Error
		if errors.As(err, &pe) {
			return nil, pe
		}
		return nil, proto.Errorf(proto.CodeUnavailable, "resolving secrets: %v", err)
	}
	out := make(map[string]string, len(env))
	for k, v := range env {
		if name, ok := tools.SecretRef(v); ok {
			val, found := res.Values[name]
			if !found {
				return nil, proto.Errorf(proto.CodeNotFound, "secret %q is not available on this node", name)
			}
			v = val
		}
		out[k] = v
	}
	return out, nil
}

func badRequest(format string, args ...any) *proto.Error {
	return proto.Errorf(proto.CodeBadRequest, format, args...)
}

func validEnv(env map[string]string) error {
	for k, v := range env {
		if k == "" || strings.ContainsAny(k, "=\x00") || strings.ContainsRune(v, 0) {
			return badRequest("invalid environment variable %q", k)
		}
	}
	return nil
}

func duration(ms int64, def, max time.Duration, what string) (time.Duration, error) {
	if ms < 0 {
		return 0, badRequest("%s must not be negative", what)
	}
	if ms == 0 {
		return def, nil
	}
	d := time.Duration(ms) * time.Millisecond
	if d > max {
		return 0, badRequest("%s must be at most %s", what, max)
	}
	return d, nil
}

func (r *Runner) dir(p string) (string, error) {
	d, err := r.path(p)
	if err != nil {
		return "", err
	}
	fi, err := os.Stat(d)
	if err != nil {
		return "", proto.Errorf(proto.CodeNotFound, "working directory: %v", err)
	}
	if !fi.IsDir() {
		return "", badRequest("working directory %s is not a directory", d)
	}
	return d, nil
}

func fmtErr(err error) string { return err.Error() }
