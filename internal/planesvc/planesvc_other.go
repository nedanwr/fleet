//go:build !linux && !darwin && !windows

package planesvc

import (
	"errors"
	"runtime"
)

var errUnsupported = errors.New("running the plane as a service is not supported on " + runtime.GOOS +
	"; run 'fleet plane serve' from your init system instead")

func install(Spec) ([]string, error) { return nil, errUnsupported }
func uninstall() error               { return errUnsupported }
func query() (Status, error)         { return Status{}, errUnsupported }
