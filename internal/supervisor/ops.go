// Package supervisor is the privileged half of a node. The supervisor runs as
// root (or SYSTEM on Windows), has no network listener and no shell of its
// own, and does only a short list of typed operations requested over
// peer-authenticated local IPC (package ipc). Everything else, including the
// plane connection and all agent work, happens in the worker it spawns as the
// node's run identity, normally an unprivileged "fleet" user.
//
// # Operations
//
// Each operation is a proto request with validated, structured arguments.
// Who may call it depends on the peer the operating system reports:
//
//	method            caller   purpose
//	user.create       admin    create a local user (idempotent)
//	user.delete       admin    delete a local user
//	user.set_groups   admin    set a user's supplementary groups
//	worker.spawn      admin    (re)start the worker as a run identity
//	elevate.exec      worker   run one command as root/SYSTEM, per the elevation setting
//	elevate.pending   admin    list elevation requests awaiting approval
//	elevate.decide    admin    approve or deny one
//	worker.init       worker   pairing record and settings the worker needs
//	key.sign_proof    worker   sign a live handshake challenge with the node key
//	key.has_pending   worker   whether an interrupted rotation left a key
//	key.promote       worker   make that key current once the plane accepts it
//	supervisor.status worker   identity, worker and setting, for diagnostics
//	settings.set_elevation worker  change the elevation setting, if signed by the plane
//	node.update       worker   replace the node binary and restart, if signed by the plane
//	service.install   admin    not available over IPC; use the CLI
//
// settings.set_elevation and node.update are the worker methods that change
// the node. A worker caller must present a request signed with the plane key
// pinned at pairing (the dashboard's), so an agent command cannot loosen the
// setting or swap the binary by calling the supervisor itself. A locked
// elevation setting refuses changes from the plane. An update must also be
// signed by the release key built into the running binary, unless the
// elevation setting is "always" (the plane can then run anything as root
// anyway); it must match the hash the plane signed, must run, and may not
// downgrade a release. Admins need no plane signature.
//
// # Input validation
//
// Every request is decoded into a typed struct and checked before use: user
// and group names against the platform's rules, paths for being absolute,
// argv and environment for NUL bytes and size, timeouts for range. Nothing
// is passed to a shell. The package deliberately imports nothing that
// speaks to the network (enforced by TestDependencies).
//
// "admin" is root, SYSTEM or an elevated administrator. "worker" is any
// process running as the run identity (agent commands included, which is
// consistent: they could ask the worker for the same thing); admins may call
// worker methods too.
package supervisor

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/nedanwr/fleet/internal/nodestate"
)

// Method names.
const (
	MethodUserCreate     = "user.create"
	MethodUserDelete     = "user.delete"
	MethodUserSetGroups  = "user.set_groups"
	MethodWorkerSpawn    = "worker.spawn"
	MethodElevateExec    = "elevate.exec"
	MethodElevatePending = "elevate.pending"
	MethodElevateDecide  = "elevate.decide"
	MethodWorkerInit     = "worker.init"
	MethodSignProof      = "key.sign_proof"
	MethodHasPendingKey  = "key.has_pending"
	MethodPromoteKey     = "key.promote"
	MethodStatus         = "supervisor.status"
	MethodSetElevation   = "settings.set_elevation"
	MethodNodeUpdate     = "node.update"
	MethodServiceInstall = "service.install"
)

type level int

const (
	levelNone level = iota
	levelWorker
	levelAdmin
)

// required is the least privileged caller allowed for each method. Methods
// not listed do not exist.
var required = map[string]level{
	MethodUserCreate:     levelAdmin,
	MethodUserDelete:     levelAdmin,
	MethodUserSetGroups:  levelAdmin,
	MethodWorkerSpawn:    levelAdmin,
	MethodElevatePending: levelAdmin,
	MethodElevateDecide:  levelAdmin,
	MethodServiceInstall: levelAdmin,
	MethodElevateExec:    levelWorker,
	MethodWorkerInit:     levelWorker,
	MethodSignProof:      levelWorker,
	MethodHasPendingKey:  levelWorker,
	MethodPromoteKey:     levelWorker,
	MethodStatus:         levelWorker,
	MethodSetElevation:   levelWorker,
	MethodNodeUpdate:     levelWorker,
}

// UserCreate asks for a local user. Home is optional; the platform default
// is used if empty.
type UserCreate struct {
	Name string `json:"name"`
	Home string `json:"home,omitempty"`
}

// UserInfo describes a local user.
type UserInfo struct {
	Name    string `json:"name"`
	UID     string `json:"uid"` // numeric uid, or SID on Windows
	Home    string `json:"home,omitempty"`
	Created bool   `json:"created,omitempty"` // user.create made it just now
}

// UserDelete removes a local user.
type UserDelete struct {
	Name       string `json:"name"`
	RemoveHome bool   `json:"remove_home,omitempty"`
}

// UserSetGroups replaces a user's supplementary groups.
type UserSetGroups struct {
	Name   string   `json:"name"`
	Groups []string `json:"groups"`
}

// WorkerSpawn restarts the worker as AsUser ("fleet", an existing user, or
// root/SYSTEM, which needs AllowRoot) and records it as the run identity.
// An empty AsUser restarts it as the current identity.
type WorkerSpawn struct {
	AsUser    string `json:"as_user,omitempty"`
	AllowRoot bool   `json:"allow_root,omitempty"`
}

// WorkerInfo describes the running worker.
type WorkerInfo struct {
	User  string    `json:"user"`
	PID   int       `json:"pid,omitempty"`
	Since time.Time `json:"since,omitzero"`
}

// ElevateExec runs one command as root/SYSTEM. Argv is executed directly,
// with no shell; pass ["sh", "-c", script] for one. Output is streamed on the
// stdout and stderr channels.
type ElevateExec struct {
	Argv    []string          `json:"argv"`
	Cwd     string            `json:"cwd,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Timeout int64             `json:"timeout_ms,omitempty"` // default DefaultElevateTimeout
	Reason  string            `json:"reason,omitempty"`     // shown when approval is needed
}

// ElevateResult ends a successful elevate.exec. A command that ran and
// failed is still a success here, with a non-zero ExitCode.
type ElevateResult struct {
	ExitCode int   `json:"exit_code"`
	TimedOut bool  `json:"timed_out,omitempty"`
	Duration int64 `json:"duration_ms"`
}

// Elevation limits.
const (
	DefaultElevateTimeout = 10 * time.Minute
	MaxElevateTimeout     = 24 * time.Hour
	DefaultApprovalWait   = 5 * time.Minute
	// MaxPending bounds the elevation requests held for approval at once.
	MaxPending = 32
)

// Pending is an elevation request awaiting approval.
type Pending struct {
	ID        string    `json:"id"`
	Argv      []string  `json:"argv"`
	Cwd       string    `json:"cwd,omitempty"`
	EnvNames  []string  `json:"env_names,omitempty"` // sorted; values can be secrets
	Reason    string    `json:"reason,omitempty"`
	Peer      string    `json:"peer"`
	Requested time.Time `json:"requested"`
}

// Decide answers a Pending request.
type Decide struct {
	ID      string `json:"id"`
	Approve bool   `json:"approve"`
}

// WorkerInit is what the worker needs to connect to the plane.
type WorkerInit struct {
	Config    nodestate.Config `json:"config"`
	RunAs     string           `json:"run_as"`
	Elevation Elevation        `json:"elevation"`
}

// SignProof asks for a handshake signature; see node.Keys in package node.
type SignProof struct {
	Nonce   []byte `json:"nonce"`
	Time    int64  `json:"ts"`
	Pending bool   `json:"pending,omitempty"`
}

// Signature answers SignProof.
type Signature struct {
	Sig []byte `json:"sig"`
}

// HasPending answers key.has_pending.
type HasPending struct {
	Pending bool `json:"pending"`
}

// Status answers supervisor.status.
type Status struct {
	NodeID    string     `json:"node_id,omitempty"`
	RunAs     string     `json:"run_as"`
	Elevation Elevation  `json:"elevation"`
	Locked    bool       `json:"elevation_locked,omitempty"`
	Worker    WorkerInfo `json:"worker"`
	Software  string     `json:"software"`
}

var (
	unixUserRE    = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	windowsUserRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,19}$`)
	groupRE       = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_. -]{0,63}$`)
)

// ValidUserName checks a user name against the platform's rules, rejecting
// anything a command line could misread (leading dashes, spaces, paths).
func ValidUserName(name string) error {
	re := unixUserRE
	if runtime.GOOS == "windows" {
		re = windowsUserRE
	}
	if !re.MatchString(name) || strings.HasSuffix(name, ".") {
		return fmt.Errorf("invalid user name %q", name)
	}
	return nil
}

// validHome checks a home directory asked for in user.create: empty (the
// platform default) or a clean absolute path at least two levels deep, so it
// can never be / or a top-level system directory.
func validHome(home string) error {
	if home == "" {
		return nil
	}
	clean := filepath.Clean(home)
	vol := filepath.VolumeName(clean)
	depth := strings.Count(strings.Trim(filepath.ToSlash(clean[len(vol):]), "/"), "/") + 1
	if !filepath.IsAbs(home) || clean != home || strings.ContainsRune(home, 0) || len(home) > 1024 || depth < 2 {
		return fmt.Errorf("invalid home directory %q: it must be a clean absolute path at least two levels deep", home)
	}
	return nil
}

var approvalIDRE = regexp.MustCompile(`^[0-9a-f]{8}$`)

func validGroups(groups []string) error {
	if len(groups) > 64 {
		return errors.New("too many groups")
	}
	for _, g := range groups {
		if !groupRE.MatchString(g) || strings.TrimSpace(g) != g {
			return fmt.Errorf("invalid group name %q", g)
		}
	}
	return nil
}

// maxArgs bounds argv and the environment of an elevated command. (The IPC
// frame limit bounds their total size.)
const maxArgs = 4096

func (r *ElevateExec) validate() error {
	if len(r.Argv) == 0 || r.Argv[0] == "" {
		return fmt.Errorf("argv is empty")
	}
	if len(r.Argv) > maxArgs || len(r.Env) > maxArgs {
		return fmt.Errorf("at most %d arguments and %d environment variables", maxArgs, maxArgs)
	}
	for _, a := range r.Argv {
		if strings.ContainsRune(a, 0) {
			return fmt.Errorf("argv contains a NUL byte")
		}
	}
	if r.Cwd != "" && (!filepath.IsAbs(r.Cwd) || strings.ContainsRune(r.Cwd, 0)) {
		return fmt.Errorf("cwd %q is not absolute", r.Cwd)
	}
	for k, v := range r.Env {
		if k == "" || strings.ContainsAny(k, "=\x00") || strings.ContainsRune(v, 0) {
			return fmt.Errorf("invalid environment variable %q", k)
		}
	}
	if r.Timeout < 0 || time.Duration(r.Timeout)*time.Millisecond > MaxElevateTimeout {
		return fmt.Errorf("timeout must be between 0 and %s", MaxElevateTimeout)
	}
	if len(r.Reason) > 1024 {
		return fmt.Errorf("reason is too long")
	}
	return nil
}

func (r *ElevateExec) timeout() time.Duration {
	if r.Timeout == 0 {
		return DefaultElevateTimeout
	}
	return time.Duration(r.Timeout) * time.Millisecond
}
