package planesvc

import (
	"strings"
	"testing"
)

func TestPlist(t *testing.T) {
	p := Plist(Spec{Exe: "/opt/fleet/fleet-plane", Args: []string{"serve", "--state", "/Users/a&b/fleet"}, Log: "/tmp/plane.log"})
	for _, want := range []string{
		"<string>io.github.nedanwr.fleet-plane</string>",
		"\t\t<string>/opt/fleet/fleet-plane</string>\n\t\t<string>serve</string>\n\t\t<string>--state</string>\n\t\t<string>/Users/a&amp;b/fleet</string>\n",
		"<key>KeepAlive</key><true/>",
		"<key>StandardErrorPath</key><string>/tmp/plane.log</string>",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("plist missing %q:\n%s", want, p)
		}
	}
}

func TestParsePrint(t *testing.T) {
	out := "gui/501/io.github.nedanwr.fleet-plane = {\n\tstate = running\n\targuments = {\n\t\t--state\n\t}\n\tlast exit code = (never exited)\n\tevent sources = {\n\t\tstate = active\n\t}\n}"
	if running, detail := parsePrint(out); !running || detail != "running" {
		t.Errorf("running job: got %v %q", running, detail)
	}
	out = "\tstate = not running\n\tlast exit code = 1\n\t\tstate = active\n"
	if running, detail := parsePrint(out); running || detail != "not running, last exit code 1" {
		t.Errorf("stopped job: got %v %q", running, detail)
	}
}
