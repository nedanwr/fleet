//go:build !linux && !darwin && !windows

package supervisor

import (
	"errors"
	"runtime"
)

func InstallService(string, string) error {
	return errors.New("service install is not supported on " + runtime.GOOS)
}

func UninstallService() error {
	return errors.New("service install is not supported on " + runtime.GOOS)
}
