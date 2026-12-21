package plane

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/store"
)

// SetElevation changes a node's elevation setting (always, approve or off)
// from the dashboard. The request is signed with the plane's key and checked
// by the node's supervisor, so only the plane, not an agent command on the
// node, can change it. ref is a node ID or hostname.
func (p *Plane) SetElevation(ctx context.Context, ref, elevation string) (gateway.ElevationResult, error) {
	var res gateway.ElevationResult
	e := strings.ToLower(strings.TrimSpace(elevation))
	switch e {
	case "always", "approve", "off":
	default:
		return res, &proto.Error{Code: proto.CodeBadRequest, Message: "elevation must be always, approve or off"}
	}
	t, err := p.resolve(ctx, ref)
	if err != nil {
		return res, &proto.Error{Code: proto.CodeNotFound, Message: err.Error()}
	}
	start := p.now()
	req := gateway.SignElevation(p.key, p.id, t.ID, e, start)
	err = p.Call(ctx, t.ID, gateway.MethodSetElevation, req, nil, nil, &res)
	if err := p.auditAdmin(ctx, t, "settings.elevation", "elevation "+e, false, start, err, "elevate"); err != nil {
		return res, err
	}
	p.log.Info("elevation setting changed", "node", t.ID, "elevation", res.Elevation)
	// Update the cached profile now rather than wait for the node's next
	// profile push, so agents and the dashboard see it at once.
	if n, err := p.store.Node(ctx, t.ID); err == nil && len(n.Profile) > 0 {
		var prof gateway.Profile
		if json.Unmarshal(n.Profile, &prof) == nil {
			prof.Elevation, prof.ElevationLocked = res.Elevation, res.Locked
			data, _ := json.Marshal(prof)
			if err := p.store.SetProfile(ctx, t.ID, "", data, p.now()); err != nil {
				p.log.Warn("updating profile", "node", t.ID, "err", err)
			}
		}
	}
	return res, nil
}

// auditAdmin records an admin action (dashboard or CLI) on t, started at
// start, in the audit log. If what is set (e.g. "elevate"), unsupported
// means a node without a supervisor and becomes a message saying it cannot
// do what. It returns err, translated.
func (p *Plane) auditAdmin(ctx context.Context, t *target, tool, command string, elevated bool, start time.Time, err error, what string) error {
	entry := store.AuditEntry{
		At: start, Via: viaOf(ctx), Tool: tool, NodeID: t.ID, Hostname: t.Hostname,
		Command: command, Elevated: elevated, Duration: p.now().Sub(start).Milliseconds(),
	}
	var pe *proto.Error
	if errors.As(err, &pe) && pe.Code == proto.CodeUnsupported && what != "" {
		err = &proto.Error{Code: proto.CodeUnsupported, Message: t.Hostname + " runs without a supervisor, so it cannot " + what}
	}
	if err != nil {
		entry.Error = err.Error()
	}
	if aerr := p.store.AddAudit(context.WithoutCancel(ctx), entry); aerr != nil {
		p.log.Warn("writing audit log", "err", aerr)
	}
	return err
}

// elevationTimeout bounds a SetElevation round trip.
const elevationTimeout = 15 * time.Second
