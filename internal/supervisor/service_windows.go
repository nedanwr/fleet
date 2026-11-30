package supervisor

import (
	"context"
	"errors"
	"fmt"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

// IsService reports whether the service control manager started this
// process.
func IsService() bool {
	ok, err := svc.IsWindowsService()
	return err == nil && ok
}

// RunAsService runs fn as the Windows service, cancelling its context when
// the service is stopped or the machine shuts down. It reports false if the
// process was not started by the service manager.
func RunAsService(fn func(context.Context) error) (bool, error) {
	if !IsService() {
		return false, nil
	}
	h := &serviceHandler{fn: fn}
	if err := svc.Run(ServiceName, h); err != nil {
		return true, err
	}
	return true, h.err
}

type serviceHandler struct {
	fn  func(context.Context) error
	err error
}

func (h *serviceHandler) Execute(_ []string, req <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	status <- svc.Status{State: svc.StartPending}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- h.fn(ctx) }()
	status <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	for {
		select {
		case h.err = <-done:
			if h.err != nil {
				return true, 1 // service-specific failure, so recovery restarts it
			}
			return false, 0
		case c := <-req:
			switch c.Cmd {
			case svc.Interrogate:
				status <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				status <- svc.Status{State: svc.StopPending}
				cancel()
				h.err = <-done
				return false, 0
			}
		}
	}
}

// InstallService registers the supervisor as an automatic-start service
// running as LocalSystem with restart-on-failure, and (re)starts it.
func InstallService(exe, stateDir string) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(ServiceName)
	if err == nil {
		cfg, err := s.Config()
		if err == nil {
			cfg.BinaryPathName = windows.EscapeArg(exe) + " supervise --state " + windows.EscapeArg(stateDir)
			cfg.StartType = mgr.StartAutomatic
			err = s.UpdateConfig(cfg)
		}
		if err == nil {
			err = stopService(s)
		}
		if err != nil {
			s.Close()
			return err
		}
	} else {
		s, err = m.CreateService(ServiceName, exe, mgr.Config{
			DisplayName: "Fleet Node",
			Description: "Runs Fleet agent work on this machine as an unprivileged user.",
			StartType:   mgr.StartAutomatic,
		}, "supervise", "--state", stateDir)
		if err != nil {
			return err
		}
	}
	defer s.Close()
	err = s.SetRecoveryActions([]mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 30 * time.Second},
		{Type: mgr.ServiceRestart, Delay: time.Minute},
	}, uint32((24 * time.Hour).Seconds()))
	if err != nil {
		return err
	}
	// Apply them when the service stops itself with an error too, which is
	// how the supervisor restarts on an updated binary (see ErrRestart).
	if err := s.SetRecoveryActionsOnNonCrashFailures(true); err != nil {
		return err
	}
	return s.Start()
}

// UninstallService stops and deletes the service.
func UninstallService() error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(ServiceName)
	if err != nil {
		return fmt.Errorf("service %s is not installed", ServiceName)
	}
	defer s.Close()
	if err := stopService(s); err != nil {
		return err
	}
	return s.Delete()
}

func stopService(s *mgr.Service) error {
	st, err := s.Control(svc.Stop)
	if err != nil {
		if errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
			return nil
		}
		return err
	}
	deadline := time.Now().Add(30 * time.Second)
	for st.State != svc.Stopped {
		if time.Now().After(deadline) {
			return errors.New("timed out waiting for the service to stop")
		}
		time.Sleep(300 * time.Millisecond)
		if st, err = s.Query(); err != nil {
			return err
		}
	}
	return nil
}
