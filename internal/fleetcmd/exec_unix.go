//go:build !windows

package fleetcmd

import (
	"os"
	"syscall"
)

// execRole replaces this process with path, so signals, the terminal and the
// exit code belong to the other binary directly. It returns only on error.
func execRole(path string, args []string) (int, error) {
	return 0, syscall.Exec(path, append([]string{path}, args...), os.Environ())
}
