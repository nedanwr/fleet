package plane

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nedanwr/fleet/internal/mcp"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/store"
	"github.com/nedanwr/fleet/internal/tools"
)

// This file answers fleet_storage and the dashboard's storage reads: every
// node's disks from its latest metrics sample, and, on demand, the largest
// entries of one directory, which the node measures (fleet.storage).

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
// fullest disk.
func (p *Plane) storage(ctx context.Context, t *target, path string, elevate bool) (*DirUsage, error) {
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
	err = p.Call(ctx, t.ID, tools.Storage, tools.StorageRequest{Path: path, Elevate: elevate}, nil, nil, &du.StorageResult)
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
	du, err := p.storage(ctx, t, req.Path, req.Elevate)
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
