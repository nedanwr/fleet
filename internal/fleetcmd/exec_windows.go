package fleetcmd

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
)

// execRole runs path as a child with this console and returns its exit code;
// Windows cannot replace a process. Ctrl+C reaches the child through the
// shared console, so this process only waits for it.
func execRole(path string, args []string) (int, error) {
	signal.Ignore(os.Interrupt)
	cmd := exec.Command(path, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), nil
	}
	if err != nil {
		return 0, err
	}
	return 0, nil
}
