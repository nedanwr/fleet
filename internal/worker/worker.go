// Package worker is the unprivileged half of a node: started by the
// supervisor as the run identity, it holds the plane connection and executes
// all agent work. It reaches the supervisor only over IPC, through
// supervisor.Client, and never sees the node key.
package worker

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"time"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/node"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/release"
	"github.com/nedanwr/fleet/internal/runner"
	"github.com/nedanwr/fleet/internal/supervisor"
)

// Run is the worker process. Handshakes are signed by the supervisor. It
// exits when ctx ends or the supervisor goes away (which then restarts it).
func Run(ctx context.Context, socket string, log *slog.Logger) error {
	cl, err := supervisor.Dial(ctx, socket)
	if err != nil {
		return err
	}
	defer cl.Close()
	init, err := cl.WorkerInit(ctx)
	if err != nil {
		return err
	}
	me := init.RunAs
	if u, err := user.Current(); err == nil {
		me = u.Username // the account we actually run as
	}
	log.Info("worker running", "user", me, "pid", os.Getpid(), "elevation", init.Elevation)

	parent := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-cl.Done():
			cancel()
		case <-ctx.Done():
		}
	}()

	r := runner.New(runner.Options{Elevator: elevator{cl}, Logger: log})
	c := &node.Client{
		Keys:   remoteKeys{c: cl, cfg: &init.Config},
		Logger: log,
		Handler: func(ctx context.Context, call *node.Call) (any, error) {
			switch call.Method {
			case gateway.MethodSetElevation:
				return setElevation(ctx, cl, call)
			case gateway.MethodUpdate:
				return update(ctx, cl, call, log)
			}
			return r.Handle(ctx, call)
		},
		Profile: func() gateway.Profile {
			p := node.CollectProfile()
			r.Decorate(&p)
			p.RunAs, p.Elevation = me, string(init.Elevation)
			sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if st, err := cl.Status(sctx); err == nil {
				p.Elevation, p.ElevationLocked = string(st.Elevation), st.Locked
			}
			return p
		},
	}
	err = c.Run(ctx)
	if parent.Err() == nil && isDone(cl.Done()) {
		return errors.New("lost the connection to the supervisor")
	}
	return err
}

// setElevation passes the plane's signed request on to the supervisor, which
// checks the signature itself: the worker is not trusted to.
func setElevation(ctx context.Context, cl *supervisor.Client, call *node.Call) (any, error) {
	var req gateway.SetElevation
	if err := call.Decode(&req); err != nil {
		return nil, err
	}
	st, err := cl.SetElevation(ctx, req)
	if err != nil {
		var pe *proto.Error
		if errors.As(err, &pe) {
			return nil, pe
		}
		return nil, err
	}
	return gateway.ElevationResult{Elevation: string(st.Elevation), Locked: st.Locked}, nil
}

// update stages the binary the plane streams and asks the supervisor to
// install it. The supervisor copies it before checking anything, and checks
// the plane's signature itself: the worker is not trusted to.
func update(ctx context.Context, cl *supervisor.Client, call *node.Call, log *slog.Logger) (any, error) {
	var req gateway.UpdateRequest
	if err := call.Decode(&req); err != nil {
		return nil, err
	}
	if req.Update.Size <= 0 || req.Update.Size > release.MaxBinarySize {
		return nil, proto.Errorf(proto.CodeBadRequest, "update size %d is out of range", req.Update.Size)
	}
	f, err := os.CreateTemp("", "fleet-node-update-*")
	if err != nil {
		return nil, err
	}
	path := f.Name()
	defer os.Remove(path)
	n, err := io.Copy(f, io.LimitReader(call, req.Update.Size+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	if n != req.Update.Size {
		return nil, proto.Errorf(proto.CodeBadRequest, "received %d bytes of a %d-byte binary", n, req.Update.Size)
	}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	log.Info("binary received; handing it to the supervisor", "version", req.Update.Version, "bytes", n)
	res, err := cl.Update(ctx, supervisor.NodeUpdate{Path: path, Request: req})
	if err != nil {
		var pe *proto.Error
		if errors.As(err, &pe) {
			return nil, pe
		}
		return nil, err
	}
	return res, nil
}

func isDone(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}
