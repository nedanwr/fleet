//go:build !windows

package runner

import (
	"os/exec"
	"syscall"
	"time"
)

// setProcAttrs puts the command in its own process group and makes
// cancellation kill the whole group, so a timed-out build leaves no
// children behind.
func setProcAttrs(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	// A background child that keeps stdout open must not hold the call.
	cmd.WaitDelay = 3 * time.Second
}
