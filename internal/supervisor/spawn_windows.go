package supervisor

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

// prepareWorker sets cmd up to run as id. For the managed user that means a
// fresh logon token, which exec turns into CreateProcessAsUser, and the
// user's own environment; UAC is never involved because the supervisor is
// already SYSTEM.
func prepareWorker(cmd *exec.Cmd, id *identity) (release func(), err error) {
	if id.Root {
		cmd.Env = os.Environ()
		return func() {}, nil
	}
	tok, release, err := logonWorker(id.Name)
	if err != nil {
		return nil, err
	}
	env, err := tok.Environ(false)
	if err != nil {
		release()
		return nil, err
	}
	cmd.Env = env
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.EqualFold(k, "USERPROFILE") {
			cmd.Dir = v
		}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Token: syscall.Token(tok), HideWindow: true}
	return release, nil
}

// stopWorker is a no-op on Windows: there are no signals, but the worker
// exits on its own when the supervisor closes its IPC connection.
func stopWorker(*os.Process) {}

// setProcessGroup hides an elevated command's window and makes cancellation
// kill its whole process tree, so a timed-out script leaves no children
// behind. taskkill comes from the system directory, not PATH, since it runs
// as SYSTEM.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	cmd.Cancel = func() error {
		sys, err := windows.GetSystemDirectory()
		if err != nil {
			return cmd.Process.Kill()
		}
		// Bounded: Wait blocks until Cancel returns.
		ctx, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		kill := exec.CommandContext(ctx, filepath.Join(sys, "taskkill.exe"), "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid))
		kill.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		if err := kill.Run(); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	cmd.WaitDelay = 5 * time.Second
}
