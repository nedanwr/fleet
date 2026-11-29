package supervisor

import (
	"errors"
	"fmt"
	"os/user"
)

// identity is a resolved run identity.
type identity struct {
	RunAs RunAs
	Name  string
	UID   string // numeric uid, or SID on Windows
	GID   string // primary gid (Unix)
	Home  string
	// Root means the worker runs as the supervisor's own user: no switch.
	Root bool
}

// resolveIdentity turns r into a concrete user, creating the managed fleet
// user (and its home) if it does not exist yet.
func resolveIdentity(r RunAs) (*identity, error) {
	switch r.Kind {
	case KindRoot:
		u, err := user.Current()
		if err != nil {
			return nil, err
		}
		return &identity{RunAs: r, Name: u.Username, UID: u.Uid, GID: u.Gid, Home: u.HomeDir, Root: true}, nil
	case KindFleet:
		if _, err := createUser(ManagedUser, ""); err != nil {
			return nil, fmt.Errorf("creating the %s user: %w", ManagedUser, err)
		}
	case KindUser:
		if err := existingUserSupported(); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unknown run identity kind %q", r.Kind)
	}
	u, err := user.Lookup(r.Name())
	if err != nil {
		var unknown user.UnknownUserError
		if errors.As(err, &unknown) {
			return nil, fmt.Errorf("user %q does not exist", r.Name())
		}
		return nil, err
	}
	id := &identity{RunAs: r, Name: r.Name(), UID: u.Uid, GID: u.Gid, Home: u.HomeDir}
	if err := checkNotPrivileged(id); err != nil {
		return nil, err
	}
	if r.Kind == KindFleet {
		if err := ensureHome(id); err != nil {
			return nil, err
		}
	}
	return id, nil
}

func lookupUser(name string) (UserInfo, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return UserInfo{}, err
	}
	return UserInfo{Name: name, UID: u.Uid, Home: u.HomeDir}, nil
}
