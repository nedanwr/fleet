// Package planesvc registers the control plane as a background service that
// starts on its own and is restarted when it exits.
//
// The plane runs the local node in its own process, so agent work on the
// main machine runs as whoever runs the plane. The service therefore runs as
// the user who installs it, not as root: a launchd agent on macOS, a systemd
// user unit on Linux and a Scheduled Task on Windows. Installed by root, it
// becomes a system service (a launchd daemon or a system unit) running as
// root instead, matching what 'fleet plane serve' would do under sudo.
package planesvc

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// Name is the service's name: the systemd unit, the suffix of the launchd
// label, and the Scheduled Task.
const Name = "fleet-plane"

// Spec is what the service runs.
type Spec struct {
	Exe  string   // absolute path of the fleet-plane binary
	Args []string // arguments, starting with "serve"
	Log  string   // file the service's stdout and stderr are appended to
}

// Status is what the service manager reports.
type Status struct {
	Installed bool
	Running   bool
	Path      string // the unit, plist or task name
	Detail    string // extra state from the service manager, if any
}

// Install registers the service, enables it at login or boot, and
// (re)starts it. Warnings are things the user should fix for the service to
// survive a logout or reboot; the service is installed regardless.
func Install(s Spec) (warnings []string, err error) { return install(s) }

// Uninstall stops the service and removes it. Removing a service that is
// not installed is not an error.
func Uninstall() error { return uninstall() }

// Query reports whether the service is installed and running.
func Query() (Status, error) { return query() }

// run runs a service manager command and returns its combined output, with
// the output in the error when it fails.
func run(name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	s := strings.TrimSpace(out.String())
	if err != nil {
		if s == "" {
			return s, fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
		}
		return s, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, s)
	}
	return s, nil
}
