package supervisor

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"maps"
	"os"
	"os/exec"
	"slices"
	"time"

	"github.com/nedanwr/fleet/internal/ipc"
	"github.com/nedanwr/fleet/internal/proto"
)

// elevate runs one command as the supervisor's own (root/SYSTEM) user, after
// checking the node's elevation setting. The setting is read on every call,
// so changing it takes effect immediately.
func (s *Supervisor) elevate(ctx context.Context, call *ipc.Call) (any, error) {
	var req ElevateExec
	if err := call.Decode(&req); err != nil {
		return nil, err
	}
	if err := req.validate(); err != nil {
		return nil, badRequest(err)
	}
	switch s.settings().Elevation {
	case ElevationOff:
		s.log().Warn("elevated command refused: elevation is off", "argv", req.Argv, "peer", call.Peer)
		return nil, &proto.Error{Code: proto.CodeDenied, Message: "elevation is off on this node"}
	case ElevationApprove:
		if err := s.awaitApproval(ctx, call.Peer, &req); err != nil {
			return nil, err
		}
	}
	return s.runElevated(ctx, call, &req)
}

func (s *Supervisor) runElevated(ctx context.Context, call *ipc.Call, req *ElevateExec) (*ElevateResult, error) {
	tctx, cancel := context.WithTimeout(ctx, req.timeout())
	defer cancel()
	cmd := exec.CommandContext(tctx, req.Argv[0], req.Argv[1:]...)
	setProcessGroup(cmd)
	cmd.Dir = req.Cwd
	cmd.Env = os.Environ()
	keys := make([]string, 0, len(req.Env))
	for k := range req.Env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		cmd.Env = append(cmd.Env, k+"="+req.Env[k])
	}
	cmd.Stdout = call.StreamWriter(proto.ChannelStdout)
	cmd.Stderr = call.StreamWriter(proto.ChannelStderr)

	start := time.Now()
	err := cmd.Run()
	res := &ElevateResult{Duration: time.Since(start).Milliseconds()}
	if cmd.ProcessState == nil {
		s.log().Warn("elevated command failed to start", "argv", req.Argv, "peer", call.Peer, "err", err)
		var ee *exec.Error
		if errors.As(err, &ee) {
			return nil, proto.Errorf(proto.CodeNotFound, "%v", err)
		}
		return nil, proto.Errorf(proto.CodeBadRequest, "starting %s: %v", req.Argv[0], err)
	}
	res.ExitCode = cmd.ProcessState.ExitCode()
	res.TimedOut = errors.Is(tctx.Err(), context.DeadlineExceeded)
	cancelled := ctx.Err() != nil
	// The node's own record; the plane's audit log tags these calls as
	// elevated too.
	s.log().Info("elevated command", "argv", req.Argv, "cwd", req.Cwd, "env", keys, "peer", call.Peer,
		"exit_code", res.ExitCode, "timed_out", res.TimedOut, "cancelled", cancelled, "duration_ms", res.Duration)
	if cancelled {
		return nil, &proto.Error{Code: proto.CodeCancelled, Message: "cancelled"}
	}
	return res, nil
}

type approval struct {
	Pending
	decided chan bool
}

// awaitApproval holds an elevated command until an admin approves or denies
// it, or ApprovalWait passes.
func (s *Supervisor) awaitApproval(ctx context.Context, peer ipc.Peer, req *ElevateExec) error {
	b := make([]byte, 4)
	rand.Read(b) //nolint:errcheck // never fails
	a := &approval{
		Pending: Pending{ID: hex.EncodeToString(b), Argv: req.Argv, Cwd: req.Cwd, EnvNames: slices.Sorted(maps.Keys(req.Env)),
			Reason: req.Reason, Peer: peer.String(), Requested: time.Now()},
		decided: make(chan bool, 1),
	}
	s.mu.Lock()
	if s.approvals == nil {
		s.approvals = map[string]*approval{}
	}
	if len(s.approvals) >= MaxPending {
		s.mu.Unlock()
		return proto.Errorf(proto.CodeUnavailable, "%d elevated commands are already awaiting approval", MaxPending)
	}
	s.approvals[a.ID] = a
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.approvals, a.ID)
		s.mu.Unlock()
	}()

	wait := s.ApprovalWait
	if wait <= 0 {
		wait = DefaultApprovalWait
	}
	s.log().Warn("elevated command awaiting approval", "id", a.ID, "argv", req.Argv, "env", a.EnvNames,
		"reason", req.Reason, "peer", peer, "approve_with", "fleet node approvals approve "+a.ID)
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case ok := <-a.decided:
		if !ok {
			return &proto.Error{Code: proto.CodeDenied, Message: "an administrator denied elevation"}
		}
		return nil
	case <-t.C:
		s.log().Warn("elevated command not approved in time", "id", a.ID)
		return proto.Errorf(proto.CodeDenied, "elevation was not approved within %s", wait)
	case <-ctx.Done():
		s.log().Warn("elevated command cancelled while awaiting approval", "id", a.ID)
		return &proto.Error{Code: proto.CodeCancelled, Message: "cancelled while awaiting approval"}
	}
}

func (s *Supervisor) pending() []Pending {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Pending, 0, len(s.approvals))
	for _, a := range s.approvals {
		out = append(out, a.Pending)
	}
	slices.SortFunc(out, func(a, b Pending) int { return a.Requested.Compare(b.Requested) })
	return out
}

func (s *Supervisor) decide(d Decide, by ipc.Peer) error {
	s.mu.Lock()
	a := s.approvals[d.ID]
	s.mu.Unlock()
	if a == nil {
		return proto.Errorf(proto.CodeNotFound, "no pending elevation request %q", d.ID)
	}
	select {
	case a.decided <- d.Approve:
		s.log().Info("elevation decided", "id", d.ID, "approved", d.Approve, "by", by)
		return nil
	default:
		return proto.Errorf(proto.CodeNotFound, "request %q was already decided", d.ID)
	}
}
