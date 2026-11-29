//go:build !windows

package supervisor

import (
	"os"
	"os/exec"
	"os/user"
	"runtime"
	"strconv"
	"syscall"
	"time"
)

func defaultPath() string {
	if runtime.GOOS == "darwin" {
		return "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
	}
	return "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
}

// prepareWorker sets cmd up to run as id: its uid, gid and groups, a clean
// login-like environment and its home as the working directory.
func prepareWorker(cmd *exec.Cmd, id *identity) (release func(), err error) {
	cmd.Env = []string{
		"HOME=" + id.Home,
		"USER=" + id.Name,
		"LOGNAME=" + id.Name,
		"SHELL=/bin/sh",
		"PATH=" + defaultPath(),
	}
	if lang := os.Getenv("LANG"); lang != "" {
		cmd.Env = append(cmd.Env, "LANG="+lang)
	}
	if _, err := os.Stat(id.Home); err == nil {
		cmd.Dir = id.Home
	}
	attr := &syscall.SysProcAttr{Setsid: true}
	if !id.Root {
		uid, err := strconv.ParseUint(id.UID, 10, 32)
		if err != nil {
			return nil, err
		}
		gid, err := strconv.ParseUint(id.GID, 10, 32)
		if err != nil {
			return nil, err
		}
		cred := &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}
		if u, err := user.LookupId(id.UID); err == nil {
			if gids, err := u.GroupIds(); err == nil {
				for _, g := range gids {
					if n, err := strconv.ParseUint(g, 10, 32); err == nil {
						cred.Groups = append(cred.Groups, uint32(n))
					}
				}
			}
		}
		attr.Credential = cred
	}
	cmd.SysProcAttr = attr
	return func() {}, nil
}

// stopWorker asks the worker to exit; the caller kills it after a grace
// period.
func stopWorker(p *os.Process) { p.Signal(syscall.SIGTERM) } //nolint:errcheck

// setProcessGroup puts an elevated command in its own process group and makes
// cancellation kill the whole group, so a timed-out script leaves no
// children behind.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 5 * time.Second
}
