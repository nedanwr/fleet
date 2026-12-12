package planesvc

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// target is where the job lives: a launchd daemon in the system domain if s
// is a system service or root installs it, else a per-user agent in the
// user's GUI domain.
func target(s Spec) (plist, domain string, err error) {
	if s.System || os.Geteuid() == 0 {
		return "/Library/LaunchDaemons/" + label(s) + ".plist", "system", nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", "", err
	}
	return filepath.Join(home, "Library", "LaunchAgents", label(s)+".plist"), fmt.Sprintf("gui/%d", os.Getuid()), nil
}

func install(s Spec) ([]string, error) {
	plist, domain, err := target(s)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(plist), 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(plist, []byte(Plist(s)), 0o644); err != nil {
		return nil, err
	}
	bootout(domain + "/" + label(s))
	// Even once the old job is gone, bootstrap can briefly fail with an
	// I/O error (5) while launchd finishes tearing it down.
	for i := 0; i < 10; i++ {
		if _, err = run("launchctl", "bootstrap", domain, plist); err == nil || !strings.Contains(err.Error(), "Bootstrap failed: 5:") {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if err != nil {
		if domain != "system" {
			return nil, fmt.Errorf("%w\n(a per-user launchd agent needs you to be logged in to this Mac's desktop; over SSH alone, install it as root with sudo instead)", err)
		}
		return nil, err
	}
	return nil, nil
}

// bootout unloads the job, if loaded, and waits for launchd to finish:
// bootout returns while the job is still stopping.
func bootout(job string) {
	if _, err := run("launchctl", "bootout", job); err != nil {
		return // not loaded
	}
	for i := 0; i < 40; i++ {
		if _, err := run("launchctl", "print", job); err != nil {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func uninstall(s Spec) error {
	plist, domain, err := target(s)
	if err != nil {
		return err
	}
	bootout(domain + "/" + label(s))
	if err := os.Remove(plist); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func query(s Spec) (Status, error) {
	plist, domain, err := target(s)
	if err != nil {
		return Status{}, err
	}
	st := Status{Path: plist}
	if _, err := os.Stat(plist); err != nil {
		return st, nil
	}
	st.Installed = true
	out, err := run("launchctl", "print", domain+"/"+label(s))
	if err != nil {
		st.Detail = "not loaded"
		return st, nil
	}
	st.Running, st.Detail = parsePrint(out)
	return st, nil
}

// parsePrint reads the job's state from 'launchctl print'. Only the first
// "state =" line is the job's; nested sections (sockets, event sources)
// have states of their own.
func parsePrint(out string) (running bool, detail string) {
	seen := false
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "state = "); ok && !seen {
			seen = true
			running, detail = v == "running", v
		}
		if v, ok := strings.CutPrefix(line, "last exit code = "); ok && seen && !running {
			detail += ", last exit code " + v
		}
	}
	return running, detail
}
