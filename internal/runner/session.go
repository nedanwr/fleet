package runner

import (
	"context"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/nedanwr/fleet/internal/node"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/tools"
)

// session is a persistent shell: each command runs in a fresh process that
// starts in the directory and environment the previous one ended with.
// Exported variables and the working directory carry over; shell functions,
// aliases and unexported variables do not.
type session struct {
	id string
	sh shell

	mu       sync.Mutex // held while a command runs
	st       state
	lastUsed time.Time
}

func (r *Runner) shell(ctx context.Context, call *node.Call, req tools.ShellRequest) (*tools.ShellResult, error) {
	switch req.Action {
	case "", "run":
	case "list":
		return &tools.ShellResult{Sessions: r.listSessions()}, nil
	case "close":
		r.mu.Lock()
		_, ok := r.sessions[req.Session]
		delete(r.sessions, req.Session)
		r.mu.Unlock()
		if !ok {
			return nil, proto.Errorf(proto.CodeNotFound, "no shell session %q", req.Session)
		}
		return &tools.ShellResult{Session: req.Session, Closed: true}, nil
	default:
		return nil, badRequest("unknown shell action %q; use run, list or close", req.Action)
	}
	if err := validEnv(req.Env); err != nil {
		return nil, err
	}
	timeout, err := duration(req.TimeoutMS, tools.DefaultShellRun, time.Hour, "timeout_ms")
	if err != nil {
		return nil, err
	}
	env, err := r.resolveSecrets(ctx, call, req.Env)
	if err != nil {
		return nil, err
	}
	sess, err := r.session(req)
	if err != nil {
		return nil, err
	}
	if !sess.mu.TryLock() {
		return nil, &proto.Error{Code: proto.CodeUnavailable, Retryable: true,
			Message: "the session is busy running another command"}
	}
	defer sess.mu.Unlock()
	defer func() { sess.lastUsed = time.Now() }()
	for k, v := range env {
		sess.st.env = setEnv(sess.st.env, k, v)
	}
	res := &tools.ShellResult{Session: sess.id, Shell: sess.sh.Name}
	if req.Command != "" {
		s := r.newStep(req.Command, req.Command, req.Elevate)
		rctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		j := &job{sh: sess.sh, started: time.Now(), cancel: cancel, done: make(chan struct{}),
			steps: []*step{s}, state: tools.JobRunning}
		defer r.track(j)()
		r.runJob(rctx, j, &sess.st, true, env, req.Reason)
		if res.Result, err = r.result(ctx, call, j, 0); err != nil {
			return nil, err
		}
	}
	res.Cwd = sess.st.cwd
	return res, nil
}

var errTooManySessions = &proto.Error{Code: proto.CodeUnavailable, Message: "too many open shell sessions; close some first"}

// session returns the named session, or opens a new one.
func (r *Runner) session(req tools.ShellRequest) (*session, error) {
	r.mu.Lock()
	r.pruneSessionsLocked()
	if req.Session != "" {
		s := r.sessions[req.Session]
		r.mu.Unlock()
		if s == nil {
			return nil, proto.Errorf(proto.CodeNotFound,
				"no shell session %q (sessions close after %s idle and do not survive a node restart); omit session to open a new one",
				req.Session, maxShellIdle)
		}
		return s, nil
	}
	full := len(r.sessions) >= maxSessions
	r.mu.Unlock()
	if full {
		return nil, errTooManySessions
	}
	sh, err := findShell(req.Shell)
	if err != nil {
		return nil, badRequest("%v", err)
	}
	cwd, err := r.dir(req.Cwd)
	if err != nil {
		return nil, err
	}
	s := &session{id: newID("s-"), sh: sh, st: state{cwd: cwd, env: slices.Clone(r.env(sh))}, lastUsed: time.Now()}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.sessions) >= maxSessions { // recheck: opens race while the lock is released
		return nil, errTooManySessions
	}
	r.sessions[s.id] = s
	return s, nil
}

// pruneSessionsLocked closes sessions idle longer than maxShellIdle. The
// caller holds r.mu.
func (r *Runner) pruneSessionsLocked() {
	for id, s := range r.sessions {
		if s.mu.TryLock() {
			idle := time.Since(s.lastUsed)
			s.mu.Unlock()
			if idle > maxShellIdle {
				delete(r.sessions, id)
			}
		}
	}
}

func (r *Runner) listSessions() []tools.ShellInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneSessionsLocked()
	out := []tools.ShellInfo{}
	for _, s := range r.sessions {
		info := tools.ShellInfo{ID: s.id, Shell: s.sh.Name}
		if s.mu.TryLock() {
			info.Cwd, info.LastUsed = s.st.cwd, s.lastUsed
			s.mu.Unlock()
		} else {
			info.Cwd, info.LastUsed = "(running a command)", time.Now()
		}
		out = append(out, info)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].LastUsed.After(out[b].LastUsed) })
	return out
}
