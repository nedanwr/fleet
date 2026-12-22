package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/nedanwr/fleet/internal/install"
	"github.com/nedanwr/fleet/internal/plane"
	"github.com/nedanwr/fleet/internal/planesvc"
)

// planeSvc is the plane's service; install fills in what it runs.
var planeSvc = planesvc.Spec{Name: "fleet-plane", Description: "Fleet control plane"}

const serviceUsage = `Usage:
  fleet plane service install [serve flags]   run 'fleet plane serve' in the background, at login or boot
  fleet plane service uninstall               stop the service and remove it
  fleet plane service status [--state dir]    show whether it is running, and its log

'install' takes the same flags as 'serve' (run 'fleet plane serve -h') and
starts the service with them. Run it again to restart the service on the
current binary (after an upgrade, say): with no flags it keeps the ones it
was installed with, with flags it replaces them. --https is stored in the
state folder instead of passed on, like the dashboard's HTTPS switch, and
kept until either changes it. The service runs as you, like 'serve' would,
so the local node runs agent commands as you. Run as root, it installs a
system service that runs as root instead.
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
		if err := planesvc.Uninstall(planeSvc); err != nil {
			return err
		}
		os.Remove(recordPath()) //nolint:errcheck // may not exist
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

// serviceRecord is what 'service install' last installed, so running it
// again without flags keeps them, and 'status' finds the service's state
// directory and log. It lives in the default state directory whatever
// --state the service uses.
type serviceRecord struct {
	State string   `json:"state"`
	Log   string   `json:"log"`
	Args  []string `json:"args"`
}

func recordPath() string { return filepath.Join(plane.DefaultStateDir(), "service.json") }

func loadRecord() (serviceRecord, bool) {
	var r serviceRecord
	b, err := os.ReadFile(recordPath())
	if err != nil || json.Unmarshal(b, &r) != nil || r.State == "" || len(r.Args) == 0 {
		return serviceRecord{}, false
	}
	return r, true
}

func saveRecord(r serviceRecord) error {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(recordPath()), 0o700); err != nil {
		return err
	}
	return os.WriteFile(recordPath(), append(b, '\n'), 0o600)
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
	rec, err := installRecord(f)
	if err != nil {
		return err
	}
	state, logFile := rec.State, rec.Log
	if err := os.MkdirAll(state, 0o700); err != nil {
		return err
	}

	// A plane already serving this state directory in a terminal would keep
	// the service from starting.
	if st, _ := planesvc.Query(planeSvc); !st.Running && planeAnswers(state) {
		return fmt.Errorf("a plane is already running for %s (in a terminal?); stop it, then run this again", state)
	}

	exe, err := install.Self()
	if err != nil {
		return err
	}
	if tmp, err := filepath.EvalSymlinks(os.TempDir()); err == nil && strings.HasPrefix(exe, tmp+string(filepath.Separator)) {
		return fmt.Errorf("%s is a temporary build (go run?); install fleet-plane somewhere permanent first", exe)
	}

	// --https is stored rather than passed on, so a start by the service
	// manager cannot undo the dashboard switching HTTPS. This also moves it
	// out of a service installed by an earlier release.
	if rec.Args, err = moveHTTPS(state, rec.Args); err != nil {
		return err
	}

	var offset int64
	if fi, err := os.Stat(logFile); err == nil {
		offset = fi.Size()
	}
	s := planeSvc
	s.Exe, s.Args, s.Log = exe, rec.Args, logFile
	warnings, err := planesvc.Install(s)
	if err != nil {
		return err
	}
	if err := saveRecord(rec); err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not save the service's settings: %v\n", err)
	}
	st, _ := planesvc.Query(planeSvc)
	fmt.Fprintf(os.Stderr, "Service installed (%s) and started.\nLog: %s\n", st.Path, logFile)
	for _, w := range warnings {
		fmt.Fprintf(os.Stderr, "\nNote: %s\n", w)
	}
	fmt.Fprintln(os.Stderr)
	return waitReady(logFile, offset)
}

// moveHTTPS stores the --https flag in serve's args, if there is one, as
// the setting of the plane serving state, and returns the args without it.
func moveHTTPS(state string, args []string) ([]string, error) {
	rest, https := cutHTTPS(args)
	if https == "" {
		return rest, nil
	}
	return rest, plane.StoreHTTPS(state, https == "true")
}

// cutHTTPS removes the --https flag from serve's args, returning the rest
// and the flag's last value ("" if absent).
func cutHTTPS(args []string) (rest []string, https string) {
	rest = slices.DeleteFunc(slices.Clone(args), func(a string) bool {
		name, v, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if !strings.HasPrefix(a, "-") || name != "https" {
			return false
		}
		https = "true"
		if hasValue {
			https = v
		}
		return true
	})
	return rest, https
}

// installRecord works out what the service runs: the flags given, or, given
// none, the ones an installed service already has.
func installRecord(f *serveFlags) (serviceRecord, error) {
	if f.fs.NFlag() == 0 {
		if st, _ := planesvc.Query(planeSvc); st.Installed {
			if rec, ok := loadRecord(); ok {
				if len(rec.Args) > 3 {
					fmt.Fprintf(os.Stderr, "Keeping the flags the service was installed with: %s\n", strings.Join(rec.Args[3:], " "))
				}
				return rec, nil
			}
		}
	}
	state, err := filepath.Abs(*f.state)
	if err != nil {
		return serviceRecord{}, err
	}
	logFile, err := filepath.Abs(logPath(state, *f.logFile))
	if err != nil {
		return serviceRecord{}, err
	}
	rec := serviceRecord{State: state, Log: logFile, Args: []string{"serve", "--state", state}}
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
				rec.Args = append(rec.Args, "--node-binaries", abs)
			}
		default:
			rec.Args = append(rec.Args, "--"+fl.Name+"="+fl.Value.String())
		}
	})
	return rec, visitErr
}

var (
	loginURL  = regexp.MustCompile(`https://login\.tailscale\.com/[^\s"\\]+`)
	readyLine = regexp.MustCompile(`msg="?plane ready`)
	uiLine    = regexp.MustCompile(`dashboard ready: open (\S+?)"?$`)
	// The error a failed 'serve' logs (--log-file) or prints (stderr).
	failLine   = regexp.MustCompile(`(?m)(level=ERROR .*|^fleet plane serve: .*)$`)
	exitLine   = regexp.MustCompile(`(?m)^fleet plane serve: .*$`)
	errTimeout = errors.New("timed out")
)

// startMarker is the first line 'serve' logs.
const startMarker = "starting plane"

// waitReady follows the log from offset until the plane is ready, printing
// the Tailscale login URL if it needs one. Interrupting it leaves the
// service running.
func waitReady(logFile string, offset int64) error {
	fmt.Fprintln(os.Stderr, "Waiting for the plane to join the tailnet (Ctrl-C to stop waiting; the service keeps running)...")
	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, os.Interrupt)
	defer signal.Stop(interrupt)
	interactive := term.IsTerminal(int(os.Stdin.Fd()))

	deadline := time.Now().Add(90 * time.Second)
	shownURL := ""
	var buf strings.Builder
	for {
		if b, err := readFrom(logFile, offset); err == nil && len(b) > 0 {
			offset += int64(len(b))
			buf.Write(b)
		}
		// Only what the new process wrote: the one it replaced may have
		// logged its own shutdown after offset. A failure before the
		// marker (bad flags, an unopenable log) still counts: only the
		// new process prints those.
		all := buf.String()
		cur := ""
		if i := strings.Index(all, startMarker); i >= 0 {
			cur = all[i:]
		}
		lines := strings.Split(cur, "\n")
		for _, line := range lines {
			if u := loginURL.FindString(line); u != "" && u != shownURL {
				shownURL = u
				deadline = time.Now().Add(10 * time.Minute)
				fmt.Fprintf(os.Stderr, "\nTo add the plane to your tailnet, open:\n\n  %s\n\n", u)
				if !interactive {
					// Nobody here to approve it (an agent or a script):
					// hand the link over rather than block.
					fmt.Fprintln(os.Stderr, "Once it is approved, 'fleet plane service status' shows the plane answering.")
					return nil
				}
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
		m := failLine.FindString(cur)
		if m == "" {
			m = exitLine.FindString(all)
		}
		if m != "" {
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
	st, err := planesvc.Query(planeSvc)
	if err != nil {
		return err
	}
	logFile := logPath(*state, "")
	stateGiven := false
	fs.Visit(func(fl *flag.Flag) { stateGiven = stateGiven || fl.Name == "state" })
	if rec, ok := loadRecord(); ok && st.Installed && !stateGiven {
		*state, logFile = rec.State, rec.Log
	}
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

	// The last start's login URL, if a running plane is still waiting on it.
	if b, err := os.ReadFile(logFile); err == nil && st.Running && !answers {
		last := string(b)
		if i := strings.LastIndex(last, startMarker); i >= 0 {
			last = last[i:]
		}
		if u := loginURL.FindString(last); u != "" && !readyLine.MatchString(last) {
			fmt.Printf("\nWaiting for a Tailscale login. Open:\n  %s\n", u)
		}
	}
	return nil
}
