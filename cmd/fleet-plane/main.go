// Command fleet-plane is the Fleet control plane: it joins the tailnet, serves
// the dashboard and MCP endpoint, and accepts node connections. Users type it
// as `fleet plane`; see package fleetcmd.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"golang.org/x/term"

	"github.com/nedanwr/fleet/internal/fleetcmd"
	"github.com/nedanwr/fleet/internal/install"
	"github.com/nedanwr/fleet/internal/mcp"
	"github.com/nedanwr/fleet/internal/plane"
	"github.com/nedanwr/fleet/internal/runner"
	"github.com/nedanwr/fleet/internal/version"
	"github.com/nedanwr/fleet/web"
)

const usage = `fleet plane: the Fleet control plane

Usage:
  fleet plane <command> [flags]

Commands:
  serve      Join the tailnet and accept node connections
  service    Run 'serve' in the background at login or boot (install, uninstall, status)
  mcp        Serve MCP on stdin/stdout for a local agent (bridges to 'serve')
  token      Issue a one-time join token and print the install commands
  install    Install a node on a machine over SSH (push install)
  nodes      List paired nodes and whether they are online
  note       Set a node's FLEET.md, the note agents read before acting
  tag        Set a node's tags
  elevation  Set a node's elevation setting (always, approve or off)
  audit      Show the audit log of agent tool calls
  mcp-token  Create, list or revoke tokens for the tailnet MCP endpoint
  secret     Set, list or remove secrets in the vault
  dashboard  Allow, list or revoke tailnet devices that may open the dashboard (needs HTTPS)
  update     Update the plane itself to the newest release (nodes: 'fleet node update')
  revoke     Revoke a node's key and drop its connection
  version    Print build information
  help       Show this help

The dashboard runs at http://localhost:7700 while 'serve' is running.

Connect a local agent:
  claude mcp add --scope user fleet -- fleet plane mcp
  codex mcp add fleet -- fleet plane mcp

Run 'fleet plane <command> -h' for a command's flags.
`

func main() {
	// Resolved now: an update by another process could replace the binary
	// this one is a hard link to before a command asks.
	install.Self() //nolint:errcheck // commands report it
	os.Exit(fleetcmd.Main(fleetcmd.Plane, os.Args[1:], run))
}

func run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	cmd, rest := args[0], args[1:]
	var err error
	switch cmd {
	case runner.EnvDumpCommand: // run by the local node's shell sessions
		return runner.EnvDump(rest)
	case runner.StorageScanCommand: // run by the local node's storage scans
		return runner.StorageScan(rest)
	case "install":
		err = pushInstall(rest)
	case "elevation":
		err = elevation(rest)
	case "serve":
		err = serve(rest)
	case "service":
		err = service(rest)
	case "token":
		err = token(rest)
	case "nodes":
		err = nodes(rest)
	case "revoke":
		err = revoke(rest)
	case "update":
		err = updatePlane(rest)
	case fleetcmd.NodeUpdateCommand: // 'fleet node update <node>...'; see package fleetcmd
		err = updateNodes(rest)
	case "mcp":
		err = mcpStdio(rest)
	case "note":
		err = note(rest)
	case "tag":
		err = tag(rest)
	case "audit":
		err = audit(rest)
	case "mcp-token":
		err = mcpToken(rest)
	case "secret", "secrets":
		err = secret(rest)
	case "dashboard":
		err = dashboard(rest)
	case "version", "--version", "-v":
		ui := "none"
		if web.Built() {
			ui = "embedded"
		}
		fmt.Printf("fleet-plane %s, ui %s\n", version.Get(), ui)
		return 0
	case "help", "--help", "-h":
		fmt.Print(usage)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "fleet plane: unknown command %q\n\n%s", cmd, usage)
		return 2
	}
	if err == flag.ErrHelp {
		return 0
	}
	if err != nil {
		name := "fleet plane " + cmd
		if cmd == fleetcmd.NodeUpdateCommand {
			name = "fleet node update"
		}
		fmt.Fprintf(os.Stderr, "%s: %v\n", name, err)
		return 1
	}
	return 0
}

func flags(name, args string) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: fleet plane %s [flags] %s\n\nFlags:\n", name, args)
		fs.PrintDefaults()
	}
	state := fs.String("state", plane.DefaultStateDir(), "state `directory` (keys, database, admin socket)")
	return fs, state
}

// serveFlags are the flags of 'serve', which 'service install' takes too
// and passes on to the service.
type serveFlags struct {
	fs          *flag.FlagSet
	state       *string
	hostname    *string
	https       *bool
	verbose     *bool
	outputLimit *int
	retention   *time.Duration
	ui          *string
	localNode   *bool
	logFile     *string
	bins        stringList
	nodeRelease *string
}

func newServeFlags(name, args string) *serveFlags {
	fs, state := flags(name, args)
	f := &serveFlags{fs: fs, state: state}
	f.hostname = fs.String("hostname", "fleet", "machine name on the tailnet")
	f.https = fs.Bool("https", false, "also serve HTTPS on :443 (requires HTTPS certificates enabled in the tailnet); stored, so later starts without the flag keep it; the dashboard's Plane page switches it too")
	f.verbose = fs.Bool("verbose", false, "debug logging, including tsnet")
	f.outputLimit = fs.Int("output-limit", plane.DefaultOutputLimit, "trim tool output streams larger than this many `bytes` to head and tail")
	f.retention = fs.Duration("output-retention", plane.DefaultOutputRetention, "keep full output of trimmed results this long")
	f.ui = fs.String("ui", plane.DefaultUIAddr, "loopback `address` for the dashboard; empty to disable")
	f.localNode = fs.Bool("local-node", true, "run a node for this machine inside the plane")
	f.logFile = fs.String("log-file", "", "append logs to this `file` instead of stderr")
	fs.Var(&f.bins, "node-binaries", "`directory` of fleet-node binaries for installers and node updates (fleet-node_<os>_<arch>), used before any release; repeatable")
	f.nodeRelease = fs.String("node-release", plane.NodeReleaseLatest, "node `release` to hand out: latest (the newest that works with this plane), own (this plane's release), or a version such as v0.2.1")
	return f
}

func (f *serveFlags) parse(args []string) error {
	if err := f.fs.Parse(args); err != nil {
		return err
	}
	if *f.outputLimit < 1024 {
		return fmt.Errorf("--output-limit must be at least 1024")
	}
	if err := plane.CheckNodeRelease(*f.nodeRelease); err != nil {
		return err
	}
	return nil
}

func serve(args []string) error {
	f := newServeFlags("serve", "")
	if err := f.parse(args); err != nil {
		return err
	}
	if f.fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", f.fs.Arg(0))
	}
	level := slog.LevelInfo
	if *f.verbose {
		level = slog.LevelDebug
	}
	var out io.Writer = os.Stderr
	if *f.logFile != "" {
		lf, err := os.OpenFile(*f.logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
		defer lf.Close()
		out = lf
	}
	log := slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: level}))
	// Marks where this process's log begins, for 'service install' to
	// follow: logged before anything that can fail.
	log.Info(startMarker, "pid", os.Getpid())
	// The binary to restart on after the dashboard updates the plane,
	// resolved now: on Windows the update moves the running file aside.
	exe, err := install.Self()
	if err != nil {
		log.Warn("updating the plane from the dashboard is off: cannot find its binary", "err", err)
		exe = ""
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	o := plane.ServeOptions{
		StateDir: *f.state, Hostname: *f.hostname, Verbose: *f.verbose, Logger: log,
		OutputLimit: *f.outputLimit, OutputRetention: *f.retention,
		UIAddr: *f.ui, LocalNode: *f.localNode, NodeBinaries: f.bins, NodeRelease: *f.nodeRelease, Executable: exe,
	}
	f.fs.Visit(func(fl *flag.Flag) {
		if fl.Name == "https" {
			o.HTTPS = f.https
		}
	})
	if web.Built() {
		o.UI = web.Dist()
	}
	err = plane.Serve(ctx, o)
	if errors.Is(err, plane.ErrRestart) && ctx.Err() == nil {
		log.Info("restarting", "path", exe)
		stop()
		return restartSelf(exe)
	}
	if err != nil && ctx.Err() != nil {
		// Stopped by a signal (Ctrl-C, or the service manager) while
		// starting up: a normal stop, not a failure.
		return nil
	}
	if err != nil && *f.logFile != "" {
		log.Error("plane stopped", "err", err)
	}
	return err
}

// adminCmd parses args and, if between min and max arguments remain (max < 0
// for no limit), returns a client for the plane's admin socket. Otherwise it
// prints the usage and returns want as the error.
func adminCmd(fs *flag.FlagSet, state *string, args []string, min, max int, want string) (*plane.AdminClient, context.Context, context.CancelFunc, error) {
	if err := fs.Parse(args); err != nil {
		return nil, nil, nil, err
	}
	if n := fs.NArg(); n < min || max >= 0 && n > max {
		fs.Usage()
		return nil, nil, nil, errors.New(want)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	return plane.NewAdminClient(plane.SocketPath(*state)), ctx, cancel, nil
}

func table(header string) *tabwriter.Writer {
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, header)
	return tw
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func token(args []string) error {
	fs, state := flags("token", "")
	ttl := fs.Duration("ttl", plane.DefaultTokenTTL, "how long the token stays valid")
	ac, ctx, cancel, err := adminCmd(fs, state, args, 0, -1, "")
	if err != nil {
		return err
	}
	defer cancel()
	res, err := ac.Token(ctx, *ttl)
	if err != nil {
		return err
	}
	fmt.Println(res.Token)
	if res.Install != nil {
		fmt.Fprintf(os.Stderr, "\nSingle use, expires %s. On the new machine run, on Linux or macOS:\n\n  %s\n\n"+
			"or on Windows, in an elevated PowerShell:\n\n  %s\n\n",
			res.ExpiresAt.Local().Format("15:04 MST"), res.Install.Shell, res.Install.PowerShell)
	}
	return nil
}

func nodes(args []string) error {
	fs, state := flags("nodes", "")
	asJSON := fs.Bool("json", false, "print JSON")
	ac, ctx, cancel, err := adminCmd(fs, state, args, 0, -1, "")
	if err != nil {
		return err
	}
	defer cancel()
	list, err := ac.Nodes(ctx)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(list)
	}
	if len(list) == 0 {
		fmt.Fprintln(os.Stderr, "No nodes paired yet. Run 'fleet plane token' to add one.")
		return nil
	}
	tw := table("ID\tHOSTNAME\tOS/ARCH\tSTATUS\tVERSION\tKEY")
	for _, n := range list {
		var prof struct{ OS, Arch, Software string }
		json.Unmarshal(n.Profile, &prof) //nolint:errcheck
		status := "offline"
		switch {
		case n.Online:
			status = "online " + plane.Ago(time.Since(n.Since))
		case !n.LastSeen.IsZero():
			status = "offline, seen " + plane.Ago(time.Since(n.LastSeen)) + " ago"
		}
		sw := prof.Software
		switch {
		case n.UpdateAvailable:
			sw += " (update to " + n.UpdateTarget + ")"
		case n.NewerThanPlane:
			sw += " (newer than the plane)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s/%s\t%s\t%s\t%s\n", n.ID, n.Hostname, prof.OS, prof.Arch, status, sw, n.Fingerprint)
	}
	return tw.Flush()
}

func revoke(args []string) error {
	fs, state := flags("revoke", "<node-id>")
	ac, ctx, cancel, err := adminCmd(fs, state, args, 1, 1, "expected one node ID")
	if err != nil {
		return err
	}
	defer cancel()
	if err := ac.Revoke(ctx, fs.Arg(0)); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Revoked %s. Its key is deleted and any live connection dropped.\n", fs.Arg(0))
	return nil
}

func mcpStdio(args []string) error {
	fs, state := flags("mcp", "")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: fleet plane mcp [flags]\n\n"+
			"Serves the Model Context Protocol on stdin and stdout, forwarding to the\n"+
			"running 'fleet plane serve' over its admin socket. Agents start it themselves:\n\n"+
			"  claude mcp add --scope user fleet -- fleet plane mcp\n"+
			"  codex mcp add fleet -- fleet plane mcp\n\nFlags:\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return mcp.Relay(ctx, os.Stdin, os.Stdout, plane.MCPBridge(plane.SocketPath(*state)))
}

func note(args []string) error {
	fs, state := flags("note", "<node>")
	file := fs.String("file", "", "read the note from this `file` (- for stdin)")
	set := fs.String("set", "", "the note `text`")
	clear := fs.Bool("clear", false, "remove the note")
	ac, ctx, cancel, err := adminCmd(fs, state, args, 1, 1, "expected one node")
	if err != nil {
		return err
	}
	defer cancel()
	var text string
	switch {
	case *clear:
	case *set != "":
		text = *set
	case *file == "-":
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		text = string(b)
	case *file != "":
		b, err := os.ReadFile(*file)
		if err != nil {
			return err
		}
		text = string(b)
	default:
		list, err := ac.Nodes(ctx)
		if err != nil {
			return err
		}
		for _, n := range list {
			if n.ID == fs.Arg(0) || strings.EqualFold(n.Hostname, fs.Arg(0)) {
				if n.Note == "" {
					fmt.Fprintf(os.Stderr, "%s has no FLEET.md. Set one with --set, --file or --clear.\n", n.Hostname)
				}
				fmt.Print(n.Note)
				return nil
			}
		}
		return fmt.Errorf("no node %q", fs.Arg(0))
	}
	if err := ac.SetNote(ctx, fs.Arg(0), text); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "FLEET.md for %s updated.\n", fs.Arg(0))
	return nil
}

func elevation(args []string) error {
	fs, state := flags("elevation", "<node> always|approve|off")
	ac, ctx, cancel, err := adminCmd(fs, state, args, 2, 2, "expected a node and a setting")
	if err != nil {
		return err
	}
	defer cancel()
	res, err := ac.SetElevation(ctx, fs.Arg(0), fs.Arg(1))
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Elevation on %s is now %s.\n", fs.Arg(0), res.Elevation)
	return nil
}

func pushInstall(args []string) error {
	fs, state := flags("install", "<ssh-destination>")
	runAs := fs.String("run-as", "", "run agent work as `who`: fleet (default), an existing user, or root")
	allowRoot := fs.Bool("allow-root", false, "confirm --run-as root")
	elev := fs.String("elevation", "", "elevated commands: always, approve or off")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: fleet plane install [flags] <ssh-destination>\n\n"+
			"Installs a node on a machine over SSH, using your ssh config and agent: detects\n"+
			"its OS and architecture, copies fleet-node there and runs 'fleet node install'.\n"+
			"The SSH user must be root, have passwordless sudo, or be a Windows administrator.\n\nFlags:\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return fmt.Errorf("expected one SSH destination")
	}
	ac := plane.NewAdminClient(plane.SocketPath(*state))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	job, err := ac.StartInstall(ctx, plane.InstallRequest{Target: fs.Arg(0), RunAs: *runAs, AllowRoot: *allowRoot, Elevation: *elev})
	if err != nil {
		return err
	}
	shown := 0
	for {
		if len(job.Log) > shown {
			fmt.Fprint(os.Stderr, job.Log[shown:])
			shown = len(job.Log)
		}
		switch job.State {
		case plane.InstallDone:
			fmt.Fprintf(os.Stderr, "\n%s is online as node %s.\n", fs.Arg(0), job.NodeID)
			return nil
		case plane.InstallFailed:
			return errors.New(job.Error)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
		if job, err = ac.Install(ctx, job.ID); err != nil {
			return err
		}
	}
}

func tag(args []string) error {
	fs, state := flags("tag", "<node> [tag...]")
	ac, ctx, cancel, err := adminCmd(fs, state, args, 1, -1, "expected a node")
	if err != nil {
		return err
	}
	defer cancel()
	tags, err := ac.SetTags(ctx, fs.Arg(0), fs.Args()[1:])
	if err != nil {
		return err
	}
	if len(tags) == 0 {
		fmt.Fprintf(os.Stderr, "Tags cleared on %s.\n", fs.Arg(0))
	} else {
		fmt.Fprintf(os.Stderr, "Tags on %s: %s\n", fs.Arg(0), strings.Join(tags, ", "))
	}
	return nil
}

func audit(args []string) error {
	fs, state := flags("audit", "")
	node := fs.String("node", "", "only this `node` (hostname or ID)")
	limit := fs.Int("n", 50, "show this many entries")
	asJSON := fs.Bool("json", false, "print JSON")
	ac, ctx, cancel, err := adminCmd(fs, state, args, 0, -1, "")
	if err != nil {
		return err
	}
	defer cancel()
	list, err := ac.Audit(ctx, *node, *limit)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(list)
	}
	if len(list) == 0 {
		fmt.Fprintln(os.Stderr, "No tool calls recorded yet.")
		return nil
	}
	tw := table("TIME\tVIA\tTOOL\tNODE\tAS\tEXIT\tDURATION\tCOMMAND")
	for i := len(list) - 1; i >= 0; i-- {
		e := list[i]
		exit := "-"
		if e.ExitCode != nil {
			exit = fmt.Sprint(*e.ExitCode)
		}
		if e.Error != "" {
			exit = "error"
		}
		as := e.Identity
		if e.Elevated {
			as += " (elevated)"
		}
		cmd, _, more := strings.Cut(e.Command, "\n")
		if more {
			cmd += " …"
		}
		if len(cmd) > 80 {
			cmd = cmd[:80] + "…"
		}
		if e.Error != "" {
			cmd += "  [" + e.Error + "]"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", e.At.Local().Format("01-02 15:04:05"), e.Via,
			strings.TrimPrefix(e.Tool, "fleet."), e.Hostname, as, exit, time.Duration(e.Duration)*time.Millisecond, cmd)
	}
	return tw.Flush()
}

func mcpToken(args []string) error {
	fs, state := flags("mcp-token", "create <name> | list | revoke <id>")
	if len(args) == 0 {
		fs.Usage()
		return fmt.Errorf("expected create, list or revoke")
	}
	action := args[0]
	ac, ctx, cancel, err := adminCmd(fs, state, args[1:], 0, -1, "")
	if err != nil {
		return err
	}
	defer cancel()
	switch action {
	case "create":
		if fs.NArg() != 1 {
			return fmt.Errorf("usage: fleet plane mcp-token create <name>")
		}
		res, err := ac.CreateMCPToken(ctx, fs.Arg(0))
		if err != nil {
			return err
		}
		fmt.Println(res.Token)
		fmt.Fprintf(os.Stderr, "\nToken %s (%s). It is shown only once. A remote agent on the tailnet connects\n"+
			"to %s with the header:\n\n  Authorization: Bearer %s\n\n", res.ID, res.Name, res.URL, res.Token)
		return nil
	case "list":
		list, err := ac.MCPTokens(ctx)
		if err != nil {
			return err
		}
		if len(list) == 0 {
			fmt.Fprintln(os.Stderr, "No MCP tokens. Local agents need none ('fleet plane mcp').")
			return nil
		}
		tw := table("ID\tNAME\tCREATED\tLAST USED")
		for _, t := range list {
			used := "never"
			if !t.LastUsed.IsZero() {
				used = plane.Ago(time.Since(t.LastUsed)) + " ago"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", t.ID, t.Name, t.Created.Local().Format("2006-01-02"), used)
		}
		return tw.Flush()
	case "revoke":
		if fs.NArg() != 1 {
			return fmt.Errorf("usage: fleet plane mcp-token revoke <id>")
		}
		if err := ac.RevokeMCPToken(ctx, fs.Arg(0)); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "Token %s revoked.\n", fs.Arg(0))
		return nil
	}
	return fmt.Errorf("unknown action %q; use create, list or revoke", action)
}

func dashboard(args []string) error {
	fs, state := flags("dashboard", "")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage:\n"+
			"  fleet plane dashboard allow [flags] <tailscale-id>\n"+
			"  fleet plane dashboard list [flags]\n"+
			"  fleet plane dashboard revoke [flags] <tailscale-id>\n\n"+
			"A tailnet device opens the dashboard at the plane's https:// name (serve\n"+
			"--https, or the dashboard's Plane page) once allowed; the page it is refused\n"+
			"shows its Tailscale ID. An allowed device controls every machine in the\n"+
			"fleet, and so does anything whose traffic leaves through it, such as virtual\n"+
			"machines and containers on it. The plane's own machine is never allowed: open\n"+
			"http://localhost:7700 there.\n\nFlags:\n")
		fs.PrintDefaults()
	}
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		if err := fs.Parse(args); err != nil { // -h, --help
			return err
		}
		fs.Usage()
		return fmt.Errorf("expected allow, list or revoke")
	}
	action := args[0]
	n, ok := map[string]int{"allow": 1, "list": 0, "revoke": 1}[action]
	if !ok {
		fs.Usage()
		return fmt.Errorf("unknown action %q; use allow, list or revoke", action)
	}
	ac, ctx, cancel, err := adminCmd(fs, state, args[1:], n, n, "wrong number of arguments")
	if err != nil {
		return err
	}
	defer cancel()
	switch action {
	case "allow":
		d, err := ac.AllowDashboard(ctx, fs.Arg(0))
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "%+q (%s) may now open the dashboard while it is %+q and not a node.\n", d.Name, d.TailscaleID, d.Login)
		return nil
	case "revoke":
		if err := ac.DisallowDashboard(ctx, fs.Arg(0)); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "%s may no longer open the dashboard.\n", fs.Arg(0))
		return nil
	}
	list, err := ac.DashboardDevices(ctx)
	if err != nil {
		return err
	}
	tw := table("TAILSCALE ID\tNAME\tLOGIN\tALLOWED")
	for _, d := range list {
		// %+q: the device's owner chose these.
		fmt.Fprintf(tw, "%s\t%+q\t%+q\t%s\n", d.TailscaleID, d.Name, d.Login, d.AllowedAt.Local().Format("2006-01-02"))
	}
	return tw.Flush()
}

// stringList is a repeatable string flag.
type stringList []string

func (l *stringList) String() string     { return strings.Join(*l, ",") }
func (l *stringList) Set(v string) error { *l = append(*l, v); return nil }

func secret(args []string) error {
	fs, state := flags("secret", "set <name> | list | rm <name>")
	var nodes, tags stringList
	fs.Var(&nodes, "node", "set: a `node` (hostname or ID) that may use the secret; repeatable")
	fs.Var(&tags, "tag", "set: nodes with this `tag` may use the secret; repeatable")
	all := fs.Bool("all", false, "set: every node may use the secret")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage:\n"+
			"  fleet plane secret set <name> (--node <node> | --tag <tag> | --all)...  # value read from stdin\n"+
			"  fleet plane secret list\n"+
			"  fleet plane secret rm <name>\n\n"+
			"Agents see only names, and pass them in a command's environment as\n"+
			"secret://<name>; the value is filled in on the node and redacted from output.\n\nFlags:\n")
		fs.PrintDefaults()
	}
	if len(args) == 0 {
		fs.Usage()
		return fmt.Errorf("expected set, list or rm")
	}
	if strings.HasPrefix(args[0], "-") {
		return fs.Parse(args) // -h, --help
	}
	action, rest := args[0], args[1:]
	var name string
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		name, rest = rest[0], rest[1:]
	}
	ac, ctx, cancel, err := adminCmd(fs, state, rest, 0, -1, "")
	if err != nil {
		return err
	}
	defer cancel()
	if name == "" && fs.NArg() > 0 {
		name = fs.Arg(0)
	}
	switch action {
	case "set":
		if name == "" {
			return fmt.Errorf("usage: fleet plane secret set <name> --node <node>")
		}
		scope := append([]string{}, nodes...)
		for _, t := range tags {
			scope = append(scope, "tag:"+t)
		}
		if *all {
			scope = append(scope, "*")
		}
		if len(scope) == 0 {
			return fmt.Errorf("say which nodes may use %s: --node, --tag or --all", name)
		}
		value, err := readSecret(name)
		if err != nil {
			return err
		}
		if err := ac.SetSecret(ctx, name, value, scope); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "Secret %s stored. Agents pass it as env {\"VAR\": \"secret://%s\"}.\n", name, name)
		return nil
	case "list", "ls":
		list, err := ac.Secrets(ctx)
		if err != nil {
			return err
		}
		if len(list) == 0 {
			fmt.Fprintln(os.Stderr, "No secrets. Add one with 'fleet plane secret set <name> --node <node>'.")
			return nil
		}
		tw := table("NAME\tNODES\tUPDATED")
		for _, s := range list {
			updated := s.Updated
			if t, err := time.Parse(time.RFC3339, s.Updated); err == nil {
				updated = t.Local().Format("2006-01-02 15:04")
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\n", s.Name, strings.Join(s.Scope, ", "), updated)
		}
		return tw.Flush()
	case "rm", "delete":
		if name == "" {
			return fmt.Errorf("usage: fleet plane secret rm <name>")
		}
		if err := ac.DeleteSecret(ctx, name); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "Secret %s removed.\n", name)
		return nil
	}
	return fmt.Errorf("unknown action %q; use set, list or rm", action)
}

// readSecret reads a secret value from stdin: typed without echo on a
// terminal, or piped (one trailing newline is dropped). It is never taken
// from the command line, where it would land in shell history.
func readSecret(name string) (string, error) {
	if term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprintf(os.Stderr, "Value for %s: ", name)
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
	b, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	if err != nil {
		return "", err
	}
	s := strings.TrimSuffix(string(b), "\n")
	return strings.TrimSuffix(s, "\r"), nil
}
