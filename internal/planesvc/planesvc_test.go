package planesvc

import (
	"strings"
	"testing"
)

func TestPlist(t *testing.T) {
	p := Plist(Spec{Name: "fleet-plane", Exe: "/opt/fleet/fleet-plane", Args: []string{"serve", "--state", "/Users/a&b/fleet"}, Log: "/tmp/plane.log"})
	for _, want := range []string{
		"<string>io.github.nedanwr.fleet-plane</string>",
		"\t\t<string>/opt/fleet/fleet-plane</string>\n\t\t<string>serve</string>\n\t\t<string>--state</string>\n\t\t<string>/Users/a&amp;b/fleet</string>\n",
		"<key>KeepAlive</key><true/>",
		"<key>ProcessType</key><string>Background</string>",
		"<key>StandardErrorPath</key><string>/tmp/plane.log</string>",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("plist missing %q:\n%s", want, p)
		}
	}
}

func TestUnit(t *testing.T) {
	s := Spec{Name: "fleet-plane", Description: "Fleet control plane", Exe: "/usr/local/bin/fleet-plane", Args: []string{"serve", "--state", "/home/a b/100%"}, Log: "/home/a b/100%/plane.log"}
	user := Unit(s)
	for _, want := range []string{
		`ExecStart="/usr/local/bin/fleet-plane" "serve" "--state" "/home/a b/100%%"`,
		"StandardOutput=append:/home/a b/100%%/plane.log",
		"StandardError=append:/home/a b/100%%/plane.log",
		"Description=Fleet control plane\n",
		"WantedBy=default.target",
	} {
		if !strings.Contains(user, want) {
			t.Errorf("user unit missing %q:\n%s", want, user)
		}
	}
	if strings.Contains(user, "network-online.target") {
		t.Errorf("user unit orders against a system target:\n%s", user)
	}
	s.System = true
	if sys := Unit(s); !strings.Contains(sys, "WantedBy=multi-user.target") || !strings.Contains(sys, "After=network-online.target") {
		t.Errorf("system unit:\n%s", sys)
	}
}
