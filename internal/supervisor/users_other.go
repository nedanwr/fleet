//go:build !linux && !darwin && !windows

package supervisor

import (
	"errors"
	"runtime"
)

var errUnsupported = errors.New("user management is not supported on " + runtime.GOOS)

func defaultHome(string) string               { return "" }
func existingUserSupported() error            { return nil }
func checkNotPrivileged(*identity) error      { return nil }
func ensureHome(*identity) error              { return nil }
func createUser(string, string) (bool, error) { return false, errUnsupported }
func deleteUser(string, bool) error           { return errUnsupported }
func setGroups(string, []string) error        { return errUnsupported }
