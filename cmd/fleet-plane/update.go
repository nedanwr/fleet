package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/nedanwr/fleet/internal/fleetcmd"
	"github.com/nedanwr/fleet/internal/install"
	"github.com/nedanwr/fleet/internal/plane"
	"github.com/nedanwr/fleet/internal/planesvc"
	"github.com/nedanwr/fleet/internal/release"
	"github.com/nedanwr/fleet/internal/release/fetch"
	"github.com/nedanwr/fleet/internal/selfupdate"
	"github.com/nedanwr/fleet/internal/version"
)

const updateUsage = `Usage: fleet plane update [flags]

Updates the plane itself: downloads the newest release's fleet-plane (or
--version's) for this machine, checks it against the release's signed
manifest as nodes check theirs, makes sure it runs, replaces the binary
the plane runs, and restarts the plane on it: the running plane (in the
background service or a terminal) restarts in place, keeping its flags.
A fleet-node next to fleet-plane is updated to the same release, if it
has one. Releases without a fleet-plane for this machine (node-only
releases) are not plane updates.

  fleet plane update                      the newest release
  fleet plane update --version v0.2.0     a given release
  fleet plane update --check              only say whether one is out
  fleet plane update --binary ./fleet-plane --allow-unsigned
                                          a local build, e.g. from 'make build'

To update nodes, use 'fleet node update <node>... | --all'.

Flags:
`

// errNodesNotPlane points 'fleet plane update <node>' at its new home.
var errNodesNotPlane = errors.New("'fleet plane update' updates the plane itself; to update nodes, run 'fleet node update <node>... | --all'")

func updatePlane(args []string) error {
	for _, a := range args {
		if a == "--all" || a == "-all" || strings.HasPrefix(a, "--all=") {
			return errNodesNotPlane
		}
	}
	fs, state := flags("update", "")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), updateUsage)
		fs.PrintDefaults()
	}
	want := fs.String("version", "", "install this release `version` (vX.Y.Z) instead of the newest")
	bin := fs.String("binary", "", "install this local fleet-plane `file` instead of downloading a release")
	rel := fs.String("release", "", "release `directory` with manifest.json and manifest.json.sig for --binary (default: the binary's directory)")
	allowUnsigned := fs.Bool("allow-unsigned", false, "install a binary whose release signature cannot be checked (a local build, or any release when this plane is a development build)")
	allowDowngrade := fs.Bool("allow-downgrade", false, "install a release older than the running one")
	check := fs.Bool("check", false, "only report whether a newer release is out")
	noRestart := fs.Bool("no-restart", false, "replace the binary but leave the running plane alone")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return errNodesNotPlane
	}
	if *bin != "" && *want != "" {
		return errors.New("pass --binary or --version, not both")
	}
	if *rel != "" && *bin == "" {
		return errors.New("--release goes with --binary")
	}

	ac := plane.NewAdminClient(plane.SocketPath(*state))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	// Replace the binary the running plane runs, if one answers; otherwise
	// this one.
	pctx, pcancel := context.WithTimeout(ctx, 5*time.Second)
	info, err := ac.Plane(pctx)
	pcancel()
	running := err == nil
	target, runningVersion := info.Executable, info.Version
	if !running || target == "" {
		if target, err = install.Self(); err != nil {
			return err
		}
		runningVersion = version.Version
	}
	// What is installed decides what to replace and what is a downgrade:
	// the binary may have been replaced since the plane started.
	current, perr := selfupdate.Installed(ctx, target, runningVersion)
	if perr != nil {
		fmt.Fprintf(os.Stderr, "Note: %v; an update replaces it.\n", perr)
	}

	if *check {
		latest, err := fetch.LatestPlane(ctx, current)
		if err != nil {
			return fmt.Errorf("looking up the newest release: %w", err)
		}
		if c, ok := release.Compare(latest, current); (ok && c > 0) || (!ok && latest != current) {
			fmt.Fprintf(os.Stderr, "fleet-plane %s is out; %s runs %s. Run 'fleet plane update' to install it.\n", latest, target, current)
		} else {
			fmt.Fprintf(os.Stderr, "%s runs %s, the newest release.\n", target, current)
		}
		return nil
	}

	fmt.Fprintf(os.Stderr, "Updating %s (%s)...\n", target, current)
	// Record the update, or why it failed, in the running plane's audit log
	// as the dashboard does. With no plane running it is not recorded.
	start, failed := time.Now(), current
	if v := cmp.Or(*bin, *want); v != "" {
		failed += " -> " + v
	}
	audit := func(update string, err error) {
		if !running {
			return
		}
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		// Its own deadline: ctx may be what failed, and a hung plane must
		// not hold up the restart.
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		if aerr := ac.AuditPlaneUpdate(actx, update, msg, time.Since(start)); aerr != nil {
			fmt.Fprintf(os.Stderr, "Note: the update was not recorded in the plane's audit log: %v\n", aerr)
		}
	}
	s, err := selfupdate.Prepare(ctx, selfupdate.Options{
		Target: target, Current: current, TargetBroken: perr != nil, Version: *want, Binary: *bin, ReleaseDir: *rel,
		AllowUnsigned: *allowUnsigned, AllowDowngrade: *allowDowngrade,
	})
	if err != nil {
		audit(failed, err)
	}
	if errors.Is(err, selfupdate.ErrNoKey) {
		return fmt.Errorf("%w; pass --allow-unsigned to install the release anyway (its hashes are still checked), "+
			"or reinstall with the install script", err)
	}
	var de *release.DowngradeError
	if errors.As(err, &de) {
		return fmt.Errorf("%w; pass --allow-downgrade to install it anyway", err)
	}
	if err != nil {
		return err
	}
	defer s.Close()
	if s.UpToDate {
		if *bin == "" && *want == "" {
			fmt.Fprintf(os.Stderr, "Already on %s; no newer release is out.\n", s.To)
		} else {
			fmt.Fprintf(os.Stderr, "Already on %s.\n", s.To)
		}
		// A retry finishes an update whose node binary was not replaced.
		reportSibling(ctx, s)
		// Installed but not yet running: restart the plane on it.
		if running && !*noRestart && runningVersion != current {
			fmt.Fprintf(os.Stderr, "The running plane is still on %s.\n", runningVersion)
			return restartRunning(ac, info.StartedAt)
		}
		// Installed by an earlier --no-restart, with the service stopped:
		// start it on the binary.
		if !running && !*noRestart {
			if st, _ := planesvc.Query(planeSvc); st.Installed && !st.Running && serviceServes(*state) {
				fmt.Fprintln(os.Stderr, "Starting the background service on it...")
				return serviceInstall(nil)
			}
		}
		return nil
	}
	if err := s.Install(); err != nil {
		audit(failed, err)
		if errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("%w\n(%s is not writable by you; rerun the install script, or run this as the user who owns it)", err, target)
		}
		return err
	}
	fmt.Fprintf(os.Stderr, "Replaced %s: %s.\n", target, s.Describe())
	audit(s.Describe(), nil)
	reportSibling(ctx, s)
	if s.To != "" {
		fmt.Fprintln(os.Stderr, "Nodes update separately, to the newest node release that works with this plane: 'fleet node update --all', or from the dashboard.")
	}

	switch {
	case *noRestart:
		fmt.Fprintln(os.Stderr, "Not restarting. The plane runs the new binary from its next start.")
		return nil
	case running:
		return restartRunning(ac, info.StartedAt)
	}
	if st, _ := planesvc.Query(planeSvc); st.Installed && serviceServes(*state) {
		fmt.Fprintln(os.Stderr, "Restarting the background service on it...")
		return serviceInstall(nil)
	}
	fmt.Fprintln(os.Stderr, "No plane is running. Start it with 'fleet plane serve', or in the background with 'fleet plane service install'.")
	return nil
}

// reportSibling brings the node binary next to the plane to s's release
// and says what happened. On an up-to-date plane it stays quiet unless it
// replaced the binary or failed to.
func reportSibling(ctx context.Context, s *selfupdate.Staged) {
	path, err := s.UpdateSibling(ctx)
	switch {
	case err == nil:
		fmt.Fprintf(os.Stderr, "Updated %s to the same release.\n", path)
	case errors.Is(err, selfupdate.ErrNoSibling), errors.Is(err, selfupdate.ErrSiblingCurrent),
		s.UpToDate && errors.Is(err, selfupdate.ErrSiblingLeft):
	case errors.Is(err, selfupdate.ErrPlaneOnly):
		if !s.UpToDate {
			fmt.Fprintf(os.Stderr, "%s is a plane-only release; %s was left as it is.\n", s.To, path)
		}
	default:
		fmt.Fprintf(os.Stderr, "Note: %s was not updated: %v\n", path, err)
	}
}

// restartRunning asks the running plane, which started at started, to
// restart and waits for the new process to answer.
func restartRunning(ac *plane.AdminClient, started time.Time) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := ac.RestartPlane(ctx); err != nil {
		return fmt.Errorf("asking the plane to restart: %w; restart it yourself to run the new binary", err)
	}
	fmt.Fprintln(os.Stderr, "Restarting the plane...")
	for {
		pctx, pcancel := context.WithTimeout(ctx, 3*time.Second)
		info, err := ac.Plane(pctx)
		pcancel()
		if err == nil && info.StartedAt.After(started) {
			fmt.Fprintf(os.Stderr, "The plane is back, running %s.\n", info.Version)
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.New("the plane has not come back yet; check 'fleet plane service status', or start it with 'fleet plane serve'")
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// serviceServes reports whether the installed service runs the plane for
// state, so restarting it restarts the plane this command updated.
func serviceServes(state string) bool {
	rec, ok := loadRecord()
	if !ok {
		return state == plane.DefaultStateDir()
	}
	abs, err := filepath.Abs(state)
	return err == nil && abs == rec.State
}

// updateNodes is 'fleet node update <node>... | --all', run by the plane
// binary whichever binary the user typed it on (see fleetcmd).
func updateNodes(args []string) error {
	fs, state := flags("update", "")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), `Usage:
  fleet node update <node>... | --all     update nodes through the plane
  fleet node update --binary <file>       install a node binary on this machine (see 'fleet-node update -h')

Sends each node the node binary this plane hands out for its platform,
in an order signed by the plane: from --node-binaries if set, else the
newest node release that works with this plane (serve's --node-release
picks another), which may be newer than the plane itself. The node's
supervisor checks the release signature (or that its elevation is
always), installs it and restarts; this waits up to 2 minutes for each
node to come back and fails if one does not, or not on that version.
<node> is a node ID or hostname; --all updates every online node that
runs an older (or, for development builds, a different) version. Run it
where the plane runs. This machine's own node runs inside the plane and
updates with it: 'fleet plane update'.

Flags:
`)
		fs.PrintDefaults()
	}
	all := fs.Bool("all", false, "update every online node that runs an older version than the plane hands out")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if (fs.NArg() == 0) == !*all {
		fs.Usage()
		return fmt.Errorf("name nodes to update, or pass --all")
	}
	// Flags stop at the first node, so a later one would be taken for a
	// node after the ones before it were updated: reject it up front.
	for _, t := range fs.Args() {
		if len(t) > 1 && t[0] == '-' {
			fs.Usage()
			return fmt.Errorf("%s: flags go before the nodes", t)
		}
	}
	ac := plane.NewAdminClient(plane.SocketPath(*state))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	targets := fs.Args()
	// Have the plane look for a newer node release, if it has not lately.
	// A failure is not fatal: it then hands out what it knows.
	if st, err := ac.PlaneUpdate(ctx, false); err == nil && st.Node.Error != "" {
		fmt.Fprintf(os.Stderr, "Note: could not look for newer node releases: %s\n", st.Node.Error)
	}
	if *all {
		list, err := ac.Nodes(ctx)
		if err != nil {
			return err
		}
		for _, n := range list {
			if n.Online && n.UpdateAvailable {
				targets = append(targets, n.ID)
			}
		}
		if len(targets) == 0 {
			fmt.Fprintln(os.Stderr, "Every online node already runs the node release this plane hands out (or newer).")
			return nil
		}
	}
	fmt.Fprintln(os.Stderr, "Updating; this waits for each node to restart and reconnect...")
	var mu sync.Mutex
	var wg sync.WaitGroup
	failed := 0
	for _, t := range targets {
		wg.Go(func() {
			res, err := ac.UpdateNode(ctx, t)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil:
				failed++
				fmt.Fprintf(os.Stderr, "%s: %v\n", t, err)
			case !res.Restarting && res.To != "" && res.To != res.From:
				fmt.Fprintf(os.Stderr, "%s: runs %s, newer than %s that this plane hands out; left as it is\n", t, res.From, res.To)
			case !res.Restarting:
				fmt.Fprintf(os.Stderr, "%s: already runs %s\n", t, res.From)
			default:
				fmt.Fprintf(os.Stderr, "%s: updated %s -> %s (%s); back online\n", t, res.From, res.To, res.Trust)
			}
		})
	}
	wg.Wait()
	if failed > 0 {
		return fmt.Errorf("%d of %d updates failed", failed, len(targets))
	}
	return nil
}

// restartSelf starts exe again with this process's arguments, after the
// plane shut down for a restart: in place on Unix (same process, so a
// service manager sees the service keep running), and on Windows as a
// child this process waits for (see fleetcmd.Exec). It leaves out --https,
// already stored, so it cannot undo the dashboard switching HTTPS.
func restartSelf(exe string) error {
	args, _ := cutHTTPS(os.Args[1:])
	code, err := fleetcmd.Exec(exe, exe, args)
	if err != nil {
		return fmt.Errorf("restarting %s: %w", exe, err)
	}
	os.Exit(code)
	return nil
}
