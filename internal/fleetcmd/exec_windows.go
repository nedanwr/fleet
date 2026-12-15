package fleetcmd

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Exec runs path, under the name arg0, as a child with this console and
// returns its exit code; Windows cannot replace a process. Ctrl+C reaches
// the child through the shared console, so this process only waits for it:
// without Notify, Ctrl+C would end it first.
func Exec(path, arg0 string, args []string) (int, error) {
	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt)
	defer signal.Stop(c)
	cmd := exec.Command(path, args...)
	cmd.Args[0] = arg0
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	dieWithParent(cmd.Process.Pid)
	err := cmd.Wait()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), nil
	}
	if err != nil {
		return 0, err
	}
	return 0, nil
}

// dieWithParent puts the child in a job that Windows ends when this
// process does, however it ends: 'schtasks /End' kills only the task's
// own process, which after a plane update is the one waiting here. The
// job's handle is left open on purpose.
func dieWithParent(pid int) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE},
	}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		return
	}
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return
	}
	defer windows.CloseHandle(h)             //nolint:errcheck
	windows.AssignProcessToJobObject(job, h) //nolint:errcheck // without it the child only outlives a killed parent, as before
}
