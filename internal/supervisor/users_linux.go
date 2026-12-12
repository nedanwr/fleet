package supervisor

import (
	"errors"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
)

func defaultHome(name string) string { return filepath.Join("/var/lib", name) }

// createUser makes a system user with its own group and a login-less shell,
// using shadow-utils (useradd) or, on BusyBox systems such as Alpine,
// adduser.
func createUser(name, home string) (bool, error) {
	if err := ValidUserName(name); err != nil {
		return false, err
	}
	if _, err := user.Lookup(name); err == nil {
		return false, nil
	}
	if home == "" {
		home = defaultHome(name)
	}
	shell := firstExisting("/usr/sbin/nologin", "/sbin/nologin", "/bin/false")
	var err error
	switch {
	case have("useradd"):
		err = run("useradd", "--system", "--user-group", "--create-home", "--home-dir", home,
			"--shell", shell, "--comment", "Fleet worker", name)
	case have("adduser") && have("addgroup"):
		if err = run("addgroup", "-S", name); err == nil {
			err = run("adduser", "-S", "-D", "-h", home, "-s", shell, "-G", name, "-g", "Fleet worker", name)
		}
	default:
		err = errors.New("neither useradd nor adduser is available")
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func deleteAccount(name string) error {
	if have("userdel") {
		return run("userdel", name)
	}
	return run("deluser", name)
}

func setGroups(name string, groups []string) error {
	if have("usermod") {
		for _, g := range groups {
			if _, err := user.LookupGroup(g); err != nil {
				return err
			}
		}
		return run("usermod", "-G", strings.Join(groups, ","), name)
	}
	return diffGroups(name, groups,
		func(g string) error { return run("addgroup", name, g) },
		func(g string) error { return run("delgroup", name, g) })
}

func have(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

func firstExisting(paths ...string) string {
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return paths[len(paths)-1]
}
