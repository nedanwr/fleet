//go:build darwin || linux

package supervisor

import (
	"strconv"
	"strings"
	"testing"

	"github.com/nedanwr/fleet/internal/planesvc"
)

func TestServiceFiles(t *testing.T) {
	s := spec("/usr/local/bin/fleet-node", "/var/lib/fleet-node")
	s.Log = "/var/log/fleet-node.log"
	if got, want := planesvc.Plist(s), `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>io.github.nedanwr.fleet-node</string>
	<key>ProgramArguments</key>
	<array>
		<string>/usr/local/bin/fleet-node</string>
		<string>supervise</string>
		<string>--state</string>
		<string>/var/lib/fleet-node</string>
	</array>
	<key>RunAtLoad</key><true/>
	<key>KeepAlive</key><true/>
	<key>ThrottleInterval</key><integer>10</integer>
	<key>StandardOutPath</key><string>/var/log/fleet-node.log</string>
	<key>StandardErrorPath</key><string>/var/log/fleet-node.log</string>
</dict>
</plist>
`; got != want {
		t.Errorf("plist:\n%s\nwant:\n%s", got, want)
	}
	s.Log = "" // systemd sends output to the journal
	if got, want := planesvc.Unit(s), `[Unit]
Description=Fleet node supervisor
Documentation=https://github.com/nedanwr/fleet
After=network-online.target tailscaled.service
Wants=network-online.target

[Service]
ExecStart="/usr/local/bin/fleet-node" "supervise" "--state" "/var/lib/fleet-node"
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
`; got != want {
		t.Errorf("unit:\n%s\nwant:\n%s", got, want)
	}
}

// TestUnitEscapes undoes systemd's quoting, specifier and variable expansion
// on ExecStart and expects the original arguments back.
func TestUnitEscapes(t *testing.T) {
	dir := "/srv/100% $HOME ${X}/fleet"
	exe := "/opt/$fleet 100% node"
	unit := planesvc.Unit(spec(exe, dir))
	_, line, _ := strings.Cut(unit, "\nExecStart=")
	line, _, _ = strings.Cut(line, "\n")
	var args []string
	for n, q := range strings.SplitAfter(line, `" `) {
		a, err := strconv.Unquote(strings.TrimSuffix(q, " "))
		if err != nil {
			t.Fatalf("%q: %v", q, err)
		}
		var b strings.Builder
		for i := 0; i < len(a); i++ {
			if c := a[i]; c == '%' || c == '$' && n > 0 {
				if i+1 == len(a) || a[i+1] != c {
					t.Fatalf("systemd expands %q in %q", a[i:], a)
				}
				i++
			}
			b.WriteByte(a[i])
		}
		args = append(args, b.String())
	}
	if want := []string{exe, "supervise", "--state", dir}; strings.Join(args, "|") != strings.Join(want, "|") {
		t.Errorf("ExecStart %s gives %q, want %q", line, args, want)
	}
}
