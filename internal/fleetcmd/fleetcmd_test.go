package fleetcmd

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInvokedAsFleet(t *testing.T) {
	for arg0, want := range map[string]bool{
		"fleet":                            true,
		"/usr/local/bin/fleet":             true,
		`C:\Program Files\Fleet\fleet.exe`: true,
		"FLEET.EXE":                        true,
		"fleet-node":                       false,
		"/usr/local/bin/fleet-plane":       false,
		"fleet-node_linux_amd64":           false,
		"fleetd":                           false,
	} {
		if got := invokedAsFleet(arg0); got != want {
			t.Errorf("invokedAsFleet(%q) = %v, want %v", arg0, got, want)
		}
	}
}

func TestRouting(t *testing.T) {
	type call struct {
		ran, forwarded string // joined args, "-" if not called
		code           int
	}
	cases := []struct {
		self    Role
		asFleet bool
		args    string
		want    call
		out     string // substring of stdout+stderr
	}{
		// As fleet: the role picks the binary.
		{Node, true, "node status", call{"status", "-", 0}, ""},
		{Node, true, "plane serve --https", call{"-", "plane:serve --https", 0}, ""},
		{Plane, true, "plane nodes", call{"nodes", "-", 0}, ""},
		{Plane, true, "node elevate -- id", call{"-", "node:elevate -- id", 0}, ""},
		{Node, true, "node", call{"", "-", 0}, ""},
		{Node, true, "", call{"-", "-", 2}, "fleet node <command>"},
		{Node, true, "help", call{"-", "-", 0}, "fleet plane <command>"},
		{Plane, true, "version", call{"version", "-", 0}, ""},
		{Node, true, "status", call{"-", "-", 2}, "did you mean 'fleet node status'"},
		{Plane, true, "__env-dump /tmp/x", call{"__env-dump /tmp/x", "-", 0}, ""},
		// Updating nodes goes through the plane, even typed as 'fleet node';
		// installing a node binary here stays with the node binary.
		{Plane, true, "node update web-1 db", call{"__update-nodes web-1 db", "-", 0}, ""},
		{Plane, true, "node update --all", call{"__update-nodes --all", "-", 0}, ""},
		{Plane, false, "node update --state /s --all", call{"__update-nodes --state /s --all", "-", 0}, ""},
		{Plane, true, "node update --binary ./fleet-node", call{"-", "node:update --binary ./fleet-node", 0}, ""},
		{Plane, true, "node update ./fleet-node", call{"-", "node:update ./fleet-node", 0}, ""},
		{Node, true, "node update web-1", call{"update web-1", "-", 0}, ""},
		// By its own name: as before, and a role prefix is accepted.
		{Node, false, "status", call{"status", "-", 0}, ""},
		{Node, false, "", call{"", "-", 0}, ""},
		{Node, false, "node status", call{"status", "-", 0}, ""},
		{Node, false, "plane serve", call{"-", "plane:serve", 0}, ""},
	}
	defer func(f func(Role) string) { otherVersion = f }(otherVersion)
	otherVersion = func(Role) string { return "" }
	for _, c := range cases {
		got := call{"-", "-", 0}
		run := func(a []string) int { got.ran = strings.Join(a, " "); return 0 }
		fwd := func(r Role, a []string, _ io.Writer) int {
			got.forwarded = string(r) + ":" + strings.Join(a, " ")
			return 0
		}
		var out bytes.Buffer
		got.code = main(c.self, c.asFleet, strings.Fields(c.args), run, fwd, &out, &out)
		if got != c.want {
			t.Errorf("%s asFleet=%v %q: got %+v, want %+v", c.self, c.asFleet, c.args, got, c.want)
		}
		if !strings.Contains(out.String(), c.out) {
			t.Errorf("%s asFleet=%v %q: output %q lacks %q", c.self, c.asFleet, c.args, out.String(), c.out)
		}
	}
}

func TestUpdatesNodes(t *testing.T) {
	dir := t.TempDir()
	file := "fleet-node-test-binary"
	os.WriteFile(filepath.Join(dir, file), []byte("x"), 0o755)
	wd, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(wd)
	for args, want := range map[string]bool{
		"web-1":                     true,
		"web-1 db-2":                true,
		"--all":                     true,
		"-all":                      true,
		"--state /tmp/plane --all":  true,
		"--state=/tmp/plane web-1":  true,
		"--state /tmp/plane web-1":  true,
		"-- web-1":                  true,
		"--binary fleet-node":       false,
		"--binary=./fleet-node":     false,
		"--allow-unsigned web-1":    false,
		"--release /r ./fleet-node": false,
		"./fleet-node":              false,
		"/usr/local/bin/fleet-node": false,
		`C:\fleet\fleet-node.exe`:   false,
		file:                        false, // an existing file here
		"":                          false,
		"-h":                        false,
		"--state /tmp/plane":        false,
		// Mixed: no node may be updated before the rest is rejected.
		"web-1 --binary ./fleet-node": false,
		"web-1 --binary=fleet-node":   false,
		"web-1 ./fleet-node":          false,
		"--all --binary ./fleet-node": false,
		"web-1 " + file:               false,
		"-- web-1 ./fleet-node":       false,
		"web-1 --release /r":          false,
	} {
		if got := UpdatesNodes(strings.Fields(args)); got != want {
			t.Errorf("UpdatesNodes(%q) = %v, want %v", args, got, want)
		}
	}
}
