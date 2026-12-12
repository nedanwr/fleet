package planesvc

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
)

// system reports whether the unit is a system unit (installed by root)
// rather than a user unit.
func system() bool { return os.Geteuid() == 0 }

func unitPath() (string, error) {
	if system() {
		return "/etc/systemd/system/" + Name + ".service", nil
	}
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "systemd", "user", Name+".service"), nil
}

func systemctl(args ...string) (string, error) {
	if !system() {
		args = append([]string{"--user"}, args...)
	}
	return run("systemctl", args...)
}

// Unit is the systemd unit for s; system selects a system unit over a user
// unit.
func Unit(s Spec, system bool) string {
	quoted := make([]string, 0, len(s.Args)+1)
	for _, a := range append([]string{s.Exe}, s.Args...) {
		// systemd expands % specifiers and $ variables even inside quotes.
		a = strings.NewReplacer("%", "%%", "$", "$$").Replace(a)
		quoted = append(quoted, strconv.Quote(a))
	}
	after, wantedBy := "After=network-online.target\nWants=network-online.target\n", "multi-user.target"
	if !system {
		// A user manager cannot order against system units such as
		// network-online.target; tsnet retries until the network is up.
		after, wantedBy = "", "default.target"
	}
	// systemd expands % specifiers in the append: paths too.
	log := strings.ReplaceAll(s.Log, "%", "%%")
	return fmt.Sprintf(`[Unit]
Description=Fleet control plane
Documentation=https://github.com/nedanwr/fleet
%s
[Service]
ExecStart=%s
Restart=always
RestartSec=5
StandardOutput=append:%s
StandardError=append:%s

[Install]
WantedBy=%s
`, after, strings.Join(quoted, " "), log, log, wantedBy)
}

func install(s Spec) ([]string, error) {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return nil, fmt.Errorf("systemd not found; run '%s %s' from your init system instead", s.Exe, strings.Join(s.Args, " "))
	}
	path, err := unitPath()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, []byte(Unit(s, system())), 0o644); err != nil {
		return nil, err
	}
	for _, args := range [][]string{{"daemon-reload"}, {"enable", Name}, {"restart", Name}} {
		if _, err := systemctl(args...); err != nil {
			if !system() {
				return nil, fmt.Errorf("%w\n(systemctl --user needs a login session with a user manager; from a plain 'su' or cron, log in over SSH or install as root with sudo instead)", err)
			}
			return nil, err
		}
	}
	var warnings []string
	if !system() && !lingering() {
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

func uninstall() error {
	path, err := unitPath()
	if err != nil {
		return err
	}
	systemctl("disable", "--now", Name) //nolint:errcheck // may not be loaded
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	_, err = systemctl("daemon-reload")
	return err
}

func query() (Status, error) {
	path, err := unitPath()
	if err != nil {
		return Status{}, err
	}
	st := Status{Path: path}
	if _, err := os.Stat(path); err != nil {
		return st, nil
	}
	st.Installed = true
	// is-active exits non-zero for anything but active; the output is the state.
	out, _ := systemctl("is-active", Name)
	st.Detail = strings.TrimSpace(out)
	st.Running = st.Detail == "active"
	return st, nil
}
