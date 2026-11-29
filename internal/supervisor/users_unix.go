//go:build linux || darwin

package supervisor

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

func existingUserSupported() error { return nil }

// checkNotPrivileged refuses to treat uid 0 under another name as an
// unprivileged identity.
func checkNotPrivileged(id *identity) error {
	if id.UID == "0" {
		return fmt.Errorf("user %q has uid 0; choose root explicitly with --allow-root", id.Name)
	}
	return nil
}

// ensureHome creates the identity's home directory if it is missing.
func ensureHome(id *identity) error {
	if id.Home == "" || id.Home == "/" {
		return fmt.Errorf("user %q has no usable home directory", id.Name)
	}
	if _, err := os.Stat(id.Home); err == nil {
		return nil
	}
	uid, _ := strconv.Atoi(id.UID)
	gid, _ := strconv.Atoi(id.GID)
	if err := os.MkdirAll(id.Home, 0o750); err != nil {
		return err
	}
	return os.Chown(id.Home, uid, gid)
}

// run executes an administrative command, folding its output into the error.
func run(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			return fmt.Errorf("%s: %w", name, err)
		}
		return fmt.Errorf("%s: %w: %s", name, err, msg)
	}
	return nil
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

// supplementaryGroups lists name's groups other than its primary group.
func supplementaryGroups(name string) ([]string, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return nil, err
	}
	primary := ""
	if g, err := user.LookupGroupId(u.Gid); err == nil {
		primary = g.Name
	}
	out, err := exec.Command("id", "-Gn", name).Output()
	if err != nil {
		return nil, fmt.Errorf("id -Gn %s: %w", name, err)
	}
	var groups []string
	for _, g := range strings.Fields(string(bytes.TrimSpace(out))) {
		if g != primary && !slices.Contains(groups, g) {
			groups = append(groups, g)
		}
	}
	return groups, nil
}

// setGroups makes name's supplementary groups exactly groups, using add and
// del for each difference.
func diffGroups(name string, groups []string, add, del func(group string) error) error {
	for _, g := range groups {
		if _, err := user.LookupGroup(g); err != nil {
			return fmt.Errorf("group %q: %w", g, err)
		}
	}
	current, err := supplementaryGroups(name)
	if err != nil {
		return err
	}
	for _, g := range groups {
		if !slices.Contains(current, g) {
			if err := add(g); err != nil {
				return err
			}
		}
	}
	for _, g := range current {
		if !slices.Contains(groups, g) {
			if err := del(g); err != nil {
				return err
			}
		}
	}
	return nil
}

// removeHome deletes a deleted user's home directory, refusing anything that
// looks like a system path.
func removeHome(home string) error {
	home = filepath.Clean(home)
	if !filepath.IsAbs(home) || strings.Count(home, "/") < 2 {
		return fmt.Errorf("refusing to remove home directory %q", home)
	}
	if err := os.RemoveAll(home); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func deleteUser(name string, rmHome bool) error {
	u, err := user.Lookup(name)
	if err != nil {
		return err
	}
	if u.Uid == "0" {
		return errors.New("refusing to delete a uid 0 user")
	}
	if err := deleteAccount(name); err != nil {
		return err
	}
	if rmHome {
		return removeHome(u.HomeDir)
	}
	return nil
}
