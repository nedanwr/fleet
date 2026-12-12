// Package planesvc registers the control plane, or on macOS and Linux the
// node supervisor, as a background service that starts on its own and is
// restarted when it exits.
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
	"encoding/xml"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Spec is the service and what it runs.
type Spec struct {
	Name        string // the systemd unit, the suffix of the launchd label, and the Scheduled Task
	Description string // the systemd unit's description
	// System makes it a system service at normal priority even when not
	// installed by root (which then fails): a machine's daemon rather than
	// a user's background job.
	System bool
	Exe    string   // absolute path of the binary
	Args   []string // its arguments
	Log    string   // file stdout and stderr are appended to; empty leaves systemd's output in the journal
}

// Status is what the service manager reports.
type Status struct {
	Installed bool
	Running   bool
	Path      string // the unit, plist or task name
	Detail    string // extra state from the service manager, if any
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	xml.EscapeText(&b, []byte(s)) //nolint:errcheck // bytes.Buffer never fails
	return b.String()
}

func label(s Spec) string { return "io.github.nedanwr." + s.Name }

// Plist is the launchd job for s.
func Plist(s Spec) string {
	var args strings.Builder
	for _, a := range append([]string{s.Exe}, s.Args...) {
		fmt.Fprintf(&args, "\t\t<string>%s</string>\n", xmlEscape(a))
	}
	background := "\t<key>ProcessType</key><string>Background</string>\n"
	if s.System {
		background = ""
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>%s</string>
	<key>ProgramArguments</key>
	<array>
%s	</array>
	<key>RunAtLoad</key><true/>
	<key>KeepAlive</key><true/>
	<key>ThrottleInterval</key><integer>10</integer>
%s	<key>StandardOutPath</key><string>%s</string>
	<key>StandardErrorPath</key><string>%s</string>
</dict>
</plist>
`, label(s), args.String(), background, xmlEscape(s.Log), xmlEscape(s.Log))
}

// Unit is the systemd unit for s: a system unit if s.System, else a user
// unit.
func Unit(s Spec) string {
	quoted := make([]string, 0, len(s.Args)+1)
	for i, a := range append([]string{s.Exe}, s.Args...) {
		// systemd expands % specifiers in every word, even inside quotes, and
		// $ variables only in arguments: the executable path is taken as is.
		if a = strings.ReplaceAll(a, "%", "%%"); i > 0 {
			a = strings.ReplaceAll(a, "$", "$$")
		}
		quoted = append(quoted, strconv.Quote(a))
	}
	// The node reaches the plane through tailscaled; ordering after a unit
	// that is not installed is a no-op.
	after, wantedBy := "After=network-online.target tailscaled.service\nWants=network-online.target\n", "multi-user.target"
	if !s.System {
		// A user manager cannot order against system units such as
		// network-online.target; tsnet retries until the network is up.
		after, wantedBy = "", "default.target"
	}
	var log string
	if s.Log != "" {
		// systemd expands % specifiers in the append: paths too.
		l := strings.ReplaceAll(s.Log, "%", "%%")
		log = fmt.Sprintf("StandardOutput=append:%s\nStandardError=append:%s\n", l, l)
	}
	return fmt.Sprintf(`[Unit]
Description=%s
Documentation=https://github.com/nedanwr/fleet
%s
[Service]
ExecStart=%s
Restart=always
RestartSec=5
%s
[Install]
WantedBy=%s
`, s.Description, after, strings.Join(quoted, " "), log, wantedBy)
}

// Install registers the service, enables it at login or boot, and
// (re)starts it. Warnings are things the user should fix for the service to
// survive a logout or reboot; the service is installed regardless.
func Install(s Spec) (warnings []string, err error) { return install(s) }

// Uninstall stops the service and removes it. Removing a service that is
// not installed is not an error.
func Uninstall(s Spec) error { return uninstall(s) }

// Query reports whether the service is installed and running.
func Query(s Spec) (Status, error) { return query(s) }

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
