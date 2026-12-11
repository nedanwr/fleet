//go:build !windows

package fleetcmd

import (
	"os"
	"syscall"
)

// Exec replaces this process with path, so signals, the terminal and the
// exit code belong to the new program directly. It returns only on error.
func Exec(path string, args []string) (int, error) {
	return 0, syscall.Exec(path, append([]string{path}, args...), os.Environ())
}
