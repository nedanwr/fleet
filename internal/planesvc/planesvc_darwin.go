package planesvc

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const label = "io.github.nedanwr." + Name

// target is where the job lives: a per-user launchd agent in the user's GUI
// domain, or a system daemon when root installs it.
func target() (plist, domain string, err error) {
	if os.Geteuid() == 0 {
		return "/Library/LaunchDaemons/" + label + ".plist", "system", nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", "", err
	}
	return filepath.Join(home, "Library", "LaunchAgents", label+".plist"), fmt.Sprintf("gui/%d", os.Getuid()), nil
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	xml.EscapeText(&b, []byte(s)) //nolint:errcheck // bytes.Buffer never fails
	return b.String()
}

// Plist is the launchd job for s.
func Plist(s Spec) string {
	var args strings.Builder
	for _, a := range append([]string{s.Exe}, s.Args...) {
		fmt.Fprintf(&args, "\t\t<string>%s</string>\n", xmlEscape(a))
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
	<key>ProcessType</key><string>Background</string>
	<key>StandardOutPath</key><string>%s</string>
	<key>StandardErrorPath</key><string>%s</string>
</dict>
</plist>
`, label, args.String(), xmlEscape(s.Log), xmlEscape(s.Log))
}

func install(s Spec) ([]string, error) {
	plist, domain, err := target()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(plist), 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(plist, []byte(Plist(s)), 0o644); err != nil {
		return nil, err
	}
	run("launchctl", "bootout", domain+"/"+label) //nolint:errcheck // not loaded yet
	if _, err := run("launchctl", "bootstrap", domain, plist); err != nil {
		if domain != "system" {
			return nil, fmt.Errorf("%w\n(a per-user launchd agent needs you to be logged in to this Mac's desktop; over SSH alone, install it as root with sudo instead)", err)
		}
		return nil, err
	}
	return nil, nil
}

func uninstall() error {
	plist, domain, err := target()
	if err != nil {
		return err
	}
	run("launchctl", "bootout", domain+"/"+label) //nolint:errcheck // may not be loaded
	if err := os.Remove(plist); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func query() (Status, error) {
	plist, domain, err := target()
	if err != nil {
		return Status{}, err
	}
	st := Status{Path: plist}
	if _, err := os.Stat(plist); err != nil {
		return st, nil
	}
	st.Installed = true
	out, err := run("launchctl", "print", domain+"/"+label)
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
