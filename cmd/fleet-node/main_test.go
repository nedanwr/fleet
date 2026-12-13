package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nedanwr/fleet/internal/supervisor"
)

// TestRunArgs drives the command line through every path that stops before
// touching the system: no case reaches a privilege check, the network or a
// running supervisor.
func TestRunArgs(t *testing.T) {
	dir, outDir := t.TempDir(), t.TempDir()
	t.Setenv(supervisor.SocketEnv, filepath.Join(outDir, "none.sock"))
	for _, c := range []struct {
		args string
		code int
		out  string
	}{
		{"", 2, "Commands:"},
		{"bogus", 2, `unknown command "bogus"`},
		{"--state x status", 2, `unknown command "--state"`}, // flags follow the command
		{"help", 0, "Commands:"},
		{"--help", 0, "Commands:"},
		{"-h", 0, "Commands:"},
		{"version", 0, "fleet-node "},
		{"--version", 0, "fleet-node "},
		{"-v", 0, "fleet-node "},
		{"pair -h", 0, "Usage: fleet node pair"},
		{"pair --bogus", 1, "flag provided but not defined: -bogus"},
		{"pair --plane p", 1, "--token is required"},
		{"status --state $D", 1, "fleet node status:"},
		{"install extra", 2, "Usage: fleet node install"},
		{"install --plane p extra --token t", 2, "Usage: fleet node install"},
		{"install --bogus", 1, "flag provided but not defined"},
		{"service", 2, "Usage: fleet node service"},
		{"service bogus", 2, "Usage: fleet node service"},
		{"service --state $D install", 2, "Usage: fleet node service"}, // the action comes first
		{"service install --bogus", 1, "flag provided but not defined"},
		{"elevate", 2, "Usage: fleet node elevate"},
		{"elevate --cwd / --reason r", 2, "Usage: fleet node elevate"},
		{"elevate --bogus -- true", 1, "flag provided but not defined"},
		{"elevate --cwd / -- true", 1, "fleet node elevate:"}, // parsed, then no supervisor
		{"approvals approve", 2, "Usage: fleet node approvals"},
		{"approvals bogus", 2, "Usage: fleet node approvals"},
		{"approvals --socket $D/s approve id", 2, "Usage: fleet node approvals"},
		{"approvals approve id --bogus", 1, "flag provided but not defined"},
		{"approvals deny id --socket $D/s", 1, "fleet node approvals:"},
		{"update", 2, "fleet node update --binary"},
		{"update --allow-unsigned", 2, "fleet node update --binary"},
		{"update --binary ./f extra", 2, "fleet node update --binary"},
		{"update web-1 --binary ./f", 2, "fleet node update --binary"},
		{"config --lock --unlock --state $D", 1, "not both"},
		{"rotate-key --bogus", 1, "flag provided but not defined"},
	} {
		f, err := os.CreateTemp(outDir, "out")
		if err != nil {
			t.Fatal(err)
		}
		stdout, stderr := os.Stdout, os.Stderr
		os.Stdout, os.Stderr = f, f
		args := strings.Fields(c.args)
		for i := range args {
			args[i] = strings.ReplaceAll(args[i], "$D", dir)
		}
		code := run(args)
		os.Stdout, os.Stderr = stdout, stderr
		f.Close()
		out, _ := os.ReadFile(f.Name())
		if code != c.code || !strings.Contains(string(out), c.out) {
			t.Errorf("fleet node %s: exit %d, want %d with %q; output:\n%s", c.args, code, c.code, c.out, out)
		}
	}
	if left, _ := os.ReadDir(dir); len(left) > 0 {
		t.Errorf("state directory written: %v", left)
	}
}
