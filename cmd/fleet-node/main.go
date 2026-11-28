// Command fleet-node runs on every machine in the fleet. It starts as a
// root/SYSTEM supervisor and spawns an unprivileged worker that holds the
// connection to the plane.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/nedanwr/fleet/internal/keys"
	"github.com/nedanwr/fleet/internal/node"
	"github.com/nedanwr/fleet/internal/version"
)

const usage = `fleet-node: the Fleet node

Usage:
  fleet-node <command> [flags]

Commands:
  pair        Pair this machine with a plane using a join token
  run         Connect to the plane and stay connected
  rotate-key  Replace this node's key, signed by the old one
  status      Show this node's pairing and key
  version     Print build information
  help        Show this help

Run 'fleet-node <command> -h' for a command's flags.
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
	case "pair":
		err = pair(rest)
	case "run":
		err = runNode(rest)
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
		fmt.Fprintf(os.Stderr, "fleet-node: unknown command %q\n\n%s", cmd, usage)
		return 2
	}
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "fleet-node %s: %v\n", cmd, err)
		return 1
	}
	return 0
}

func flags(name string) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: fleet-node %s [flags]\n\nFlags:\n", name)
		fs.PrintDefaults()
	}
	state := fs.String("state", node.DefaultDir(), "state `directory` (key and pairing record)")
	return fs, state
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
	tok := fs.String("token", "", "join token from 'fleet-plane token' (required)")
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
	fmt.Fprintf(os.Stderr, "Paired as %s with plane %s (%s).\nRun 'fleet-node run' to connect.\n",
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
	c := &node.Client{State: node.State{Dir: *state}, Logger: logger(*verbose)}
	return c.Run(ctx)
}

func rotateKey(args []string) error {
	fs, state := flags("rotate-key")
	if err := fs.Parse(args); err != nil {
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
	if err != nil {
		return err
	}
	key, err := st.LoadKey()
	if err != nil {
		return err
	}
	fmt.Printf("node:   %s\nplane:  %s (%s)\nkey:    %s\nstate:  %s\n",
		cfg.NodeID, cfg.PlaneURL, cfg.PlaneID, keys.Fingerprint(keys.Public(key)), *state)
	return nil
}
