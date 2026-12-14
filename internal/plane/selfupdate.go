package plane

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/release"
	"github.com/nedanwr/fleet/internal/release/fetch"
	"github.com/nedanwr/fleet/internal/selfupdate"
	"github.com/nedanwr/fleet/internal/store"
	"github.com/nedanwr/fleet/internal/version"
)

// ErrRestart is returned by Serve when the plane was asked to restart, after
// it shut down: the caller starts it again on its (updated) binary.
var ErrRestart = errors.New("plane: restarting")

// restartDelay lets the answer to an update or restart request reach the
// dashboard before the plane shuts down.
const restartDelay = 500 * time.Millisecond

// How long a release check is reused.
const (
	latestTTL      = 6 * time.Hour
	latestErrorTTL = 10 * time.Minute
)

// PlaneUpdateStatus says whether a newer plane release is out.
type PlaneUpdateStatus struct {
	Version   string    `json:"version"`
	Latest    string    `json:"latest,omitempty"`
	Available bool      `json:"available"`
	CheckedAt time.Time `json:"checked_at,omitzero"`
	// Error is why the release check failed.
	Error string `json:"error,omitempty"`
	// CanUpdate means the dashboard can update this plane: it is a release
	// build that knows its binary and can restart. Otherwise Reason says
	// why not, and what to do instead.
	CanUpdate bool   `json:"can_update"`
	Reason    string `json:"reason,omitempty"`
	// Node is the node release the plane hands out. Node releases come
	// apart from the plane's, so nodes may be updated to a newer version
	// than the plane runs.
	Node NodeReleaseStatus `json:"node"`
}

// PlaneUpdateResult answers an update of the plane.
type PlaneUpdateResult struct {
	From       string `json:"from"`
	To         string `json:"to,omitempty"`
	Trust      string `json:"trust,omitempty"`
	Restarting bool   `json:"restarting"`
	// Node is the node binary next to the plane, if it was updated too.
	Node string `json:"node,omitempty"`
	// Warning is something that went wrong without stopping the update.
	Warning string `json:"warning,omitempty"`
	// StartedAt is when the process that took the update started, so a
	// caller can tell its restart from any other.
	StartedAt time.Time `json:"started_at"`
}

// selfUpdater is the plane's own update state.
type selfUpdater struct {
	mu sync.Mutex
	// updating is set from the start of an update until the restart, or
	// until it fails; installing only while UpdatePlane runs; restarting
	// once a restart is scheduled, so no update starts before it.
	updating   bool
	installing bool
	restarting bool

	latestMu  sync.Mutex
	latest    string
	latestErr error
	checkedAt time.Time
}

// latestRelease is fetch.LatestPlane: node-only releases are not plane
// updates. A test hook.
var latestRelease = fetch.LatestPlane

// CheckPlaneUpdate reports whether a newer release is out, asking GitHub at
// most every few hours unless refresh is set.
func (p *Plane) CheckPlaneUpdate(ctx context.Context, refresh bool) PlaneUpdateStatus {
	st := PlaneUpdateStatus{Version: version.Version}
	st.CanUpdate, st.Reason = p.canUpdate()
	u := &p.self
	u.latestMu.Lock()
	ttl := latestTTL
	if u.latestErr != nil {
		ttl = latestErrorTTL
	}
	if refresh || u.checkedAt.IsZero() || p.now().Sub(u.checkedAt) > ttl {
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		latest, err := latestRelease(cctx, version.Version)
		cancel()
		// A canceled request says nothing about the release: keep the
		// last check.
		if ctx.Err() == nil {
			u.latest, u.latestErr, u.checkedAt = latest, err, p.now()
			if err != nil {
				p.log.Warn("checking for a newer plane release", "err", err)
			}
		}
	}
	st.Latest, st.CheckedAt = u.latest, u.checkedAt
	if u.latestErr != nil {
		st.Error = u.latestErr.Error()
	}
	u.latestMu.Unlock()
	if c, ok := release.Compare(st.Latest, version.Version); ok {
		st.Available = c > 0
	} else {
		// A development build: any release is a different build.
		st.Available = st.Latest != "" && st.Latest != version.Version
	}
	st.Node = p.nodeReleaseStatus(ctx, refresh)
	return st
}

func (p *Plane) canUpdate() (bool, string) {
	switch key, _ := release.Key(); {
	case p.exe == "":
		return false, "This plane does not know its own binary, so it cannot replace it."
	case key == nil:
		return false, "This plane is a development build without the release key, so it cannot check a release's signature. " +
			"Update it from a terminal with 'fleet plane update' (see its --allow-unsigned flag), or reinstall it with the install script."
	case p.restart == nil:
		return false, "This plane cannot restart itself. Run 'fleet plane update' and restart it."
	}
	return true, ""
}

// UpdatePlane replaces the plane's binary with release v (the newest if
// empty), checked as nodes check theirs, and the node binary beside it
// with the same release's. It does not restart: the caller calls
// RestartPlane once the answer is on its way. Only a signed release is
// accepted, never a downgrade; anything else is for 'fleet plane update'
// in a terminal.
func (p *Plane) UpdatePlane(ctx context.Context, v string) (PlaneUpdateResult, error) {
	res := PlaneUpdateResult{From: version.Version, StartedAt: p.started}
	if ok, why := p.canUpdate(); !ok {
		return res, &proto.Error{Code: proto.CodeUnsupported, Message: why}
	}
	u := &p.self
	u.mu.Lock()
	switch {
	case u.restarting:
		u.mu.Unlock()
		return res, proto.Errorf(proto.CodeUnavailable, "the plane is restarting")
	case u.updating:
		u.mu.Unlock()
		return res, proto.Errorf(proto.CodeUnavailable, "the plane is already updating")
	}
	u.updating, u.installing = true, true
	u.mu.Unlock()
	done := false
	defer func() {
		u.mu.Lock()
		u.installing = false
		if !done {
			u.updating = false
		}
		u.mu.Unlock()
	}()

	start := p.now()
	// What is installed decides what to replace and what is a downgrade:
	// the binary may have been replaced since this plane started. From
	// stays the running version.
	installed, perr := selfupdate.Installed(ctx, p.exe, version.Version)
	if perr != nil {
		p.log.Warn("the installed plane binary did not report its version; replacing it", "err", perr)
	}
	s, err := selfupdate.Prepare(ctx, selfupdate.Options{Target: p.exe, Current: installed, TargetBroken: perr != nil, Version: v})
	if err == nil {
		defer s.Close()
		if s.UpToDate {
			res.To = s.To
			// A retry finishes an update whose node binary was not replaced.
			p.updateSibling(ctx, s, &res)
			// Installed but not yet running: restart on it.
			if installed != version.Version {
				done, res.Restarting = true, true
			}
			return res, nil
		}
		err = s.Install()
	}
	what, msg := installed, ""
	if err != nil {
		if v != "" {
			what += " -> " + v
		}
		msg = err.Error()
	} else {
		what = s.Describe()
	}
	if aerr := p.auditPlaneUpdate(context.WithoutCancel(ctx), "dashboard", start, what, msg); aerr != nil {
		p.log.Warn("writing audit log", "err", aerr)
	}
	if err != nil {
		var de *release.DowngradeError
		if errors.As(err, &de) {
			return res, &proto.Error{Code: proto.CodeDenied, Message: err.Error()}
		}
		return res, err
	}
	res.To, res.Trust = s.To, s.Trust
	p.updateSibling(ctx, s, &res)
	done = true // stays "updating" until the restart
	res.Restarting = true
	p.log.Info("plane binary updated", "from", res.From, "to", res.To, "trust", res.Trust, "path", p.exe)
	return res, nil
}

// auditPlaneUpdate records an update of the plane's binary, begun at start,
// as "update plane <what>".
func (p *Plane) auditPlaneUpdate(ctx context.Context, via string, start time.Time, what, errMsg string) error {
	return p.store.AddAudit(ctx, store.AuditEntry{At: start, Via: via, Tool: "plane.update", Hostname: "plane",
		Command: "update plane " + what, Error: errMsg, Duration: p.now().Sub(start).Milliseconds()})
}

// updateSibling brings the node binary next to the plane to s's release,
// reporting the outcome in res. On an up-to-date plane, a sibling the
// release does not cover is left alone without a warning.
func (p *Plane) updateSibling(ctx context.Context, s *selfupdate.Staged, res *PlaneUpdateResult) {
	path, err := s.UpdateSibling(ctx)
	switch {
	case err == nil:
		res.Node = path
		p.log.Info("node binary next to the plane updated", "path", path, "to", s.To)
	case errors.Is(err, selfupdate.ErrNoSibling), errors.Is(err, selfupdate.ErrPlaneOnly),
		errors.Is(err, selfupdate.ErrSiblingCurrent), s.UpToDate && errors.Is(err, selfupdate.ErrSiblingLeft):
	default:
		res.Warning = fmt.Sprintf("%s was not updated: %v", path, err)
		p.log.Warn("node binary next to the plane not updated", "path", path, "err", err)
	}
}

// RestartPlane restarts the plane on its binary a moment from now, after
// the current request is answered. Serve then returns ErrRestart. It is
// refused while UpdatePlane runs: shutting down would cut it off. Once it
// is scheduled, UpdatePlane is refused until the plane restarts.
func (p *Plane) RestartPlane() error {
	if p.restart == nil {
		return &proto.Error{Code: proto.CodeUnsupported, Message: "this plane cannot restart itself"}
	}
	u := &p.self
	u.mu.Lock()
	if u.installing {
		u.mu.Unlock()
		return proto.Errorf(proto.CodeUnavailable, "the plane is updating and restarts once it is done")
	}
	if u.restarting {
		u.mu.Unlock()
		return nil
	}
	u.restarting = true
	u.mu.Unlock()
	p.log.Info("restarting the plane")
	time.AfterFunc(restartDelay, p.restart)
	return nil
}
