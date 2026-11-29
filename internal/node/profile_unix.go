//go:build !windows

package node

import (
	"os/exec"

	"golang.org/x/sys/unix"
)

func kernel() string {
	var u unix.Utsname
	if err := unix.Uname(&u); err != nil {
		return ""
	}
	return unix.ByteSliceToString(u.Sysname[:]) + " " + unix.ByteSliceToString(u.Release[:])
}

func windowsVersion() string { return "" }

func hideWindow(*exec.Cmd) {}
