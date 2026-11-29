//go:build !windows

package supervisor

import (
	"os"
	"syscall"
)

// Reexec replaces this process with a fresh start of exe, keeping the
// arguments, environment and process ID, so systemd and launchd see the same
// service keep running.
func Reexec(exe string) error {
	return syscall.Exec(exe, append([]string{exe}, os.Args[1:]...), os.Environ())
}
