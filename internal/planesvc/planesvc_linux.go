package planesvc

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
)

// sys makes s a system unit if root installs it.
func sys(s Spec) Spec {
	s.System = s.System || os.Geteuid() == 0
	return s
}

func unitPath(s Spec) (string, error) {
	if s.System {
		return "/etc/systemd/system/" + s.Name + ".service", nil
	}
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "systemd", "user", s.Name+".service"), nil
}

func systemctl(s Spec, args ...string) (string, error) {
	if !s.System {
		args = append([]string{"--user"}, args...)
	}
	return run("systemctl", args...)
}

func install(s Spec) ([]string, error) {
	s = sys(s)
	if _, err := exec.LookPath("systemctl"); err != nil {
		return nil, fmt.Errorf("systemd not found; run '%s %s' from your init system instead", s.Exe, strings.Join(s.Args, " "))
	}
	path, err := unitPath(s)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, []byte(Unit(s)), 0o644); err != nil {
		return nil, err
	}
	for _, args := range [][]string{{"daemon-reload"}, {"enable", s.Name}, {"restart", s.Name}} {
		if _, err := systemctl(s, args...); err != nil {
			if !s.System {
				return nil, fmt.Errorf("%w\n(systemctl --user needs a login session with a user manager; from a plain 'su' or cron, log in over SSH or install as root with sudo instead)", err)
			}
			return nil, err
		}
	}
	var warnings []string
	if !s.System && !lingering() {
		u, _ := user.Current()
		name := "$USER"
		if u != nil {
			name = u.Username
		}
		warnings = append(warnings, fmt.Sprintf(
			"systemd stops your user services when you log out and starts them only when you log in. "+
				"To keep the plane running and start it at boot, run: sudo loginctl enable-linger %s", name))
	}
	return warnings, nil
}

// lingering reports whether the user's systemd manager outlives their
// sessions. It errs on true when it cannot tell, to avoid a false warning.
func lingering() bool {
	u, err := user.Current()
	if err != nil {
		return true
	}
	if _, err := os.Stat(filepath.Join("/var/lib/systemd/linger", u.Username)); err == nil {
		return true
	} else if !errors.Is(err, os.ErrNotExist) {
		return true
	}
	out, err := run("loginctl", "show-user", u.Username, "--property=Linger", "--value")
	if err != nil {
		return false
	}
	return strings.TrimSpace(out) == "yes"
}

func uninstall(s Spec) error {
	s = sys(s)
	path, err := unitPath(s)
	if err != nil {
		return err
	}
	systemctl(s, "disable", "--now", s.Name) //nolint:errcheck // may not be loaded
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	_, err = systemctl(s, "daemon-reload")
	return err
}

func query(s Spec) (Status, error) {
	s = sys(s)
	path, err := unitPath(s)
	if err != nil {
		return Status{}, err
	}
	st := Status{Path: path}
	if _, err := os.Stat(path); err != nil {
		return st, nil
	}
	st.Installed = true
	// is-active exits non-zero for anything but active; the output is the state.
	out, _ := systemctl(s, "is-active", s.Name)
	st.Detail = strings.TrimSpace(out)
	st.Running = st.Detail == "active"
	return st, nil
}
