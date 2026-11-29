package supervisor

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/ipc"
	"github.com/nedanwr/fleet/internal/node"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/runner"
	"github.com/nedanwr/fleet/internal/version"
)

// Client calls a supervisor over IPC. The worker and the fleet-node CLI use
// it.
type Client struct {
	c *ipc.Client
}

// Dial connects to the supervisor at socket.
func Dial(ctx context.Context, socket string) (*Client, error) {
	nc, err := ipc.Dial(ctx, socket)
	if err != nil {
		return nil, fmt.Errorf("cannot reach the node supervisor at %s; is the fleet-node service running? (%w)", socket, err)
	}
	c, err := ipc.NewClient(nc, proto.LocalHello(proto.RoleNode, version.Version))
	if err != nil {
		return nil, err
	}
	return &Client{c: c}, nil
}

// Close closes the connection.
func (c *Client) Close() error { return c.c.Close() }

// Done is closed when the connection ends.
func (c *Client) Done() <-chan struct{} { return c.c.Done() }

func (c *Client) call(ctx context.Context, method string, params, result any) error {
	return c.c.Call(ctx, method, params, result, nil)
}

// WorkerInit fetches what the worker needs to connect to the plane.
func (c *Client) WorkerInit(ctx context.Context) (*WorkerInit, error) {
	var res WorkerInit
	return &res, c.call(ctx, MethodWorkerInit, nil, &res)
}

// Status reports the supervisor's identity, worker and elevation setting.
func (c *Client) Status(ctx context.Context) (*Status, error) {
	var res Status
	return &res, c.call(ctx, MethodStatus, nil, &res)
}

// Elevate runs a command as root/SYSTEM, copying its output to stdout and
// stderr as it arrives.
func (c *Client) Elevate(ctx context.Context, req ElevateExec, stdout, stderr io.Writer) (*ElevateResult, error) {
	var res ElevateResult
	err := c.c.Call(ctx, MethodElevateExec, req, &res, func(ch proto.Channel, data []byte) {
		switch ch {
		case proto.ChannelStdout:
			stdout.Write(data) //nolint:errcheck
		case proto.ChannelStderr:
			stderr.Write(data) //nolint:errcheck
		}
	})
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// Pending lists elevation requests awaiting approval.
func (c *Client) Pending(ctx context.Context) ([]Pending, error) {
	var res []Pending
	return res, c.call(ctx, MethodElevatePending, nil, &res)
}

// Decide approves or denies a pending elevation request.
func (c *Client) Decide(ctx context.Context, id string, approve bool) error {
	return c.call(ctx, MethodElevateDecide, Decide{ID: id, Approve: approve}, nil)
}

// SetElevation changes the elevation setting. A worker passes the request the
// plane signed; an admin may pass an unsigned one.
func (c *Client) SetElevation(ctx context.Context, req gateway.SetElevation) (*Status, error) {
	var res Status
	return &res, c.call(ctx, MethodSetElevation, req, &res)
}

// SpawnWorker restarts the worker, optionally as a new run identity.
func (c *Client) SpawnWorker(ctx context.Context, req WorkerSpawn) (*WorkerInfo, error) {
	var res WorkerInfo
	return &res, c.call(ctx, MethodWorkerSpawn, req, &res)
}

// CreateUser creates a local user if it does not exist.
func (c *Client) CreateUser(ctx context.Context, req UserCreate) (*UserInfo, error) {
	var res UserInfo
	return &res, c.call(ctx, MethodUserCreate, req, &res)
}

// DeleteUser deletes a local user.
func (c *Client) DeleteUser(ctx context.Context, req UserDelete) error {
	return c.call(ctx, MethodUserDelete, req, nil)
}

// SetGroups replaces a user's supplementary groups.
func (c *Client) SetGroups(ctx context.Context, req UserSetGroups) error {
	return c.call(ctx, MethodUserSetGroups, req, nil)
}

// Keys returns a node.Keys that signs through the supervisor, for a worker
// paired as cfg.
func (c *Client) Keys(cfg *node.Config) node.Keys { return remoteKeys{c: c, cfg: cfg} }

type remoteKeys struct {
	c   *Client
	cfg *node.Config
}

func (k remoteKeys) Config(context.Context) (*node.Config, error) { return k.cfg, nil }

func (k remoteKeys) SignProof(ctx context.Context, nonce []byte, ts int64, pending bool) ([]byte, error) {
	var res Signature
	err := k.c.call(ctx, MethodSignProof, SignProof{Nonce: nonce, Time: ts, Pending: pending}, &res)
	var pe *proto.Error
	if errors.As(err, &pe) && pe.Code == proto.CodeNotFound {
		return nil, node.ErrNoPendingKey
	}
	return res.Sig, err
}

func (k remoteKeys) HasPendingKey(ctx context.Context) (bool, error) {
	var res HasPending
	err := k.c.call(ctx, MethodHasPendingKey, nil, &res)
	return res.Pending, err
}

func (k remoteKeys) PromotePendingKey(ctx context.Context) error {
	return k.c.call(ctx, MethodPromoteKey, nil, nil)
}

// Elevator returns a runner.Elevator that runs commands through the
// supervisor's elevate.exec.
func (c *Client) Elevator() runner.Elevator { return elevator{c} }

type elevator struct{ c *Client }

func (e elevator) Elevate(ctx context.Context, req runner.ElevateRequest, stdout, stderr io.Writer) (int, bool, error) {
	reason := req.Reason
	if len(reason) > 1000 {
		reason = reason[:1000]
	}
	res, err := e.c.Elevate(ctx, ElevateExec{
		Argv: req.Argv, Cwd: req.Cwd, Env: req.Env,
		Timeout: min(req.Timeout, MaxElevateTimeout).Milliseconds(), Reason: reason,
	}, stdout, stderr)
	if err != nil {
		return -1, false, err
	}
	return res.ExitCode, res.TimedOut, nil
}
