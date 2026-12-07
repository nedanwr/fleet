package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/nedanwr/fleet/internal/plane"
	"github.com/nedanwr/fleet/internal/planesvc"
)

const serviceUsage = `Usage:
  fleet plane service install [serve flags]   run 'fleet plane serve' in the background, at login or boot
  fleet plane service uninstall               stop the service and remove it
  fleet plane service status [--state dir]    show whether it is running, and its log

'install' takes the same flags as 'serve' (run 'fleet plane serve -h') and
starts the service with them; run it again to change them. The service runs
as you, like 'serve' would, so the local node runs agent commands as you.
Run as root, it installs a system service that runs as root instead.
`

func service(args []string) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, serviceUsage)
		return flag.ErrHelp
	}
	switch args[0] {
	case "install":
		return serviceInstall(args[1:])
	case "uninstall", "remove":
		if len(args) > 1 {
			return fmt.Errorf("uninstall takes no arguments")
		}
		if err := planesvc.Uninstall(); err != nil {
			return err
		}
		fmt.Fprintln(os.Stderr, "Service removed. Its state (keys, database, tailnet login) is kept; 'fleet plane serve' uses it as before.")
		return nil
	case "status":
		return serviceStatus(args[1:])
	case "help", "-h", "--help":
		fmt.Print(serviceUsage)
		return flag.ErrHelp
	default:
		fmt.Fprintf(os.Stderr, "fleet plane service: unknown command %q\n\n%s", args[0], serviceUsage)
		return flag.ErrHelp
	}
}

// logPath is the service's log, in the state directory.
func logPath(state, flagged string) string {
	if flagged != "" {
		return flagged
	}
	return filepath.Join(state, "plane.log")
}

func serviceInstall(args []string) error {
	f := newServeFlags("service install", "")
	if err := f.parse(args); err != nil {
		return err
	}
	if f.fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", f.fs.Arg(0))
	}
	state, err := filepath.Abs(*f.state)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(state, 0o700); err != nil {
		return err
	}
	logFile, err := filepath.Abs(logPath(state, *f.logFile))
	if err != nil {
		return err
	}

	// A plane already serving this state directory in a terminal would keep
	// the service from starting.
	if st, _ := planesvc.Query(); !st.Running && planeAnswers(state) {
		return fmt.Errorf("a plane is already running for %s (in a terminal?); stop it, then run this again", state)
	}

	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return err
	}
	if tmp, err := filepath.EvalSymlinks(os.TempDir()); err == nil && strings.HasPrefix(exe, tmp+string(filepath.Separator)) {
		return fmt.Errorf("%s is a temporary build (go run?); install fleet-plane somewhere permanent first", exe)
	}

	svcArgs := []string{"serve", "--state", state}
	var visitErr error
	f.fs.Visit(func(fl *flag.Flag) {
		switch fl.Name {
		case "state", "log-file":
			// passed above, or handled by the service manager
		case "node-binaries":
			for _, d := range f.bins {
				abs, err := filepath.Abs(d)
				if err != nil {
					visitErr = err
					return
				}
				svcArgs = append(svcArgs, "--node-binaries", abs)
			}
		default:
			svcArgs = append(svcArgs, "--"+fl.Name+"="+fl.Value.String())
		}
	})
	if visitErr != nil {
		return visitErr
	}

	var offset int64
	if fi, err := os.Stat(logFile); err == nil {
		offset = fi.Size()
	}
	warnings, err := planesvc.Install(planesvc.Spec{Exe: exe, Args: svcArgs, Log: logFile})
	if err != nil {
		return err
	}
	st, _ := planesvc.Query()
	fmt.Fprintf(os.Stderr, "Service installed (%s) and started.\nLog: %s\n", st.Path, logFile)
	for _, w := range warnings {
		fmt.Fprintf(os.Stderr, "\nNote: %s\n", w)
	}
	fmt.Fprintln(os.Stderr)
	return waitReady(logFile, offset)
}

var (
	loginURL  = regexp.MustCompile(`https://login\.tailscale\.com/[^\s"\\]+`)
	readyLine = regexp.MustCompile(`msg="?plane ready`)
	uiLine    = regexp.MustCompile(`dashboard ready: open (\S+?)"?$`)
	// The error a failed 'serve' logs (--log-file) or prints (stderr).
	failLine   = regexp.MustCompile(`(?m)(level=ERROR .*|^fleet plane serve: .*)$`)
	errTimeout = errors.New("timed out")
)

// waitReady follows the log from offset until the plane is ready, printing
// the Tailscale login URL if it needs one. Interrupting it leaves the
// service running.
func waitReady(logFile string, offset int64) error {
	fmt.Fprintln(os.Stderr, "Waiting for the plane to join the tailnet (Ctrl-C to stop waiting; the service keeps running)...")
	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, os.Interrupt)
	defer signal.Stop(interrupt)

	deadline := time.Now().Add(90 * time.Second)
	shownURL := ""
	var buf strings.Builder
	for {
		if b, err := readFrom(logFile, offset); err == nil && len(b) > 0 {
			offset += int64(len(b))
			buf.Write(b)
		}
		lines := strings.Split(buf.String(), "\n")
		for _, line := range lines {
			if u := loginURL.FindString(line); u != "" && u != shownURL {
				shownURL = u
				deadline = time.Now().Add(10 * time.Minute)
				fmt.Fprintf(os.Stderr, "\nTo add the plane to your tailnet, open:\n\n  %s\n\n", u)
			}
		}
		for _, line := range lines {
			if readyLine.MatchString(line) {
				fmt.Fprintln(os.Stderr, "The plane is on the tailnet and ready.")
				for _, l := range lines {
					if m := uiLine.FindStringSubmatch(l); m != nil {
						fmt.Fprintf(os.Stderr, "Dashboard: %s\n", m[1])
					}
				}
				return nil
			}
		}
		if m := failLine.FindString(buf.String()); m != "" {
			return fmt.Errorf("the plane failed to start: %s\nThe service manager keeps retrying; see %s", strings.TrimSpace(m), logFile)
		}
		if time.Now().After(deadline) {
			fmt.Fprintf(os.Stderr, "The plane is not ready yet. Check 'fleet plane service status' or %s.\n", logFile)
			return errTimeout
		}
		select {
		case <-interrupt:
			fmt.Fprintln(os.Stderr, "\nStopped waiting; the service is still running.")
			return nil
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func readFrom(path string, offset int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size() < offset {
		offset = 0 // truncated or replaced
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(f, 1<<20))
}

// planeAnswers reports whether a plane is serving the admin socket in state.
func planeAnswers(state string) bool {
	c, err := net.DialTimeout("unix", plane.SocketPath(state), time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func serviceStatus(args []string) error {
	fs, state := flags("service status", "")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := planesvc.Query()
	if err != nil {
		return err
	}
	logFile := logPath(*state, "")
	if !st.Installed {
		fmt.Println("Service: not installed")
		if planeAnswers(*state) {
			fmt.Println("Plane:   running outside the service (in a terminal?)")
		}
		fmt.Println("\nInstall it with 'fleet plane service install'.")
		return nil
	}
	running := "stopped"
	if st.Running {
		running = "running"
	}
	if st.Detail != "" && st.Detail != "running" && st.Detail != "active" {
		running += " (" + st.Detail + ")"
	}
	fmt.Printf("Service: %s\n", running)
	fmt.Printf("Defined: %s\n", st.Path)
	answers := planeAnswers(*state)
	if answers {
		fmt.Println("Plane:   answering on its admin socket")
	} else {
		fmt.Println("Plane:   not answering yet")
	}
	fmt.Printf("Log:     %s\n", logFile)

	// The last start's login URL, if the plane is still waiting on it.
	if b, err := os.ReadFile(logFile); err == nil && !answers {
		last := string(b)
		if i := strings.LastIndex(last, "joining tailnet"); i >= 0 {
			last = last[i:]
		}
		if u := loginURL.FindString(last); u != "" && !readyLine.MatchString(last) {
			fmt.Printf("\nWaiting for a Tailscale login. Open:\n  %s\n", u)
		}
	}
	return nil
}
