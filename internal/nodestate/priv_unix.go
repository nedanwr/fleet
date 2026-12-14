//go:build !windows

package nodestate

import (
	"fmt"
	"os"
	"runtime"
)

// Privileged reports whether this process runs as root.
func Privileged() bool { return os.Geteuid() == 0 }

// SystemDir is the supervisor's state directory.
func SystemDir() string {
	if runtime.GOOS == "darwin" {
		return "/Library/Application Support/fleet-node"
	}
	return "/var/lib/fleet-node"
}

func secureDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("node: %s is not a directory", dir)
	}
	return os.Chmod(dir, 0o700)
}
