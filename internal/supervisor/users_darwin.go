package supervisor

import (
	"fmt"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
)

func defaultHome(name string) string { return filepath.Join("/Users", name) }

// usedIDs lists the values of attr (UniqueID or PrimaryGroupID) under path in
// the local directory.
func usedIDs(path, attr string) (map[int]bool, error) {
	out, err := exec.Command("dscl", ".", "-list", path, attr).Output()
	if err != nil {
		return nil, fmt.Errorf("dscl -list %s: %w", path, err)
	}
	used := map[int]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 {
			if n, err := strconv.Atoi(f[len(f)-1]); err == nil {
				used[n] = true
			}
		}
	}
	return used, nil
}

// createUser makes a hidden, login-less user with a matching group through
// Directory Services, picking an ID below 500 that neither a user nor a group
// uses.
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
	uids, err := usedIDs("/Users", "UniqueID")
	if err != nil {
		return false, err
	}
	gids, err := usedIDs("/Groups", "PrimaryGroupID")
	if err != nil {
		return false, err
	}
	gid := ""
	if g, err := user.LookupGroup(name); err == nil {
		gid = g.Gid
	}
	id := 0
	for n := 300; n < 500; n++ {
		if !uids[n] && (gid != "" || !gids[n]) {
			id = n
			break
		}
	}
	if id == 0 {
		return false, fmt.Errorf("no free user ID between 300 and 499")
	}
	ds := func(args ...string) error { return run("dscl", append([]string{"."}, args...)...) }
	if gid == "" {
		gid = strconv.Itoa(id)
		g := "/Groups/" + name
		for _, args := range [][]string{
			{"-create", g},
			{"-create", g, "PrimaryGroupID", gid},
			{"-create", g, "RealName", "Fleet worker"},
			{"-create", g, "Password", "*"},
		} {
			if err := ds(args...); err != nil {
				return false, err
			}
		}
	}
	u := "/Users/" + name
	for _, args := range [][]string{
		{"-create", u},
		{"-create", u, "UniqueID", strconv.Itoa(id)},
		{"-create", u, "PrimaryGroupID", gid},
		{"-create", u, "UserShell", "/usr/bin/false"},
		{"-create", u, "NFSHomeDirectory", home},
		{"-create", u, "RealName", "Fleet worker"},
		{"-create", u, "Password", "*"},
		{"-create", u, "IsHidden", "1"},
	} {
		if err := ds(args...); err != nil {
			ds("-delete", u) //nolint:errcheck // undo a half-made user
			return false, err
		}
	}
	return true, nil
}

func deleteAccount(name string) error {
	u, err := user.Lookup(name)
	if err != nil {
		return err
	}
	if err := run("dscl", ".", "-delete", "/Users/"+name); err != nil {
		return err
	}
	// Remove the user's own group if it was made for it.
	if g, err := user.LookupGroup(name); err == nil && g.Gid == u.Gid {
		return run("dscl", ".", "-delete", "/Groups/"+name)
	}
	return nil
}

func setGroups(name string, groups []string) error {
	return diffGroups(name, groups,
		func(g string) error { return run("dseditgroup", "-o", "edit", "-a", name, "-t", "user", g) },
		func(g string) error { return run("dseditgroup", "-o", "edit", "-d", name, "-t", "user", g) })
}
