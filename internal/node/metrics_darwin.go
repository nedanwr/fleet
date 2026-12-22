package node

import (
	"encoding/binary"
	"net"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/nedanwr/fleet/internal/gateway"
)

// CPU time is only available through Mach calls, made through libSystem the
// way golang.org/x/sys/unix makes its calls without cgo: the trampolines are
// in metrics_darwin.s.
var machHostSelfAddr, hostStatisticsAddr uintptr

//go:cgo_import_dynamic libc_mach_host_self mach_host_self "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_host_statistics host_statistics "/usr/lib/libSystem.B.dylib"

//go:linkname syscall6 syscall.syscall6
func syscall6(fn, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2 uintptr, err syscall.Errno)

// machHost is the host port, taken once: each mach_host_self adds a
// reference to it.
var machHost = sync.OnceValue(func() uintptr {
	r, _, _ := syscall6(machHostSelfAddr, 0, 0, 0, 0, 0, 0)
	return uintptr(uint32(r))
})

// collect reads macOS through sysctl, and CPU time through Mach.
func collect(m *gateway.Metrics) counters {
	c := counters{net: map[string][2]uint64{}}
	// host_statistics(HOST_CPU_LOAD_INFO) gives ticks user, system, idle,
	// nice. They are 32 bits: a wrap lowers total, which skips that sample.
	var t [4]uint32
	count := uint32(len(t))
	if r, _, _ := syscall6(hostStatisticsAddr, machHost(), 3, uintptr(unsafe.Pointer(&t)), uintptr(unsafe.Pointer(&count)), 0, 0); int32(r) == 0 {
		c.busy = float64(t[0]) + float64(t[1]) + float64(t[3])
		c.total = c.busy + float64(t[2])
	}
	if b, err := unix.SysctlRaw("vm.loadavg"); err == nil && len(b) >= 24 {
		// struct loadavg: three fixed-point uint32s, then the scale as a long.
		scale := float64(binary.LittleEndian.Uint64(b[16:]))
		for i := range 3 {
			m.Load = append(m.Load, float64(binary.LittleEndian.Uint32(b[4*i:]))/scale)
		}
	}
	m.MemTotal, _ = unix.SysctlUint64("hw.memsize")
	page, _ := unix.SysctlUint32("vm.pagesize")
	var free uint64
	// Free pages plus file cache and purgeable memory, which macOS hands out
	// on demand: close to what Activity Monitor leaves out of "used".
	for _, k := range []string{"vm.page_free_count", "vm.page_pageable_external_count", "vm.page_purgeable_count"} {
		n, _ := unix.SysctlUint32(k)
		free += uint64(n) * uint64(page)
	}
	m.MemAvail = min(free, m.MemTotal)
	m.MemUsed = m.MemTotal - m.MemAvail
	if b, err := unix.SysctlRaw("vm.swapusage"); err == nil && len(b) >= 24 {
		m.SwapTotal, m.SwapUsed = binary.LittleEndian.Uint64(b), binary.LittleEndian.Uint64(b[16:])
	}
	if tv, err := unix.SysctlTimeval("kern.boottime"); err == nil {
		m.Uptime = int64(time.Since(time.Unix(tv.Unix())).Seconds())
	}

	if n, err := unix.Getfsstat(nil, unix.MNT_NOWAIT); err == nil {
		fs := make([]unix.Statfs_t, n)
		if n, err = unix.Getfsstat(fs, unix.MNT_NOWAIT); err != nil {
			n = 0
		}
		for _, f := range fs[:n] {
			path := unix.ByteSliceToString(f.Mntonname[:])
			// Volumes Finder shows. APFS volumes report their container's
			// space, so "/" stands for the whole boot disk and the hidden
			// system volumes would only repeat it.
			if f.Flags&unix.MNT_LOCAL == 0 || f.Flags&unix.MNT_DONTBROWSE != 0 {
				continue
			}
			m.Disks = append(m.Disks, gateway.Disk{Path: path, Total: f.Blocks * uint64(f.Bsize), Used: (f.Blocks - f.Bfree) * uint64(f.Bsize)})
		}
	}

	// Ethernet and Wi-Fi ports, all named en; not loopback, tunnels (VPNs,
	// Tailscale), bridges, or Wi-Fi's side links (AirDrop's awdl, llw, nan,
	// the hotspot's ap). The routing table's counters are cut to 32 bits
	// and rounded for unprivileged callers, so they come from the interface
	// MIB: a struct ifmibdata, whose if_data64 starts at byte 52.
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		b, err := unix.SysctlRaw("net.link.generic.ifdata", i.Index, 1)
		if strings.HasPrefix(i.Name, "en") && err == nil && len(b) >= 132 && b[52] == unix.IFT_ETHER {
			c.net[i.Name] = [2]uint64{binary.LittleEndian.Uint64(b[116:]), binary.LittleEndian.Uint64(b[124:])}
		}
	}
	return c
}
