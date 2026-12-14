package planesvc

import (
	"bytes"
	"encoding/binary"
	"encoding/csv"
	"errors"
	"fmt"
	"os"
	"os/user"
	"strings"
	"unicode/utf16"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// taskName is the Scheduled Task for the account with SID sid, in a Fleet
// folder of the task library. Tasks are machine-wide, so the SID keeps each
// account's task apart.
func taskName(s Spec, sid string) string { return `\Fleet\` + sid + `\` + s.Name }

// taskMissing reports whether task tn is not registered. schtasks exits 1
// for every error and prints it in the display language, so this looks for
// the key the Task Scheduler keeps per task instead. A missing key is not
// found whatever its ACLs; an unreadable one is not missing.
func taskMissing(tn string) bool {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows NT\CurrentVersion\Schedule\TaskCache\Tree`+tn, registry.QUERY_VALUE)
	if err == nil {
		k.Close()
	}
	return errors.Is(err, registry.ErrNotExist)
}

// TaskXML is the Scheduled Task for s, run as account. It starts at boot, at
// the account's logon and every five minutes (a start is ignored while one
// is running), so it comes back within minutes of exiting or being killed,
// which RestartOnFailure does not cover. It runs at normal priority without
// a window or a stored password (S4U) and never times out. A task cannot
// redirect output, so the plane writes its own log with --log-file.
func TaskXML(s Spec, account string) string {
	args := make([]string, 0, len(s.Args)+2)
	for _, a := range append(s.Args, "--log-file", s.Log) {
		args = append(args, windows.EscapeArg(a))
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo>
    <Description>Fleet control plane</Description>
  </RegistrationInfo>
  <Triggers>
    <BootTrigger><Enabled>true</Enabled></BootTrigger>
    <LogonTrigger><Enabled>true</Enabled><UserId>%[1]s</UserId></LogonTrigger>
    <TimeTrigger>
      <StartBoundary>2000-01-01T00:00:00</StartBoundary>
      <Repetition><Interval>PT5M</Interval></Repetition>
    </TimeTrigger>
  </Triggers>
  <Principals>
    <Principal id="Author">
      <UserId>%[1]s</UserId>
      <LogonType>S4U</LogonType>
      <RunLevel>LeastPrivilege</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <StartWhenAvailable>true</StartWhenAvailable>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <Priority>4</Priority>
    <RestartOnFailure><Interval>PT1M</Interval><Count>999</Count></RestartOnFailure>
    <Enabled>true</Enabled>
  </Settings>
  <Actions Context="Author">
    <Exec>
      <Command>%[2]s</Command>
      <Arguments>%[3]s</Arguments>
    </Exec>
  </Actions>
</Task>
`, xmlEscape(account), xmlEscape(s.Exe), xmlEscape(strings.Join(args, " ")))
}

// utf16File encodes s as UTF-16LE with a byte order mark, which schtasks
// expects of task XML.
func utf16File(s string) []byte {
	var b bytes.Buffer
	b.Write([]byte{0xFF, 0xFE})
	binary.Write(&b, binary.LittleEndian, utf16.Encode([]rune(s))) //nolint:errcheck // bytes.Buffer never fails
	return b.Bytes()
}

func install(s Spec) ([]string, error) {
	u, err := user.Current()
	if err != nil {
		return nil, err
	}
	f, err := os.CreateTemp("", "fleet-plane-task-*.xml")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(utf16File(TaskXML(s, u.Username)))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	tn := taskName(s, u.Uid)
	run("schtasks", "/End", "/TN", tn) //nolint:errcheck // may not exist or run
	if _, err := run("schtasks", "/Create", "/TN", tn, "/XML", f.Name(), "/F"); err != nil {
		return nil, fmt.Errorf("%w\n(a task that runs without a stored password needs an elevated PowerShell to register; run this again as administrator)", err)
	}
	// The time trigger may have started the old task since /End.
	run("schtasks", "/End", "/TN", tn) //nolint:errcheck // may not be running
	if _, err := run("schtasks", "/Run", "/TN", tn); err != nil {
		return nil, err
	}
	return nil, nil
}

func uninstall(s Spec) error {
	u, err := user.Current()
	if err != nil {
		return err
	}
	tn := taskName(s, u.Uid)
	if _, err := run("schtasks", "/Query", "/TN", tn); err != nil {
		if taskMissing(tn) {
			return nil // not installed
		}
		return err
	}
	// Disabled first: the time trigger must not start it between /End and
	// /Delete, which leaves a running instance alone.
	if _, err := run("schtasks", "/Change", "/TN", tn, "/DISABLE"); err != nil {
		return err
	}
	run("schtasks", "/End", "/TN", tn) //nolint:errcheck // may not be running
	_, err = run("schtasks", "/Delete", "/TN", tn, "/F")
	return err
}

func query(s Spec) (Status, error) {
	u, err := user.Current()
	if err != nil {
		return Status{}, err
	}
	tn := taskName(s, u.Uid)
	st := Status{Path: "Task Scheduler " + tn}
	out, err := run("schtasks", "/Query", "/TN", tn, "/FO", "CSV", "/NH", "/V")
	if err != nil {
		if taskMissing(tn) {
			return st, nil
		}
		// Unknown, not absent: callers that ignore the error keep treating
		// the service as installed.
		st.Installed = true
		st.Detail = "unknown"
		return st, err
	}
	st.Installed = true
	st.Running, st.Detail = parseQuery(out)
	return st, nil
}

// schedTaskRunning is SCHED_S_TASK_RUNNING, the Last Result of a task with
// an instance running.
const schedTaskRunning = "267009" // 0x41301

// schedTaskRefused replaces it when the five-minute trigger fires while
// that instance runs: the start was refused (IgnoreNew). The instance's
// exit code replaces either.
const schedTaskRefused = "-2147020576" // 0x800710E0

// parseQuery reads the task's state from 'schtasks /Query /FO CSV /NH /V'.
// The Status column is localized, so it is only shown; whether the task is
// running comes from the numeric Last Result. The verbose output has a row
// per trigger, all with the same task state, so the first row is enough.
func parseQuery(out string) (running bool, detail string) {
	// "HostName","TaskName","Next Run Time","Status","Logon Mode",
	// "Last Run Time","Last Result",...
	rec, err := csv.NewReader(strings.NewReader(out)).Read()
	if err != nil || len(rec) < 7 {
		return false, ""
	}
	res := strings.TrimSpace(rec[6])
	return res == schedTaskRunning || res == schedTaskRefused, strings.ToLower(rec[3])
}
