// Command fleet-node runs on every machine in the fleet. It starts as a
// root/SYSTEM supervisor and spawns an unprivileged worker that holds the
// connection to the plane. Without root it can also run unsupervised, as the
// current user ('fleet node run'). Users type it as `fleet node`; see
// package fleetcmd.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/nedanwr/fleet/internal/fleetcmd"
	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/install"
	"github.com/nedanwr/fleet/internal/keys"
	"github.com/nedanwr/fleet/internal/node"
	"github.com/nedanwr/fleet/internal/release"
	"github.com/nedanwr/fleet/internal/runner"
	"github.com/nedanwr/fleet/internal/supervisor"
	"github.com/nedanwr/fleet/internal/version"
	"github.com/nedanwr/fleet/internal/worker"
)

const usage = `fleet node: the Fleet node

Usage:
  fleet node <command> [flags]

Commands:
  install     Install this machine as a node in one step (Tailscale, pairing, service)
  pair        Pair this machine with a plane using a join token
  service     Install or uninstall the supervisor as a system service
  supervise   Run the supervisor and its worker (what the service runs)
  config      Show or change the run identity and elevation setting
  elevate     Run a command as root/SYSTEM through the supervisor
  approvals   List, approve or deny elevated commands awaiting approval
  run         Connect to the plane directly, without a supervisor
  update      Update nodes through the plane (<node>... | --all), or install
              a node binary on this machine (--binary <file>, as an admin)
  rotate-key  Replace this node's key, signed by the old one
  status      Show this node's pairing, key and supervisor
  version     Print build information
  help        Show this help

Typical setup, as root or an elevated administrator (the dashboard's Add
machine page gives the full command, or installs over SSH for you):
  fleet node install --plane http://fleet.<tailnet>.ts.net --token <token>

Run 'fleet node <command> -h' for a command's flags.
`

func main() {
	os.Exit(fleetcmd.Main(fleetcmd.Node, os.Args[1:], run))
}

func run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	cmd, rest := args[0], args[1:]
	var err error
	switch cmd {
	case "install":
		err = installNode(rest)
	case "pair":
		err = pair(rest)
	case "run":
		err = runNode(rest)
	case "supervise":
		err = supervise(rest)
	case "worker":
		err = runWorker(rest)
	case runner.EnvDumpCommand: // run by wrapped commands; see package runner
		return runner.EnvDump(rest)
	case runner.StorageScanCommand: // run elevated by storage scans
		return runner.StorageScan(rest)
	case "service":
		err = service(rest)
	case "config":
		err = config(rest)
	case "elevate":
		var code int
		code, err = elevate(rest)
		if err == nil {
			return code
		}
	case "approvals":
		err = approvals(rest)
	case "update":
		err = updateNode(rest)
	case "rotate-key":
		err = rotateKey(rest)
	case "status":
		err = status(rest)
	case "version", "--version", "-v":
		fmt.Printf("fleet-node %s\n", version.Get())
		return 0
	case "help", "--help", "-h":
		fmt.Print(usage)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "fleet node: unknown command %q\n\n%s", cmd, usage)
		return 2
	}
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if errors.Is(err, errUsage) {
		return 2
	}
	var exit errExit
	if errors.As(err, &exit) {
		return int(exit)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "fleet node %s: %v\n", cmd, err)
		return 1
	}
	return 0
}

func flags(name string) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: fleet node %s [flags]\n\nFlags:\n", name)
		fs.PrintDefaults()
	}
	state := fs.String("state", node.DefaultDir(), "state `directory` (key and pairing record)")
	return fs, state
}

// secureState checks an elevated Windows command's state folder before it is
// used: any user can create the system one in ProgramData beforehand.
func secureState(dir string) error {
	if runtime.GOOS != "windows" || !node.Privileged() {
		return nil
	}
	if err := (node.State{Dir: dir}).Secure(); err != nil {
		return fmt.Errorf("securing %s: %w", dir, err)
	}
	return nil
}

func logger(verbose bool) *slog.Logger {
	level := slog.LevelInfo
	if verbose {
		level = slog.LevelDebug
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
}

func pair(args []string) error {
	fs, state := flags("pair")
	planeURL := fs.String("plane", "fleet", "plane address on the tailnet, e.g. fleet or https://fleet.<tailnet>.ts.net")
	tok := fs.String("token", "", "join token from 'fleet plane token' (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *tok == "" {
		fs.Usage()
		return errors.New("--token is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cfg, err := node.Pair(ctx, node.State{Dir: *state}, *planeURL, *tok, nil)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Paired as %s with plane %s (%s).\nRun 'fleet node run' to connect.\n",
		cfg.NodeID, cfg.PlaneID, cfg.PlaneURL)
	return nil
}

func runNode(args []string) error {
	fs, state := flags("run")
	verbose := fs.Bool("verbose", false, "debug logging")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log := logger(*verbose)
	// Unsupervised: agent work runs as the current user, and elevation is
	// unavailable.
	r := runner.New(runner.Options{Logger: log})
	me := ""
	if u, err := user.Current(); err == nil {
		me = u.Username
	}
	if err := secureState(*state); err != nil {
		return err
	}
	c := &node.Client{State: node.State{Dir: *state}, Logger: log, Handler: r.Handle,
		Profile: func() gateway.Profile {
			p := node.CollectProfile()
			r.Decorate(&p)
			p.RunAs = me
			return p
		}}
	return c.Run(ctx)
}

func rotateKey(args []string) error {
	fs, state := flags("rotate-key")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := secureState(*state); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	c := &node.Client{State: node.State{Dir: *state}, Logger: logger(false)}
	pub, err := c.RotateKey(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Key rotated; new key %s.\n", keys.Fingerprint(pub))
	return nil
}

func status(args []string) error {
	fs, state := flags("status")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st := node.State{Dir: *state}
	cfg, err := st.LoadConfig()
	if errors.Is(err, node.ErrNotPaired) && !node.Privileged() && *state == node.DefaultDir() {
		// The service keeps its pairing where only an administrator can look.
		if _, serr := os.Stat(node.SystemDir()); !errors.Is(serr, os.ErrNotExist) {
			return fmt.Errorf("no pairing found for this user; run this as an administrator (or root) to check for the service's pairing in %s", node.SystemDir())
		}
	}
	if err != nil {
		return err
	}
	key, err := st.LoadKey()
	if err != nil {
		return err
	}
	fmt.Printf("node:      %s\nplane:     %s (%s)\nkey:       %s\nstate:     %s\n",
		cfg.NodeID, cfg.PlaneURL, cfg.PlaneID, keys.Fingerprint(keys.Public(key)), *state)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sc, err := supervisor.Dial(ctx, supervisor.SocketFromEnv())
	if err != nil {
		fmt.Println("supervisor: not running")
		return nil
	}
	defer sc.Close()
	sup, err := sc.Status(ctx)
	if err != nil {
		return err
	}
	w := "not running"
	if sup.Worker.PID != 0 {
		w = fmt.Sprintf("%s (pid %d, up %s)", sup.Worker.User, sup.Worker.PID, time.Since(sup.Worker.Since).Round(time.Second))
	}
	fmt.Printf("run as:    %s\nworker:    %s\nelevation: %s\n", sup.RunAs, w, sup.Elevation)
	return nil
}

var errUsage = errors.New("usage")

// errExit is an exit code from a command that already said what went wrong.
type errExit int

func (e errExit) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

func socketFlag(fs *flag.FlagSet) *string {
	return fs.String("socket", supervisor.SocketFromEnv(), "supervisor IPC `address`")
}

func supervise(args []string) error {
	fs, state := flags("supervise")
	socket := socketFlag(fs)
	verbose := fs.Bool("verbose", false, "debug logging")
	if err := fs.Parse(args); err != nil {
		return err
	}
	log := logger(*verbose)
	var out io.Writer = os.Stderr
	// The service's log goes in the state folder, so check the folder first.
	if err := secureState(*state); err != nil {
		return err
	}
	if supervisor.IsService() {
		// The Windows service manager discards stderr.
		f, err := os.OpenFile(filepath.Join(*state, "fleet-node.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		out = f
		log = slog.New(slog.NewTextHandler(f, nil))
	}
	// The binary node.update replaces, and restarts from.
	exe, err := install.Self()
	if err != nil {
		return err
	}
	// Nodes installed by an earlier release get the fleet command's link and,
	// on Windows, their PATH entry on their first start after an update.
	if exe == install.SystemBinary() {
		if link, created, err := install.Link(exe); err != nil {
			log.Warn("not linking the fleet command", "err", err)
		} else if created {
			log.Info("linked the fleet command", "path", link)
		}
		if added, err := install.AddToPath(filepath.Dir(exe)); err != nil {
			log.Warn("not adding the fleet command to the PATH", "err", err)
		} else if added {
			log.Info("added the fleet command to the PATH", "dir", filepath.Dir(exe))
		}
	}
	s := &supervisor.Supervisor{State: node.State{Dir: *state}, Socket: *socket, Logger: log, Output: out, Exe: exe, Binary: exe}
	if handled, err := supervisor.RunAsService(s.Run); handled {
		// On ErrRestart the service manager's recovery actions start the
		// new binary.
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err = s.Run(ctx)
	stop()
	if errors.Is(err, supervisor.ErrRestart) {
		log.Info("restarting on the updated binary", "path", exe)
		return supervisor.Reexec(exe)
	}
	return err
}

func runWorker(args []string) error {
	fs := flag.NewFlagSet("worker", flag.ContinueOnError)
	socket := socketFlag(fs)
	verbose := fs.Bool("verbose", false, "debug logging")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return worker.Run(ctx, *socket, logger(*verbose).With("proc", "worker"))
}

func service(args []string) error {
	fs, state := flags("service")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: fleet node service install|uninstall [flags]\n\nFlags:\n")
		fs.PrintDefaults()
	}
	if len(args) == 0 || args[0] != "install" && args[0] != "uninstall" {
		fs.Usage()
		return errUsage
	}
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if !node.Privileged() {
		return errors.New("run this as root (an elevated administrator on Windows)")
	}
	if args[0] == "install" {
		if _, err := (node.State{Dir: *state}).LoadConfig(); err != nil {
			return err
		}
		exe, err := install.Self()
		if err != nil {
			return err
		}
		if err := supervisor.InstallService(exe, *state); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "Service %s installed and started. Check it with 'fleet node status'.\n", supervisor.ServiceName)
		return nil
	}
	if err := supervisor.UninstallService(); err != nil {
		return err
	}
	if err := install.RemoveFromPath(filepath.Dir(install.SystemBinary())); err != nil {
		return fmt.Errorf("service removed, but not its PATH entry: %w", err)
	}
	fmt.Fprintf(os.Stderr, "Service %s removed.\n", supervisor.ServiceName)
	return nil
}

func config(args []string) error {
	fs, state := flags("config")
	socket := socketFlag(fs)
	runAs := fs.String("run-as", "", "run agent work as `who`: fleet (a dedicated user, default), an existing user, or root")
	allowRoot := fs.Bool("allow-root", false, "confirm --run-as root (no privilege separation)")
	elevation := fs.String("elevation", "", "elevated commands: always, approve (each one) or off")
	lock := fs.Bool("lock", false, "pin the elevation setting so the plane's dashboard cannot change it")
	unlock := fs.Bool("unlock", false, "let the plane's dashboard change the elevation setting again")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *lock && *unlock {
		return errors.New("pass --lock or --unlock, not both")
	}
	if err := secureState(*state); err != nil {
		return err
	}
	set, err := supervisor.LoadSettings(*state)
	if err != nil {
		return err
	}
	if *runAs == "" && *elevation == "" && !*lock && !*unlock {
		locked := ""
		if set.ElevationLocked {
			locked = " (locked)"
		}
		fmt.Printf("run as:    %s\nelevation: %s%s\n", set.RunAs.Name(), set.Elevation, locked)
		return nil
	}
	if !node.Privileged() {
		return errors.New("changing settings needs root (an elevated administrator on Windows)")
	}
	if *elevation != "" || *lock || *unlock {
		if *elevation != "" {
			e, err := supervisor.ParseElevation(*elevation)
			if err != nil {
				return err
			}
			set.Elevation = e
		}
		if *lock || *unlock {
			set.ElevationLocked = *lock
		}
		if err := supervisor.SaveSettings(*state, set); err != nil {
			return err
		}
		switch {
		case *lock:
			fmt.Fprintf(os.Stderr, "Elevation set to %s and locked.\n", set.Elevation)
		case *unlock:
			fmt.Fprintf(os.Stderr, "Elevation set to %s; the dashboard may change it.\n", set.Elevation)
		default:
			fmt.Fprintf(os.Stderr, "Elevation set to %s.\n", set.Elevation)
		}
	}
	if *runAs != "" {
		r, err := supervisor.ParseRunAs(*runAs, *allowRoot)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		// A running supervisor validates the identity, saves it and
		// restarts the worker; otherwise just save it for the next start.
		if sc, err := supervisor.Dial(ctx, *socket); err == nil {
			defer sc.Close()
			if _, err := sc.SpawnWorker(ctx, supervisor.WorkerSpawn{AsUser: *runAs, AllowRoot: *allowRoot}); err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "Worker restarting as %s.\n", r.Name())
			return nil
		}
		set.RunAs = r
		if err := supervisor.SaveSettings(*state, set); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "Run identity set to %s; it applies when the supervisor starts.\n", r.Name())
	}
	return nil
}

func elevate(args []string) (int, error) {
	fs := flag.NewFlagSet("elevate", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: fleet node elevate [flags] -- command [args...]\n\n"+
			"Runs one command as root (SYSTEM on Windows) through the supervisor, subject to\n"+
			"the node's elevation setting. No password is asked for.\n\nFlags:\n")
		fs.PrintDefaults()
	}
	socket := socketFlag(fs)
	cwd := fs.String("cwd", "", "working `directory` (absolute)")
	timeout := fs.Duration("timeout", supervisor.DefaultElevateTimeout, "kill the command after this long")
	reason := fs.String("reason", "", "why, shown to whoever approves it")
	if err := fs.Parse(args); err != nil {
		return 0, err
	}
	if fs.NArg() == 0 {
		fs.Usage()
		return 0, errUsage
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	sc, err := supervisor.Dial(ctx, *socket)
	if err != nil {
		return 0, err
	}
	defer sc.Close()
	res, err := sc.Elevate(ctx, supervisor.ElevateExec{
		Argv: fs.Args(), Cwd: *cwd, Timeout: timeout.Milliseconds(), Reason: *reason,
	}, os.Stdout, os.Stderr)
	if err != nil {
		return 0, err
	}
	if res.TimedOut {
		fmt.Fprintf(os.Stderr, "fleet node elevate: timed out after %s\n", *timeout)
	}
	if res.ExitCode < 0 {
		return 128, nil
	}
	return res.ExitCode, nil
}

const nodeUpdateUsage = `Usage:
  fleet node update <node>... | --all     update nodes through the plane
  fleet node update --binary <file>       install a node binary on this machine

With node IDs or hostnames, or --all, the plane sends each node its node
binary and the node's supervisor installs it and restarts. Run it where the
plane runs: fleet-plane does it, talking to the running plane. The plane
itself updates with 'fleet plane update'.

With --binary, this machine's supervisor replaces its node binary with
<file> and restarts on it. The binary must be signed by the release key
built into this one: pass --release with the release directory holding its
manifest.json and manifest.json.sig, or --allow-unsigned. Run it as root
(an elevated administrator on Windows). A path given without --binary (one
with a slash, or naming a file here) works the same.

Flags for --binary:
`

func updateNode(args []string) error {
	// Node IDs, hostnames or --all: the plane binary does it.
	if fleetcmd.UpdatesNodes(args) {
		if code := fleetcmd.UpdateNodes(args); code != 0 {
			return errExit(code)
		}
		return nil
	}
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), nodeUpdateUsage)
		fs.PrintDefaults()
	}
	socket := socketFlag(fs)
	binFlag := fs.String("binary", "", "the node binary `file` to install on this machine")
	rel := fs.String("release", "", "release `directory` with manifest.json and manifest.json.sig (default: the binary's directory)")
	allowUnsigned := fs.Bool("allow-unsigned", false, "install a binary no release key signed")
	if err := fs.Parse(args); err != nil {
		return err
	}
	path := *binFlag
	switch {
	case path != "" && fs.NArg() == 0:
	case path == "" && fs.NArg() == 1:
		path = fs.Arg(0) // the form from before --binary
	default:
		fs.Usage()
		return errUsage
	}
	if !node.Privileged() {
		return errors.New("run this as root (an elevated administrator on Windows)")
	}
	bin, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	dir := *rel
	if dir == "" {
		dir = filepath.Dir(bin)
	}
	var req supervisor.NodeUpdate
	req.Path, req.AllowUnsigned = bin, *allowUnsigned
	manifest, err1 := os.ReadFile(filepath.Join(dir, release.ManifestName))
	sig, err2 := os.ReadFile(filepath.Join(dir, release.SigName))
	switch {
	case err1 == nil && err2 == nil:
		req.Request.Manifest, req.Request.ManifestSig = manifest, sig
	case *rel != "":
		return fmt.Errorf("no signed manifest in %s: %v", dir, errors.Join(err1, err2))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	sc, err := supervisor.Dial(ctx, *socket)
	if err != nil {
		return err
	}
	defer sc.Close()
	res, err := sc.Update(ctx, req)
	if err != nil {
		return err
	}
	to := res.To
	if to == "" {
		to = "the new binary"
	}
	fmt.Fprintf(os.Stderr, "Updated %s -> %s (%s); the supervisor is restarting.\n", res.From, to, res.Trust)
	return nil
}

func approvals(args []string) error {
	fs := flag.NewFlagSet("approvals", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: fleet node approvals [approve|deny <id>] [flags]\n\nFlags:\n")
		fs.PrintDefaults()
	}
	socket := socketFlag(fs)
	var action, id string
	if len(args) > 1 && (args[0] == "approve" || args[0] == "deny") {
		action, id, args = args[0], args[1], args[2:]
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 { // an unknown action, or one after the flags
		fs.Usage()
		return errUsage
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sc, err := supervisor.Dial(ctx, *socket)
	if err != nil {
		return err
	}
	defer sc.Close()
	if action != "" {
		if err := sc.Decide(ctx, id, action == "approve"); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "Request %s %s.\n", id, map[string]string{"approve": "approved", "deny": "denied"}[action])
		return nil
	}
	list, err := sc.Pending(ctx)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		fmt.Fprintln(os.Stderr, "No elevated commands are awaiting approval.")
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tWAITING\tFROM\tCOMMAND\tENV\tREASON")
	for _, p := range list {
		// %+q: the agent chose these strings, and a tab, newline or
		// terminal escape in one could hide another column.
		fmt.Fprintf(tw, "%s\t%s\t%s\t%+q\t%+q\t%+q\n", p.ID, time.Since(p.Requested).Round(time.Second), p.Peer,
			runner.DisplayCommand(p.Argv), strings.Join(p.EnvNames, ","), p.Reason)
	}
	return tw.Flush()
}
