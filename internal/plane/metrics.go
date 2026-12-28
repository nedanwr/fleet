package plane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/mcp"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/store"
)

// This file keeps node metrics: the samples nodes send every 30 seconds,
// stored for a day as sent and for 30 days as 5-minute averages, and read
// by fleet_metrics and the dashboard.

// metricsPoints is how many history points a read returns unless asked for
// more.
const metricsPoints = 60

// Limits on the samples a node sends: at most one every metricsEvery, with
// up to maxDisks disks whose paths are up to maxDiskPath bytes, and values
// no machine reaches, so reads neither overflow nor average to +Inf.
const (
	metricsEvery = 10 * time.Second
	maxDisks     = 64
	maxDiskPath  = 1024
	maxBytes     = 1 << 50                  // 1 PiB
	maxRate      = 1e12                     // bytes per second
	maxLoad      = 1e6                      // load average
	maxUptime    = 100 * 365 * 24 * 60 * 60 // seconds
)

// NodeMetrics is a node's latest sample and its history over a window.
type NodeMetrics struct {
	ID       string               `json:"id"`
	Hostname string               `json:"hostname"`
	At       time.Time            `json:"at,omitzero"` // when the latest sample came
	Latest   *gateway.Metrics     `json:"latest"`      // nil until the node sends one
	Window   int64                `json:"window"`      // seconds of history
	Step     int64                `json:"step"`        // seconds per history point
	History  []store.MetricsPoint `json:"history"`
}

type sample struct {
	nodeID string
	at     time.Time
	m      gateway.Metrics
}

func (s *session) putMetrics(body json.RawMessage) error {
	var m gateway.Metrics
	if err := json.Unmarshal(body, &m); err != nil {
		return proto.Errorf(proto.CodeBadRequest, "bad metrics: %v", err)
	}
	bad := len(m.Disks) > maxDisks || m.CPU != nil && (*m.CPU < 0 || *m.CPU > 100) || len(m.Load) != 0 && len(m.Load) != 3 ||
		m.MemTotal > maxBytes || m.MemUsed > m.MemTotal || m.MemAvail > m.MemTotal || m.SwapTotal > maxBytes || m.SwapUsed > m.SwapTotal ||
		m.NetIn < 0 || m.NetIn > maxRate || m.NetOut < 0 || m.NetOut > maxRate || m.Uptime < 0 || m.Uptime > maxUptime
	for _, l := range m.Load {
		bad = bad || l < 0 || l > maxLoad
	}
	for _, d := range m.Disks {
		bad = bad || len(d.Path) > maxDiskPath || d.Total > maxBytes || d.Used > d.Total
	}
	if bad {
		return proto.Errorf(proto.CodeBadRequest, "bad metrics: a value is out of range")
	}
	now := s.plane.now()
	if now.Sub(s.lastMetrics) < metricsEvery {
		return proto.Errorf(proto.CodeBadRequest, "metrics sent too often: at most one sample every %s", metricsEvery)
	}
	select {
	case s.plane.samples <- sample{s.nodeID, now, m}:
		s.lastMetrics = now
		return nil
	default:
		return proto.Errorf(proto.CodeUnavailable, "plane busy: sample dropped")
	}
}

// keepMetrics stores the samples sessions queue, off their readers, and
// rolls up and prunes stored ones at start and every 5 minutes, until ctx
// ends; then it stores the samples still queued, which nothing adds to once
// Close has ended the sessions.
func (p *Plane) keepMetrics(ctx context.Context) {
	defer close(p.metricsDone)
	put := func(s sample) {
		if err := p.store.PutMetrics(context.Background(), s.nodeID, s.at, s.m); err != nil {
			p.log.Error("storing metrics", "node", s.nodeID, "err", err)
		}
	}
	rollup := func() {
		if err := p.store.RollupMetrics(ctx, p.now()); err != nil && ctx.Err() == nil {
			p.log.Warn("rolling up metrics", "err", err)
		}
	}
	rollup()
	tick := time.NewTicker(store.MetricsRollup)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			for len(p.samples) > 0 {
				put(<-p.samples)
			}
			return
		case <-tick.C:
			rollup()
		case s := <-p.samples:
			put(s)
		}
	}
}

// parseWindow reads a history window written like 1h or 7d; "" is 1h.
func parseWindow(s string) (time.Duration, error) {
	if s == "" {
		return time.Hour, nil
	}
	win, err := time.ParseDuration(s)
	if days, ok := strings.CutSuffix(s, "d"); ok {
		var n int
		n, err = strconv.Atoi(days)
		win = time.Duration(min(max(n, 0), 31)) * 24 * time.Hour // no overflow
	}
	if err != nil || win < time.Minute || win > store.MetricsHistory {
		return 0, fmt.Errorf("window %q: give a duration from 1m to 30d, like 1h or 7d", s)
	}
	return win, nil
}

// metrics returns t's latest sample and its history over win in about
// points steps.
func (p *Plane) metrics(ctx context.Context, t *target, win time.Duration, points int) (*NodeMetrics, error) {
	step := max(win/time.Duration(points), 30*time.Second).Round(time.Second)
	since := p.now().Add(-win)
	if win > store.MetricsFull {
		// Past a day only 5-minute averages are kept: a point must neither
		// split one nor start inside one.
		step = (step + store.MetricsRollup - 1) / store.MetricsRollup * store.MetricsRollup
		since = since.Truncate(store.MetricsRollup)
	}
	nm := &NodeMetrics{ID: t.ID, Hostname: t.Hostname, Window: int64(win.Seconds()), Step: int64(step.Seconds())}
	m, at, err := p.store.LatestMetrics(ctx, t.ID)
	if err == nil {
		nm.Latest, nm.At = &m, at
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	nm.History, err = p.store.MetricsHistory(ctx, t.ID, since, step)
	return nm, err
}

// --- fleet_metrics ---

const descMetrics = `A node's load over time: CPU, load average, memory, swap, disks and network, sampled every 30 seconds. Returns the latest sample and averages over a window (default 1h, up to 30d; past a day only 5-minute averages are kept). Answered from the plane's store, so it works for offline nodes too. Windows nodes report no load average. For processes, services and logs use fleet_snapshot.`

type metricsArgs struct {
	nodeArg
	Window string `json:"window" desc:"How far back: 1h (default), 6h, 24h, 7d or 30d"`
}

func (p *Plane) toolMetrics(ctx context.Context, a *audit, args json.RawMessage) (*mcp.Result, error) {
	var req metricsArgs
	if err := decode(args, &req); err != nil {
		return nil, err
	}
	win, err := parseWindow(req.Window)
	if err != nil {
		return nil, err
	}
	t, err := p.resolve(ctx, req.Node)
	if err != nil {
		return nil, err
	}
	a.node(t)
	nm, err := p.metrics(ctx, t, win, metricsPoints)
	if err != nil {
		return nil, err
	}
	m := nm.Latest
	if m == nil {
		return mcp.Text(nm.Hostname + " has sent no metrics yet. Nodes older than v0.1.0-beta.6 send none: update with fleet node update."), nil
	}
	size := func(n uint64) string { return humanSize(int64(n)) + "B" }
	rate := func(f float64) string { return humanSize(int64(f)) + "B/s" }
	var w strings.Builder
	fmt.Fprintf(&w, "%s, sampled %s ago:\n ", nm.Hostname, Ago(p.now().Sub(nm.At)))
	if m.CPU != nil {
		fmt.Fprintf(&w, " cpu %.1f%% ·", *m.CPU)
	}
	if len(m.Load) == 3 {
		fmt.Fprintf(&w, " load %.2f %.2f %.2f ·", m.Load[0], m.Load[1], m.Load[2])
	}
	fmt.Fprintf(&w, " up %s\n  memory %s used of %s (%s available) · swap %s used of %s\n",
		Ago(time.Duration(m.Uptime)*time.Second), size(m.MemUsed), size(m.MemTotal), size(m.MemAvail), size(m.SwapUsed), size(m.SwapTotal))
	for _, d := range m.Disks {
		fmt.Fprintf(&w, "  disk %s: %s used of %s (%d%%)\n", d.Path, size(d.Used), size(d.Total), d.Used*100/max(d.Total, 1))
	}
	fmt.Fprintf(&w, "  network in %s · out %s\n", rate(m.NetIn), rate(m.NetOut))

	fmt.Fprintf(&w, "\nLast %s, averaged per %s (time, cpu %%, load, memory used, network in/out):\n",
		Ago(time.Duration(nm.Window)*time.Second), strings.Replace((time.Duration(nm.Step)*time.Second).String(), "m0s", "m", 1))
	for _, pt := range nm.History {
		cpu, load := "-", "-"
		if pt.CPU != nil {
			cpu = fmt.Sprintf("%.1f", *pt.CPU)
		}
		if pt.Load1 != nil {
			load = fmt.Sprintf("%.2f", *pt.Load1)
		}
		fmt.Fprintf(&w, "  %s %s %s %s %s %s\n", pt.At.Local().Format("01-02 15:04:05"), cpu, load, size(pt.MemUsed), rate(pt.NetIn), rate(pt.NetOut))
	}
	if len(nm.History) == 0 {
		w.WriteString("  (no samples in this window)\n")
	}
	return mcp.Text(w.String()), nil
}
