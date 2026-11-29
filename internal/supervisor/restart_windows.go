package supervisor

import "errors"

// Reexec cannot replace a process in place on Windows. Under the service
// manager, the supervisor instead exits with a failure and the service's
// recovery actions start the new binary.
func Reexec(string) error {
	return errors.New("the node binary was updated; start the supervisor again to run it")
}
