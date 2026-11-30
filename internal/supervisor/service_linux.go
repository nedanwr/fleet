package supervisor

import (
	"fmt"
	"os"
	"strconv"
)

const unitPath = "/etc/systemd/system/" + ServiceName + ".service"

// InstallService registers the supervisor as a systemd unit that starts at
// boot and restarts on failure, and (re)starts it.
func InstallService(exe, stateDir string) error {
	if !have("systemctl") {
		return fmt.Errorf("systemd not found; run `%s supervise` from your init system instead", exe)
	}
	unit := fmt.Sprintf(`[Unit]
Description=Fleet node supervisor
Documentation=https://github.com/nedanwr/fleet
After=network-online.target tailscaled.service
Wants=network-online.target

[Service]
ExecStart=%s supervise --state %s
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
`, strconv.Quote(exe), strconv.Quote(stateDir))
	if err := os.WriteFile(unitPath, []byte(unit), 0o644); err != nil {
		return err
	}
	for _, args := range [][]string{{"daemon-reload"}, {"enable", ServiceName}, {"restart", ServiceName}} {
		if err := run("systemctl", args...); err != nil {
			return err
		}
	}
	return nil
}

// UninstallService stops and removes the systemd unit.
func UninstallService() error {
	run("systemctl", "disable", "--now", ServiceName) //nolint:errcheck // may not be loaded
	if err := os.Remove(unitPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	return run("systemctl", "daemon-reload")
}
