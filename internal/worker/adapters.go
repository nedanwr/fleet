package worker

import (
	"context"
	"io"

	"github.com/nedanwr/fleet/internal/node"
	"github.com/nedanwr/fleet/internal/runner"
	"github.com/nedanwr/fleet/internal/supervisor"
)

// remoteKeys is a node.Keys that signs through the supervisor, for a worker
// paired as cfg.
type remoteKeys struct {
	c   *supervisor.Client
	cfg *node.Config
}

func (k remoteKeys) Config(context.Context) (*node.Config, error) { return k.cfg, nil }

func (k remoteKeys) SignProof(ctx context.Context, nonce []byte, ts int64, pending bool) ([]byte, error) {
	return k.c.SignProof(ctx, supervisor.SignProof{Nonce: nonce, Time: ts, Pending: pending})
}

func (k remoteKeys) HasPendingKey(ctx context.Context) (bool, error) { return k.c.HasPendingKey(ctx) }

func (k remoteKeys) PromotePendingKey(ctx context.Context) error { return k.c.PromoteKey(ctx) }

// elevator is a runner.Elevator that runs commands through the supervisor's
// elevate.exec.
type elevator struct{ c *supervisor.Client }

func (e elevator) Elevate(ctx context.Context, req runner.ElevateRequest, stdout, stderr io.Writer) (int, bool, error) {
	reason := req.Reason
	if len(reason) > 1000 {
		reason = reason[:1000]
	}
	res, err := e.c.Elevate(ctx, supervisor.ElevateExec{
		Argv: req.Argv, Cwd: req.Cwd, Env: req.Env,
		Timeout: min(req.Timeout, supervisor.MaxElevateTimeout).Milliseconds(), Reason: reason,
	}, stdout, stderr)
	if err != nil {
		return -1, false, err
	}
	return res.ExitCode, res.TimedOut, nil
}
