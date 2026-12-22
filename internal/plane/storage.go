package plane

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nedanwr/fleet/internal/keys"
	"github.com/nedanwr/fleet/internal/mcp"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/store"
	"github.com/nedanwr/fleet/internal/tools"
)

// This file answers fleet_storage and the dashboard's storage reads: every
// node's disks from its latest metrics sample, and, on demand, the largest
// entries of one directory, which the node measures (fleet.storage). While
// switched on, it also scans every online node's disks at an interval.

// staleSample is the age past which a node's latest sample is stale; nodes
// sample every 30 seconds.
const staleSample = 2 * time.Minute

// maxStoragePath bounds a scanned path, so that a node's error naming it
// fits a reply frame.
const maxStoragePath = 4096

// DiskUsage is one disk of a node's latest sample, in bytes.
type DiskUsage struct {
	Path    string  `json:"path"`
	Total   uint64  `json:"total"`
	Used    uint64  `json:"used"`
	Free    uint64  `json:"free"`
	Percent float64 `json:"percent"`
}

// NodeDisks is a node's disks as of its latest sample.
type NodeDisks struct {
	ID       string      `json:"id"`
	Hostname string      `json:"hostname"`
	Online   bool        `json:"online"`
	At       time.Time   `json:"at,omitzero"` // when the latest sample came; zero if none
	Stale    bool        `json:"stale"`       // no sample, or older than staleSample
	Disks    []DiskUsage `json:"disks"`       // fullest first
}

// DirUsage is what takes the space in one directory of a node.
type DirUsage struct {
	ID       string      `json:"id"`
	Hostname string      `json:"hostname"`
	At       time.Time   `json:"at,omitzero"` // as in NodeDisks
	Disks    []DiskUsage `json:"disks"`       // as in NodeDisks
	tools.StorageResult
	Elevated bool `json:"elevated"`
}

// disks returns a node's disks from its latest sample, fullest first, and
// when the sample came (zero if there is none).
func (p *Plane) disks(ctx context.Context, nodeID string) ([]DiskUsage, time.Time, error) {
	m, at, err := p.store.LatestMetrics(ctx, nodeID)
	if errors.Is(err, store.ErrNotFound) {
		return []DiskUsage{}, time.Time{}, nil
	} else if err != nil {
		return nil, at, err
	}
	ds := make([]DiskUsage, 0, len(m.Disks))
	for _, d := range m.Disks {
		ds = append(ds, DiskUsage{d.Path, d.Total, d.Used, d.Total - d.Used, float64(d.Used) * 100 / float64(max(d.Total, 1))})
	}
	slices.SortStableFunc(ds, func(a, b DiskUsage) int { return cmp.Compare(b.Percent, a.Percent) })
	return ds, at, nil
}

// fleetDisks returns every node's disks that the caller may see, the
// nodes with the fullest disk first and those without a sample last.
func (p *Plane) fleetDisks(ctx context.Context) ([]NodeDisks, error) {
	nodes, err := p.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]NodeDisks, 0, len(nodes))
	for _, n := range nodes {
		if p.refuseLocal(ctx, n.ID, n.TailscaleID, n.Hostname) != nil {
			continue
		}
		ds, at, err := p.disks(ctx, n.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, NodeDisks{n.ID, n.Hostname, n.Online, at, at.IsZero() || p.now().Sub(at) > staleSample, ds})
	}
	fullest := func(n NodeDisks) float64 {
		if len(n.Disks) == 0 {
			return -1
		}
		return n.Disks[0].Percent
	}
	slices.SortStableFunc(out, func(a, b NodeDisks) int { return cmp.Compare(fullest(b), fullest(a)) })
	return out, nil
}

// storage measures the entries of path on t, by default the root of its
// fullest disk; auto is as in tools.StorageRequest.
func (p *Plane) storage(ctx context.Context, t NodeStatus, path string, elevate, auto bool) (*DirUsage, error) {
	ds, at, err := p.disks(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	if path == "" {
		if len(ds) == 0 {
			return nil, proto.Errorf(proto.CodeBadRequest, "%s has sent no disk sample yet; pass a path", t.Hostname)
		}
		path = ds[0].Path
	}
	if len(path) > maxStoragePath {
		return nil, proto.Errorf(proto.CodeBadRequest, "path is longer than %d bytes", maxStoragePath)
	}
	if _, ok := tools.SecretRef(path); ok || strings.ContainsRune(path, 0) {
		return nil, proto.Errorf(proto.CodeBadRequest, "path %q is not a directory", path)
	}
	du := &DirUsage{ID: t.ID, Hostname: t.Hostname, At: at, Disks: ds, Elevated: elevate}
	err = p.Call(ctx, t.ID, tools.Storage, tools.StorageRequest{Path: path, Elevate: elevate, Auto: auto}, nil, nil, &du.StorageResult)
	var pe *proto.Error
	if errors.As(err, &pe) && pe.Code == proto.CodeUnsupported {
		return nil, proto.Errorf(proto.CodeUnsupported, "scanning storage needs fleet-node v0.1.0-beta.6 or later; update it with: fleet node update %s", t.ID)
	} else if err != nil {
		return nil, err
	}
	du.Entries = du.Entries[:min(len(du.Entries), tools.StorageTop)]
	if du.Entries == nil {
		du.Entries = []tools.StorageEntry{}
	}
	return du, nil
}

// autoScanMinutes are the intervals automatic scans may have. A disk's scan
// may take tools.StorageAutoLimit, so none is much shorter.
var autoScanMinutes = []int{30, 60, 360, 1440}

// autoScanTick is how often runAutoScan looks for disks that are due.
var autoScanTick = time.Minute

// AutoScanSetting says whether automatic storage scans are on, and how long
// after one scan of a disk the next begins.
type AutoScanSetting struct {
	Enabled      bool `json:"enabled"`
	EveryMinutes int  `json:"every_minutes"`
}

// AutoScan is the latest automatic scan of a node's disk.
type AutoScan struct {
	Disk string    `json:"disk"` // as in DiskUsage; Path is where it resolved to
	At   time.Time `json:"at"`   // when the scan finished
	tools.StorageResult
	Elevated bool `json:"elevated"`
}

// loadAutoScan returns the stored setting, by default off and hourly.
func (p *Plane) loadAutoScan() AutoScanSetting {
	def := AutoScanSetting{EveryMinutes: 60}
	b, err := os.ReadFile(p.autoScanPath)
	if errors.Is(err, os.ErrNotExist) {
		return def
	}
	var set AutoScanSetting
	if err != nil || json.Unmarshal(b, &set) != nil || !slices.Contains(autoScanMinutes, set.EveryMinutes) {
		p.log.Warn("automatic storage scans are off: their setting cannot be read", "path", p.autoScanPath, "err", err)
		return def
	}
	return set
}

// setAutoScan changes the setting, keeping what is nil, stores it if that
// changed anything, and starts or stops automatic scans to match.
func (p *Plane) setAutoScan(enabled *bool, everyMinutes *int) (set AutoScanSetting, changed bool, err error) {
	p.autoScanMu.Lock()
	defer p.autoScanMu.Unlock()
	old := p.Info().AutoScan
	set = old
	if enabled != nil {
		set.Enabled = *enabled
	}
	if everyMinutes != nil {
		set.EveryMinutes = *everyMinutes
	}
	if set == old {
		return set, false, nil
	}
	b, _ := json.Marshal(set)
	if err := keys.WriteFileAtomic(p.autoScanPath, b, 0o600); err != nil {
		return set, false, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.autoScan = set
	if set.Enabled && p.stopAuto == nil && !p.closed {
		p.startAutoScan()
	} else if !set.Enabled && p.stopAuto != nil {
		p.stopAuto()
		p.stopAuto = nil
	}
	return set, true, nil
}

// startAutoScan starts runAutoScan. The caller holds p.mu, except in New.
func (p *Plane) startAutoScan() {
	ctx, cancel := context.WithCancel(context.Background())
	p.stopAuto = cancel
	p.autoScans.Go(func() { p.runAutoScan(ctx) })
}

// runAutoScan scans the disks of every online node as they fall due, those
// of one node in turn, until ctx ends.
func (p *Plane) runAutoScan(ctx context.Context) {
	type round struct {
		sync.Mutex                      // held while the node's disks are scanned
		began      map[string]time.Time // each disk's last scan
	}
	rounds := map[string]*round{}
	tick := time.NewTicker(autoScanTick)
	defer tick.Stop()
	for {
		// The plane itself asks, so its own machine is included.
		nodes, err := p.fleetDisks(WithVia(ctx, "local"))
		if err != nil && ctx.Err() == nil {
			p.log.Warn("automatic storage scans", "err", err)
		}
		for _, n := range nodes {
			r := rounds[n.ID]
			if r == nil {
				r = &round{began: map[string]time.Time{}}
				rounds[n.ID] = r
			}
			if n.Online && r.TryLock() {
				p.autoScans.Go(func() {
					defer r.Unlock()
					p.scanDisks(ctx, n, r.began)
				})
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// scanDisks scans n's disks that are due, by when each one's last scan began,
// the longest waiting first, and keeps the results. A scan takes minutes, so
// the disks and the interval are read anew before each.
func (p *Plane) scanDisks(ctx context.Context, n NodeDisks, began map[string]time.Time) {
	for {
		ds, at, err := p.disks(ctx, n.ID)
		if err != nil || len(ds) == 0 || p.now().Sub(at) > staleSample {
			return
		}
		d := slices.MinFunc(ds, func(a, b DiskUsage) int { return began[a.Path].Compare(began[b.Path]) })
		every := time.Duration(p.Info().AutoScan.EveryMinutes) * time.Minute
		if p.now().Sub(began[d.Path]) < every {
			return
		}
		began[d.Path] = p.now()
		du, err := p.storage(ctx, NodeStatus{ID: n.ID, Hostname: n.Hostname}, d.Path, false, true)
		if pe := (*proto.Error)(nil); errors.As(err, &pe) && pe.Code == proto.CodeUnavailable {
			// The node dropped the call, or, if not retryable, runs an
			// on-demand scan: the disk's turn comes again at a next tick.
			if !pe.Retryable {
				delete(began, d.Path)
			}
			return
		} else if err != nil {
			p.log.Debug("automatic storage scan", "node", n.ID, "disk", d.Path, "err", err)
			continue
		}
		p.mu.Lock()
		// Not for a node revoked meanwhile, whose results are gone.
		if p.sessions[n.ID] != nil {
			p.scans[n.ID] = append(slices.DeleteFunc(p.scans[n.ID], func(s AutoScan) bool {
				return s.Disk == d.Path || !slices.ContainsFunc(ds, func(o DiskUsage) bool { return o.Path == s.Disk })
			}), AutoScan{d.Path, p.now(), du.StorageResult, false})
		}
		p.mu.Unlock()
	}
}

// --- fleet_storage ---

const descStorage = `Disk space across the fleet, and what takes it. With no node: every node's disks from its latest metrics sample, fullest first. With a node: its disks and the 20 largest entries directly inside a directory (default: the root of its fullest disk), each with everything beneath it. The directory itself may be a link and is resolved; inside it, the scan does not follow links and stays on one filesystem. It runs on demand and stops after 35 seconds with what it has; pass elevate=true to also measure what the node's user cannot read.`

type storageArgs struct {
	Node    string `json:"node" desc:"Node hostname or ID; omit for every node's disks"`
	Path    string `json:"path" desc:"Directory to break down; relative paths are under the node's workspace"`
	Elevate bool   `json:"elevate" desc:"Scan as root/SYSTEM, to measure what the node's user cannot read"`
}

func (p *Plane) toolStorage(ctx context.Context, a *audit, args json.RawMessage) (*mcp.Result, error) {
	var req storageArgs
	if err := decode(args, &req); err != nil {
		return nil, err
	}
	size := func(n uint64) string { return humanSize(int64(n)) + "B" }
	disks := func(w *strings.Builder, ds []DiskUsage, at time.Time) {
		if at.IsZero() {
			w.WriteString("  no metrics yet\n")
			return
		}
		for _, d := range ds {
			fmt.Fprintf(w, "  %s: %s used, %s free of %s (%.0f%%)\n", d.Path, size(d.Used), size(d.Free), size(d.Total), d.Percent)
		}
	}
	sampled := func(at time.Time) string {
		if at.IsZero() {
			return ""
		}
		stale := ""
		if p.now().Sub(at) > staleSample {
			stale = ", stale"
		}
		return fmt.Sprintf(" (sampled %s ago%s)", Ago(p.now().Sub(at)), stale)
	}
	var w strings.Builder
	if req.Node == "" {
		if req.Path != "" || req.Elevate {
			return nil, errors.New("path and elevate need a node")
		}
		nodes, err := p.fleetDisks(ctx)
		if err != nil {
			return nil, err
		}
		if len(nodes) == 0 {
			return mcp.Text("No nodes to show."), nil
		}
		for _, n := range nodes {
			fmt.Fprintf(&w, "%s%s:\n", n.Hostname, sampled(n.At))
			disks(&w, n.Disks, n.At)
		}
		return mcp.Text(w.String()), nil
	}
	t, err := p.online(ctx, a, req.Node)
	if err != nil {
		return nil, err
	}
	a.Command, a.Elevated = strings.TrimSpace("storage "+req.Path), req.Elevate
	du, err := p.storage(ctx, t.NodeStatus, req.Path, req.Elevate, false)
	if pe := (*proto.Error)(nil); errors.As(err, &pe) {
		return nil, fmt.Errorf("%s: %s", t.Hostname, pe.Message) // already says what to do
	} else if err != nil {
		return nil, callErr(t, err)
	}
	a.Elevated = du.Elevated
	fmt.Fprintf(&w, "%s%s:\n", t.Hostname, sampled(du.At))
	disks(&w, du.Disks, du.At)
	fmt.Fprintf(&w, "\n%q: %s in all; largest entries:\n", du.Path, size(du.Total))
	for _, e := range du.Entries {
		fmt.Fprintf(&w, "  %8s  %q\n", size(e.Size), e.Name)
	}
	if du.Unreadable > 0 {
		fmt.Fprintf(&w, "%d files or folders could not be read, so sizes may be low", du.Unreadable)
		if !du.Elevated {
			w.WriteString("; elevate=true reads them")
		}
		w.WriteString(".\n")
	}
	if du.Partial {
		fmt.Fprintf(&w, "Partial: the scan stopped after %s; scan a folder further down for a full answer.\n", tools.StorageLimit)
	}
	return mcp.Text(w.String()), nil
}
