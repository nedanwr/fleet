package node

import (
	"strconv"
	"strings"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/nedanwr/fleet/internal/gateway"
)

var (
	procGetSystemTimes       = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetSystemTimes")
	procGlobalMemoryStatusEx = windows.NewLazySystemDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx")
)

// memoryStatusEx is MEMORYSTATUSEX.
type memoryStatusEx struct {
	Length, MemoryLoad                     uint32
	TotalPhys, AvailPhys                   uint64
	TotalPageFile, AvailPageFile           uint64
	TotalVirtual, AvailVirtual, AvailExtra uint64
}

// pageFileInfo is SYSTEM_PAGEFILE_INFORMATION, sizes in pages.
type pageFileInfo struct {
	Next, TotalSize, TotalInUse, PeakUsage uint32
	Name                                   windows.NTUnicodeString
}

// collect reads Windows through its API. Windows has no load average.
func collect(m *gateway.Metrics) counters {
	c := counters{net: map[string][2]uint64{}}
	var idle, kernel, user windows.Filetime
	if r, _, _ := procGetSystemTimes.Call(uintptr(unsafe.Pointer(&idle)), uintptr(unsafe.Pointer(&kernel)), uintptr(unsafe.Pointer(&user))); r != 0 {
		// Kernel time includes idle time.
		c.total = ticks(kernel) + ticks(user)
		c.busy = c.total - ticks(idle)
	}
	ms := memoryStatusEx{Length: uint32(unsafe.Sizeof(memoryStatusEx{}))}
	if r, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&ms))); r != 0 {
		m.MemTotal, m.MemAvail, m.MemUsed = ms.TotalPhys, ms.AvailPhys, ms.TotalPhys-ms.AvailPhys
	}
	var buf []byte
	n, err := uint32(4096), error(windows.STATUS_INFO_LENGTH_MISMATCH)
	for err == windows.STATUS_INFO_LENGTH_MISMATCH {
		buf = make([]byte, max(int(n), 2*len(buf)))
		err = windows.NtQuerySystemInformation(windows.SystemPageFileInformation, unsafe.Pointer(&buf[0]), uint32(len(buf)), &n)
	}
	if err == nil && n > 0 {
		page := uint64(windows.Getpagesize())
		for off := uint32(0); ; {
			pf := (*pageFileInfo)(unsafe.Pointer(&buf[off]))
			m.SwapTotal += uint64(pf.TotalSize) * page
			m.SwapUsed += uint64(pf.TotalInUse) * page
			if pf.Next == 0 {
				break
			}
			off += pf.Next
		}
	}
	m.Uptime = int64(windows.DurationSinceBoot().Seconds())

	// Drive letters only: a volume mounted in a folder is left out.
	drives := make([]uint16, 256)
	if n, err := windows.GetLogicalDriveStrings(uint32(len(drives)), &drives[0]); err == nil {
		for _, d := range strings.FieldsFunc(string(utf16.Decode(drives[:n])), func(r rune) bool { return r == 0 }) {
			p, _ := windows.UTF16PtrFromString(d)
			// Both figures as the caller sees them: under a disk quota, the
			// quota stands for the disk.
			var avail, total uint64
			if windows.GetDriveType(p) == windows.DRIVE_FIXED && windows.GetDiskFreeSpaceEx(p, &avail, &total, nil) == nil {
				m.Disks = append(m.Disks, gateway.Disk{Path: d, Total: total, Used: total - min(avail, total)})
			}
		}
	}

	var t *windows.MibIfTable2
	if windows.GetIfTable2Ex(windows.MibIfTableNormal, &t) == nil {
		for _, r := range unsafe.Slice(&t.Table[0], t.NumEntries) {
			// Bit 0 is HardwareInterface and bit 1 FilterInterface: count
			// each network adapter once, and no virtual ones (loopback, VPNs).
			if r.InterfaceAndOperStatusFlags&3 == 1 {
				c.net[strconv.FormatUint(r.InterfaceLuid, 10)] = [2]uint64{r.InOctets, r.OutOctets}
			}
		}
		windows.FreeMibTable(unsafe.Pointer(t))
	}
	return c
}

// ticks reads a FILETIME holding a duration, in 100 ns units.
func ticks(ft windows.Filetime) float64 {
	return float64(uint64(ft.HighDateTime)<<32 | uint64(ft.LowDateTime))
}
