package node

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/proto"
)

// DefaultMetricsInterval is how often a connected node sends a sample.
const DefaultMetricsInterval = 30 * time.Second

// counters are the cumulative readings the CPU and network rates of a
// sample come from: total is 0 when CPU time couldn't be read, and net holds
// each counted interface's bytes in and out.
type counters struct {
	busy, total float64
	net         map[string][2]uint64
}

// sampler takes samples, with rates since the previous one.
type sampler struct {
	prev counters
	at   time.Time
}

func (s *sampler) sample() gateway.Metrics {
	var m gateway.Metrics
	c := collect(&m)
	m.Disks = capDisks(m.Disks)
	now := time.Now()
	// Only from two good readings in a row: after a failed one the change
	// would be the average since boot.
	if s.prev.total > 0 && c.total > s.prev.total {
		cpu := min(max(100*(c.busy-s.prev.busy)/(c.total-s.prev.total), 0), 100)
		m.CPU = &cpu
	}
	secs := now.Sub(s.at).Seconds()
	m.NetIn, m.NetOut = rate(s.prev.net, c.net, 0, secs), rate(s.prev.net, c.net, 1, secs)
	s.prev, s.at = c, now
	return m
}

// rate sums counter i of the interfaces per second, counting only those in
// both readings whose counter didn't go down, so an interface that comes,
// goes or resets doesn't show its whole history as traffic.
func rate(from, to map[string][2]uint64, i int, secs float64) float64 {
	var r float64
	for k, v := range to {
		if p, ok := from[k]; ok && v[i] >= p[i] {
			r += float64(v[i]-p[i]) / secs
		}
	}
	return r
}

// capDisks keeps a sample within what the plane takes: UTF-8 paths of up to
// 1024 bytes and 64 disks, the largest, in 32 KiB of JSON so the whole sample
// stays well under the protocol's 64 KiB header.
func capDisks(ds []gateway.Disk) []gateway.Disk {
	ds = slices.DeleteFunc(ds, func(d gateway.Disk) bool { return len(d.Path) > 1024 || !utf8.ValidString(d.Path) })
	slices.SortStableFunc(ds, func(a, b gateway.Disk) int { return cmp.Compare(b.Total, a.Total) })
	size := 1
	for i, d := range ds {
		b, _ := json.Marshal(d)
		if size += len(b) + 1; i == 64 || size > 32<<10 {
			return ds[:i]
		}
	}
	return ds
}

// mount is a filesystem, by its device number, and a place it is mounted.
type mount struct{ dev, root, path string }

// localMounts reads Linux's /proc/self/mountinfo (here so its test runs on
// any OS) for filesystems on a block device, and ZFS: not network or FUSE
// mounts, whose Statfs can hang, nor squashfs images (snaps). Mounts of the
// whole filesystem (root /) come first, then shorter paths, so the first
// usable mount of each device is the one to show.
func localMounts(mountinfo string) []mount {
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	byPath := map[string]mount{}
	for line := range strings.Lines(mountinfo) {
		// ID, parent, major:minor, root, mount point, options, optional
		// fields, "-", type, source, super options; one space apart.
		f := strings.Split(strings.TrimSuffix(line, "\n"), " ")
		i := slices.Index(f, "-")
		if i < 6 || len(f) < i+3 {
			continue
		}
		// A later mount at the same place hides the earlier one.
		path := unescape.Replace(f[4])
		delete(byPath, path)
		if typ, src := f[i+1], f[i+2]; typ != "zfs" && (!strings.HasPrefix(src, "/dev/") ||
			typ == "squashfs" || typ == "fuse" || strings.HasPrefix(typ, "fuse.")) {
			continue
		}
		byPath[path] = mount{f[2], f[3], path}
	}
	ms := slices.Collect(maps.Values(byPath))
	sub := func(m mount) int {
		if m.root == "/" {
			return 0
		}
		return 1
	}
	slices.SortFunc(ms, func(a, b mount) int {
		return cmp.Or(cmp.Compare(sub(a), sub(b)), cmp.Compare(len(a.path), len(b.path)), strings.Compare(a.path, b.path))
	})
	return ms
}

// pushMetrics sends a sample every interval until the session ends or the
// plane turns them down. It holds busy while it runs, so a collector stuck
// in a hung read can't have more pile up behind it on every reconnect.
func (c *Client) pushMetrics(ctx context.Context, s *Session, busy chan struct{}) {
	select {
	case busy <- struct{}{}:
		defer func() { <-busy }()
	case <-s.Done():
		return
	}
	every := c.MetricsInterval
	if every <= 0 {
		every = DefaultMetricsInterval
	}
	var smp sampler
	smp.sample() // the first reading only starts the rates
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.Done():
			return
		case <-t.C:
		}
		m := smp.sample()
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := s.Call(cctx, gateway.MethodMetrics, m, nil)
		cancel()
		var pe *proto.Error
		if errors.As(err, &pe) && pe.Code == proto.CodeUnsupported {
			c.log().Info("plane does not take metrics; not sending them")
			return
		} else if err != nil {
			c.log().Debug("sending metrics", "err", err)
		}
	}
}
