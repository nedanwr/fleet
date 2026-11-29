//go:build !windows

package supervisor

import "context"

// IsService reports whether this process was started by the Windows service
// manager. Always false elsewhere: systemd and launchd run the supervisor as
// a plain process.
func IsService() bool { return false }

// RunAsService runs fn under the Windows service manager. Elsewhere it does
// nothing and reports false.
func RunAsService(func(context.Context) error) (bool, error) { return false, nil }
