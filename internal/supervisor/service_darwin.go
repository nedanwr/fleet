package supervisor

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"os"
)

const (
	launchdLabel = "io.github.nedanwr." + ServiceName
	plistPath    = "/Library/LaunchDaemons/" + launchdLabel + ".plist"
	launchdLog   = "/var/log/" + ServiceName + ".log"
)

func xmlEscape(s string) string {
	var b bytes.Buffer
	xml.EscapeText(&b, []byte(s)) //nolint:errcheck // bytes.Buffer never fails
	return b.String()
}

// InstallService registers the supervisor as a launchd daemon that starts at
// boot and is kept alive, and (re)starts it.
func InstallService(exe, stateDir string) error {
	plist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>%s</string>
	<key>ProgramArguments</key>
	<array>
		<string>%s</string>
		<string>supervise</string>
		<string>--state</string>
		<string>%s</string>
	</array>
	<key>RunAtLoad</key><true/>
	<key>KeepAlive</key><true/>
	<key>StandardOutPath</key><string>%s</string>
	<key>StandardErrorPath</key><string>%s</string>
</dict>
</plist>
`, launchdLabel, xmlEscape(exe), xmlEscape(stateDir), launchdLog, launchdLog)
	if err := os.WriteFile(plistPath, []byte(plist), 0o644); err != nil {
		return err
	}
	run("launchctl", "bootout", "system/"+launchdLabel) //nolint:errcheck // not loaded yet
	return run("launchctl", "bootstrap", "system", plistPath)
}

// UninstallService stops and removes the launchd daemon.
func UninstallService() error {
	run("launchctl", "bootout", "system/"+launchdLabel) //nolint:errcheck
	if err := os.Remove(plistPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
