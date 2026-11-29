package supervisor

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/user"
	"time"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/node"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/runner"
)

// RunWorker is the worker process: started by the supervisor as the run
// identity, it holds the plane connection and executes all agent work.
// It never sees the node key; handshakes are signed by the supervisor. It
// exits when ctx ends or the supervisor goes away (which then restarts it).
func RunWorker(ctx context.Context, socket string, log *slog.Logger) error {
	cl, err := Dial(ctx, socket)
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

	r := runner.New(runner.Options{Elevator: cl.Elevator(), Logger: log})
	c := &node.Client{
		Keys:   cl.Keys(&init.Config),
		Logger: log,
		Handler: func(ctx context.Context, call *node.Call) (any, error) {
			if call.Method == gateway.MethodSetElevation {
				return setElevation(ctx, cl, call)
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
func setElevation(ctx context.Context, cl *Client, call *node.Call) (any, error) {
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

func isDone(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}
