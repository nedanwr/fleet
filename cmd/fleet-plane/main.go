// Command fleet-plane is the Fleet control plane: it joins the tailnet, serves
// the dashboard and MCP endpoint, and accepts node connections.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/nedanwr/fleet/internal/plane"
	"github.com/nedanwr/fleet/internal/version"
	"github.com/nedanwr/fleet/web"
)

const usage = `fleet-plane: the Fleet control plane

Usage:
  fleet-plane <command> [flags]

Commands:
  serve     Join the tailnet and accept node connections
  token     Issue a one-time join token for a new node
  nodes     List paired nodes and whether they are online
  revoke    Revoke a node's key and drop its connection
  version   Print build information
  help      Show this help

Run 'fleet-plane <command> -h' for a command's flags.
`

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	cmd, rest := args[0], args[1:]
	var err error
	switch cmd {
	case "serve":
		err = serve(rest)
	case "token":
		err = token(rest)
	case "nodes":
		err = nodes(rest)
	case "revoke":
		err = revoke(rest)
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
		fmt.Fprintf(os.Stderr, "fleet-plane: unknown command %q\n\n%s", cmd, usage)
		return 2
	}
	if err == flag.ErrHelp {
		return 0
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "fleet-plane %s: %v\n", cmd, err)
		return 1
	}
	return 0
}

func flags(name, args string) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: fleet-plane %s [flags] %s\n\nFlags:\n", name, args)
		fs.PrintDefaults()
	}
	state := fs.String("state", plane.DefaultStateDir(), "state `directory` (keys, database, admin socket)")
	return fs, state
}

func serve(args []string) error {
	fs, state := flags("serve", "")
	hostname := fs.String("hostname", "fleet", "machine name on the tailnet")
	https := fs.Bool("https", false, "also serve HTTPS on :443 (requires HTTPS certificates enabled in the tailnet)")
	verbose := fs.Bool("verbose", false, "debug logging, including tsnet")
	if err := fs.Parse(args); err != nil {
		return err
	}
	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return plane.Serve(ctx, plane.ServeOptions{
		StateDir: *state, Hostname: *hostname, HTTPS: *https, Verbose: *verbose, Logger: log,
	})
}

func admin(state string) (*plane.AdminClient, context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	return plane.NewAdminClient(plane.SocketPath(state)), ctx, cancel
}

func token(args []string) error {
	fs, state := flags("token", "")
	ttl := fs.Duration("ttl", plane.DefaultTokenTTL, "how long the token stays valid")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ac, ctx, cancel := admin(*state)
	defer cancel()
	res, err := ac.Token(ctx, *ttl)
	if err != nil {
		return err
	}
	fmt.Println(res.Token)
	fmt.Fprintf(os.Stderr, "\nSingle use, expires %s. On the new machine run:\n\n  %s\n\n",
		res.ExpiresAt.Local().Format("15:04 MST"), res.PairCommand)
	return nil
}

func nodes(args []string) error {
	fs, state := flags("nodes", "")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ac, ctx, cancel := admin(*state)
	defer cancel()
	list, err := ac.Nodes(ctx)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(list)
	}
	if len(list) == 0 {
		fmt.Fprintln(os.Stderr, "No nodes paired yet. Run 'fleet-plane token' to add one.")
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tHOSTNAME\tOS/ARCH\tSTATUS\tKEY")
	for _, n := range list {
		var prof struct{ OS, Arch string }
		json.Unmarshal(n.Profile, &prof) //nolint:errcheck
		status := "offline"
		switch {
		case n.Online:
			status = "online " + ago(n.Since)
		case !n.LastSeen.IsZero():
			status = "offline, seen " + ago(n.LastSeen) + " ago"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s/%s\t%s\t%s\n", n.ID, n.Hostname, prof.OS, prof.Arch, status, n.Fingerprint)
	}
	return tw.Flush()
}

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

func revoke(args []string) error {
	fs, state := flags("revoke", "<node-id>")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return fmt.Errorf("expected one node ID")
	}
	ac, ctx, cancel := admin(*state)
	defer cancel()
	if err := ac.Revoke(ctx, fs.Arg(0)); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Revoked %s. Its key is deleted and any live connection dropped.\n", fs.Arg(0))
	return nil
}
