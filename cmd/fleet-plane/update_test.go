package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/nedanwr/fleet/internal/install"
)

func TestUpdatePlaneArgs(t *testing.T) {
	state := t.TempDir()
	for _, c := range []struct {
		args string
		want string
	}{
		{"--all", "fleet node update"},
		{"--all=true", "fleet node update"},
		{"web-1", "fleet node update"},
		{"--binary ./fleet-plane --version v1.0.0", "not both"},
		{"--release ./dist", "--release goes with --binary"},
	} {
		err := updatePlane(append(strings.Fields(c.args), "--state", state))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("update %s: %v, want %q", c.args, err, c.want)
		}
	}
	if !errors.Is(updatePlane([]string{"--all"}), errNodesNotPlane) {
		t.Error("--all is not pointed at fleet node update")
	}
}

// The restart after an update: the process starts its binary again with
// the same arguments (in place on Unix, as a waited-for child on Windows).
func TestRestartSelf(t *testing.T) {
	if count := os.Getenv("FLEET_TEST_RESTART"); count != "" {
		// The helper process: restart once, then report.
		n, _ := strconv.Atoi(count)
		if n >= 1 {
			os.Stdout.WriteString("restarted with " + strings.Join(os.Args[1:], " ") + "\n")
			os.Exit(7)
		}
		os.Setenv("FLEET_TEST_RESTART", "1")
		exe, err := install.Self()
		if err != nil {
			os.Exit(3)
		}
		restartSelf(exe)
		os.Exit(4) // not reached
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestRestartSelf$")
	cmd.Env = append(os.Environ(), "FLEET_TEST_RESTART=0")
	cmd.Dir = filepath.Dir(exe)
	out, err := cmd.Output()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 7 {
		t.Fatalf("helper: %v, output %q", err, out)
	}
	if !strings.Contains(string(out), "restarted with -test.run=^TestRestartSelf$") {
		t.Errorf("output %q", out)
	}
}
