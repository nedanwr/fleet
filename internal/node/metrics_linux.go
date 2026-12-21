package node

import (
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/nedanwr/fleet/internal/gateway"
)

// collect reads Linux's /proc.
func collect(m *gateway.Metrics) counters {
	c := counters{net: map[string][2]uint64{}}
	if f := procFields("/proc/stat"); len(f) > 8 && f[0] == "cpu" {
		// user nice system idle iowait irq softirq steal; guest time is
		// already in user.
		for i, v := range f[1:9] {
			n, _ := strconv.ParseFloat(v, 64)
			c.total += n
			if i != 3 && i != 4 {
				c.busy += n
			}
		}
	}
	if f := procFields("/proc/loadavg"); len(f) >= 3 {
		for _, v := range f[:3] {
			n, _ := strconv.ParseFloat(v, 64)
			m.Load = append(m.Load, n)
		}
	}
	if f := procFields("/proc/uptime"); len(f) > 0 {
		n, _ := strconv.ParseFloat(f[0], 64)
		m.Uptime = int64(n)
	}
	b, _ := os.ReadFile("/proc/meminfo")
	kb := map[string]uint64{}
	for line := range strings.Lines(string(b)) {
		if k, v, ok := strings.Cut(line, ":"); ok {
			n, _ := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(v), " kB"), 10, 64)
			kb[k] = n << 10
		}
	}
	m.MemTotal, m.MemAvail = kb["MemTotal"], kb["MemAvailable"]
	m.MemUsed = m.MemTotal - min(m.MemAvail, m.MemTotal)
	m.SwapTotal, m.SwapUsed = kb["SwapTotal"], kb["SwapTotal"]-min(kb["SwapFree"], kb["SwapTotal"])

	// Each filesystem once, at its first mount point that is a directory
	// (not a file bind-mounted into a container) and can be read.
	b, _ = os.ReadFile("/proc/self/mountinfo")
	seen := map[string]bool{}
	for _, mt := range localMounts(string(b)) {
		if seen[mt.dev] {
			continue
		}
		var st unix.Statfs_t
		if fi, err := os.Stat(mt.path); err != nil || !fi.IsDir() || unix.Statfs(mt.path, &st) != nil || st.Blocks == 0 {
			continue
		}
		seen[mt.dev] = true
		bs := uint64(st.Bsize)
		m.Disks = append(m.Disks, gateway.Disk{Path: mt.path, Total: st.Blocks * bs, Used: (st.Blocks - st.Bfree) * bs})
	}

	// Interfaces backed by a device: not loopback, bridges, veths or
	// tunnels (VPNs, Tailscale).
	b, _ = os.ReadFile("/proc/net/dev")
	for line := range strings.Lines(string(b)) {
		name, rest, ok := strings.Cut(line, ":")
		f := strings.Fields(rest)
		name = strings.TrimSpace(name)
		if !ok || len(f) < 9 {
			continue
		}
		if _, err := os.Stat("/sys/class/net/" + name + "/device"); err != nil {
			continue
		}
		in, _ := strconv.ParseUint(f[0], 10, 64)
		out, _ := strconv.ParseUint(f[8], 10, 64)
		c.net[name] = [2]uint64{in, out}
	}
	return c
}

// procFields returns the fields of a /proc file's first line.
func procFields(path string) []string {
	b, _ := os.ReadFile(path)
	line, _, _ := strings.Cut(string(b), "\n")
	return strings.Fields(line)
}
