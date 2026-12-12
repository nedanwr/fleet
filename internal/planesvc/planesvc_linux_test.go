package planesvc

import (
	"strings"
	"testing"
)

func TestUnit(t *testing.T) {
	s := Spec{Exe: "/usr/local/bin/fleet-plane", Args: []string{"serve", "--state", "/home/a b/100%"}, Log: "/home/a b/100%/plane.log"}
	user := Unit(s, false)
	for _, want := range []string{
		`ExecStart="/usr/local/bin/fleet-plane" "serve" "--state" "/home/a b/100%%"`,
		"StandardOutput=append:/home/a b/100%%/plane.log",
		"StandardError=append:/home/a b/100%%/plane.log",
		"WantedBy=default.target",
	} {
		if !strings.Contains(user, want) {
			t.Errorf("user unit missing %q:\n%s", want, user)
		}
	}
	if strings.Contains(user, "network-online.target") {
		t.Errorf("user unit orders against a system target:\n%s", user)
	}
	if sys := Unit(s, true); !strings.Contains(sys, "WantedBy=multi-user.target") || !strings.Contains(sys, "After=network-online.target") {
		t.Errorf("system unit:\n%s", sys)
	}
}
