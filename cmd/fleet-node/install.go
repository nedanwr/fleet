package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/nedanwr/fleet/internal/install"
	"github.com/nedanwr/fleet/internal/node"
	"github.com/nedanwr/fleet/internal/supervisor"
)

// installNode puts this machine in the fleet in one step: Tailscale, the
// binary, pairing, the run identity and the service. It is what the install
// scripts and the plane's push install run, and it is safe to run again.
func installNode(args []string) error {
	fs, state := flags("install")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: fleet node install --plane <url> --token <token> [flags]\n\n"+
			"Installs this machine as a Fleet node: checks Tailscale (installing it and\n"+
			"bringing it up if needed), copies fleet-node to %s (linked as fleet),\n"+
			"pairs with the plane, asks which user agent commands run as, and registers\n"+
			"the service.\n"+
			"Run it as root (an elevated administrator on Windows). Running it again\n"+
			"upgrades the binary and keeps the pairing and settings.\n\nFlags:\n", install.SystemBinary())
		fs.PrintDefaults()
	}
	planeURL := fs.String("plane", "", "plane address on the tailnet, e.g. http://fleet.<tailnet>.ts.net")
	tok := fs.String("token", "", "join token from the dashboard or 'fleet plane token'")
	runAs := fs.String("run-as", "", "run agent work as `who`: fleet (a new dedicated user), an existing user, or root; asked if not given")
	allowRoot := fs.Bool("allow-root", false, "confirm --run-as root (no privilege separation)")
	elevation := fs.String("elevation", "", "elevated commands: always, approve (each one) or off (default always)")
	authKey := fs.String("tailscale-auth-key", os.Getenv("TS_AUTHKEY"), "log in to Tailscale with this auth `key` instead of a browser (or $TS_AUTHKEY)")
	skipTailscale := fs.Bool("skip-tailscale", false, "do not check or set up Tailscale")
	yes := fs.Bool("yes", false, "ask nothing; use the defaults for anything not given")
	force := fs.Bool("force", false, "pair again even if this machine is already paired")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		fs.Usage()
		return errUsage
	}
	if !node.Privileged() {
		if runtime.GOOS == "windows" {
			return errors.New("run this in an elevated (Run as administrator) PowerShell")
		}
		return errors.New("run this as root, e.g. with sudo")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	out := os.Stderr
	step := func(format string, args ...any) { fmt.Fprintf(out, "==> "+format+"\n", args...) }

	st := node.State{Dir: *state}
	if err := secureState(*state); err != nil {
		return err
	}
	cfg, err := st.LoadConfig()
	paired := err == nil
	if err != nil && !errors.Is(err, node.ErrNotPaired) {
		return err
	}
	if paired && *force {
		if err := st.Unpair(); err != nil {
			return err
		}
		paired = false
	}
	if !paired && (*planeURL == "" || *tok == "") {
		fs.Usage()
		return errors.New("--plane and --token are required to pair; get them from the dashboard's Add machine page")
	}
	if paired && *planeURL != "" {
		want, err := node.NormalizeURL(*planeURL)
		if err != nil {
			return err
		}
		if want != cfg.PlaneURL {
			return fmt.Errorf("already paired with %s; pass --force to pair with %s instead", cfg.PlaneURL, want)
		}
	}

	// The run-identity question comes first, so an unattended install
	// does not stop halfway to ask it.
	set, err := supervisor.LoadSettings(*state)
	if err != nil {
		return err
	}
	_, statErr := os.Stat(filepath.Join(*state, "settings.json"))
	haveSettings := statErr == nil
	switch {
	case *runAs != "":
		r, err := supervisor.ParseRunAs(*runAs, *allowRoot)
		if err != nil {
			return err
		}
		set.RunAs = r
	case haveSettings || *yes:
		// Keep the current identity (a reinstall) or the default.
	default:
		if in, tout, err := install.Terminal(); err == nil {
			choice, err := install.AskRunAs(in, tout, supervisor.RunAs{Kind: supervisor.KindRoot}.Name())
			in.Close()
			tout.Close()
			if err != nil {
				return err
			}
			r, err := supervisor.ParseRunAs(choice.RunAs, choice.AllowRoot)
			if err != nil {
				return err
			}
			set.RunAs = r
		}
	}
	if *elevation != "" {
		e, err := supervisor.ParseElevation(*elevation)
		if err != nil {
			return err
		}
		set.Elevation = e
	}

	if !*skipTailscale {
		step("Checking Tailscale")
		ts := &install.Tailscale{Out: out}
		tst, err := ts.Ensure(ctx, install.EnsureOptions{AuthKey: *authKey, Install: true})
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "    on tailnet %s as %s\n", tst.Tailnet, tst.DNSName)
	}

	exe, err := install.Self()
	if err != nil {
		return err
	}
	bin := install.SystemBinary()
	if changed, err := install.Binary(exe, bin); err != nil {
		return fmt.Errorf("installing %s: %w", bin, err)
	} else if changed {
		step("Installed %s", bin)
	}
	if link, created, err := install.Link(bin); err != nil {
		fmt.Fprintf(out, "    not linking the fleet command: %v; use %s directly\n", err, bin)
	} else if created {
		step("Linked %s, so 'fleet node' runs this node", link)
	}
	if added, err := install.AddToPath(filepath.Dir(bin)); err != nil {
		fmt.Fprintf(out, "    not adding %s to the PATH: %v\n", filepath.Dir(bin), err)
	} else if added {
		install.AnnouncePath()
		step("Added %s to the machine's PATH (new terminals pick it up)", filepath.Dir(bin))
	}

	if paired {
		step("Already paired as %s with %s", cfg.NodeID, cfg.PlaneURL)
	} else {
		step("Pairing with %s", *planeURL)
		pctx, cancel := context.WithTimeout(ctx, time.Minute)
		cfg, err = node.Pair(pctx, st, *planeURL, *tok, nil)
		cancel()
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "    paired as %s\n", cfg.NodeID)
	}

	if err := supervisor.SaveSettings(*state, set); err != nil {
		return err
	}
	step("Agent work runs as %s; elevation %s", set.RunAs.Name(), set.Elevation)
	if set.RunAs.Kind == supervisor.KindRoot {
		fmt.Fprintln(out, "    WARNING: agent commands run with full privileges on this machine.")
	}

	step("Registering the %s service", supervisor.ServiceName)
	if err := supervisor.InstallService(bin, *state); err != nil {
		return err
	}
	if w := waitForWorker(ctx, out); w != nil {
		step("Done. The worker runs as %s (pid %d); this machine is now online in the dashboard.", w.User, w.PID)
	} else {
		step("Done. The service is installed; check it with 'fleet node status'.")
	}
	return nil
}

// waitForWorker waits up to 30 seconds for the service's supervisor to start
// a worker, and returns it, or nil.
func waitForWorker(ctx context.Context, out io.Writer) *supervisor.WorkerInfo {
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		dctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		sc, err := supervisor.Dial(dctx, supervisor.DefaultSocket())
		if err == nil {
			st, err := sc.Status(dctx)
			sc.Close()
			if err == nil && st.Worker.PID != 0 {
				cancel()
				return &st.Worker
			}
		}
		cancel()
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Second):
		}
	}
	fmt.Fprintln(out, "    the worker has not started yet")
	return nil
}
