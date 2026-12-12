//go:build darwin || linux

package supervisor

import (
	"runtime"

	"github.com/nedanwr/fleet/internal/planesvc"
)

// spec is the supervisor's service: a launchd daemon or systemd system unit
// that starts at boot and is kept alive.
func spec(exe, stateDir string) planesvc.Spec {
	s := planesvc.Spec{Name: ServiceName, Description: "Fleet node supervisor", System: true, Exe: exe, Args: []string{"supervise", "--state", stateDir}}
	if runtime.GOOS == "darwin" { // systemd keeps output in the journal
		s.Log = "/var/log/" + ServiceName + ".log"
	}
	return s
}

// InstallService registers the supervisor as a service and (re)starts it.
func InstallService(exe, stateDir string) error {
	_, err := planesvc.Install(spec(exe, stateDir))
	return err
}

// UninstallService stops and removes the service.
func UninstallService() error { return planesvc.Uninstall(spec("", "")) }
