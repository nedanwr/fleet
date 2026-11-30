// Package install puts a node on a machine in one step: it checks for
// Tailscale (installing it and bringing it up when missing), copies the
// node binary to a fixed system location, and asks which identity agent
// work runs as. fleet-node install strings these together with pairing and
// service registration.
package install

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// TailscaleStatus is what 'tailscale status --json' says about this machine.
type TailscaleStatus struct {
	CLI          string // path of the tailscale CLI; empty if not installed
	BackendState string // Running, NeedsLogin, Stopped, Starting, NoState; empty if tailscaled is not running
	Hostname     string // this machine's name on the tailnet
	DNSName      string // e.g. vps1.example.ts.net
	Tailnet      string
	AuthURL      string // set while waiting for a login
}

// Installed reports whether the CLI was found.
func (s TailscaleStatus) Installed() bool { return s.CLI != "" }

// Running reports whether the machine is up on a tailnet.
func (s TailscaleStatus) Running() bool { return s.BackendState == "Running" }

// ParseStatus reads the JSON printed by 'tailscale status --json'.
func ParseStatus(b []byte) (TailscaleStatus, error) {
	var raw struct {
		BackendState string
		AuthURL      string
		Self         *struct {
			HostName string
			DNSName  string
		}
		CurrentTailnet *struct {
			Name string
		}
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return TailscaleStatus{}, fmt.Errorf("reading tailscale status: %w", err)
	}
	st := TailscaleStatus{BackendState: raw.BackendState, AuthURL: raw.AuthURL}
	if raw.Self != nil {
		st.Hostname = raw.Self.HostName
		st.DNSName = strings.TrimSuffix(raw.Self.DNSName, ".")
	}
	if raw.CurrentTailnet != nil {
		st.Tailnet = raw.CurrentTailnet.Name
	}
	return st, nil
}

// tailscaleLocations are where the CLI lives when it is not on PATH.
func tailscaleLocations() []string {
	switch runtime.GOOS {
	case "windows":
		var out []string
		for _, env := range []string{"ProgramFiles", "ProgramW6432"} {
			if d := os.Getenv(env); d != "" {
				out = append(out, filepath.Join(d, "Tailscale", "tailscale.exe"))
			}
		}
		return append(out, `C:\Program Files\Tailscale\tailscale.exe`)
	case "darwin":
		return []string{
			"/Applications/Tailscale.app/Contents/MacOS/Tailscale",
			"/opt/homebrew/bin/tailscale",
			"/usr/local/bin/tailscale",
		}
	default:
		return []string{"/usr/bin/tailscale", "/usr/sbin/tailscale", "/usr/local/bin/tailscale"}
	}
}

// Tailscale checks and sets up the system Tailscale client. The zero value
// runs real commands; tests replace Command.
type Tailscale struct {
	// Out receives progress and the output of the commands run, such as
	// the login URL 'tailscale up' prints. Defaults to os.Stderr.
	Out io.Writer
	// Command builds a command. Defaults to exec.CommandContext.
	Command func(ctx context.Context, name string, args ...string) *exec.Cmd
	// LookPath finds the CLI. Defaults to searching PATH, then the
	// platform's install locations.
	LookPath func() string
}

func (t *Tailscale) out() io.Writer {
	if t.Out != nil {
		return t.Out
	}
	return os.Stderr
}

func (t *Tailscale) command(ctx context.Context, name string, args ...string) *exec.Cmd {
	if t.Command != nil {
		return t.Command(ctx, name, args...)
	}
	return exec.CommandContext(ctx, name, args...)
}

func (t *Tailscale) cli() string {
	if t.LookPath != nil {
		return t.LookPath()
	}
	if p, err := exec.LookPath("tailscale"); err == nil {
		return p
	}
	for _, p := range tailscaleLocations() {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	return ""
}

// Status reports whether Tailscale is installed and up. A tailscaled that is
// not running is reported with an empty BackendState, not as an error.
func (t *Tailscale) Status(ctx context.Context) (TailscaleStatus, error) {
	cli := t.cli()
	if cli == "" {
		return TailscaleStatus{}, nil
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var stdout, stderr bytes.Buffer
	cmd := t.command(cctx, cli, "status", "--json")
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if stdout.Len() > 0 {
		if st, perr := ParseStatus(stdout.Bytes()); perr == nil {
			st.CLI = cli
			return st, nil
		}
	}
	if err != nil {
		// Usually "failed to connect to local tailscaled".
		return TailscaleStatus{CLI: cli}, nil
	}
	return TailscaleStatus{CLI: cli}, errors.New("tailscale status printed nothing")
}

// EnsureOptions configures Ensure.
type EnsureOptions struct {
	// AuthKey logs in without a browser ('tailscale up --auth-key').
	AuthKey string
	// Install allows installing Tailscale when it is missing.
	Install bool
}

// Ensure makes sure this machine is up on a tailnet: it installs Tailscale
// if allowed and missing, starts tailscaled, and runs 'tailscale up', which
// prints a login URL to Out and waits until someone signs in.
func (t *Tailscale) Ensure(ctx context.Context, o EnsureOptions) (TailscaleStatus, error) {
	st, err := t.Status(ctx)
	if err != nil {
		return st, err
	}
	if !st.Installed() {
		if !o.Install {
			return st, errors.New("Tailscale is not installed; install it from https://tailscale.com/download and run 'tailscale up'")
		}
		fmt.Fprintln(t.out(), "Tailscale is not installed; installing it.")
		if err := t.install(ctx); err != nil {
			return st, fmt.Errorf("installing Tailscale: %w", err)
		}
		if st, err = t.waitForDaemon(ctx); err != nil {
			return st, err
		}
		if !st.Installed() {
			return st, errors.New("Tailscale was installed but its CLI was not found; open a new shell and try again")
		}
	}
	if st.Running() {
		return st, nil
	}
	if st.BackendState == "" {
		fmt.Fprintln(t.out(), "Starting tailscaled.")
		t.startDaemon(ctx)
		if st, err = t.waitForDaemon(ctx); err != nil {
			return st, err
		}
		if st.Running() {
			return st, nil
		}
	}
	fmt.Fprintln(t.out(), "Bringing Tailscale up. If a login link appears, open it to add this machine to your tailnet.")
	args := []string{"up"}
	if o.AuthKey != "" {
		args = append(args, "--auth-key="+o.AuthKey)
	}
	uctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	cmd := t.command(uctx, st.CLI, args...)
	cmd.Stdout, cmd.Stderr = t.out(), t.out()
	if err := cmd.Run(); err != nil {
		return st, fmt.Errorf("tailscale up: %w", err)
	}
	if st, err = t.Status(ctx); err != nil {
		return st, err
	}
	if !st.Running() {
		return st, fmt.Errorf("Tailscale is %s, not running; run 'tailscale up' and try again", strings.ToLower(cmpOr(st.BackendState, "stopped")))
	}
	return st, nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// waitForDaemon polls until tailscaled answers, for up to 30 seconds.
func (t *Tailscale) waitForDaemon(ctx context.Context) (TailscaleStatus, error) {
	deadline := time.Now().Add(30 * time.Second)
	for {
		st, err := t.Status(ctx)
		if err != nil || (st.Installed() && st.BackendState != "") || time.Now().After(deadline) {
			return st, err
		}
		select {
		case <-ctx.Done():
			return st, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (t *Tailscale) run(ctx context.Context, name string, args ...string) error {
	cmd := t.command(ctx, name, args...)
	cmd.Stdout, cmd.Stderr = t.out(), t.out()
	return cmd.Run()
}

// install runs Tailscale's own installer for the platform.
func (t *Tailscale) install(ctx context.Context) error {
	ictx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	switch runtime.GOOS {
	case "linux":
		return t.run(ictx, "sh", "-c",
			"(curl -fsSL https://tailscale.com/install.sh || wget -qO- https://tailscale.com/install.sh) | sh")
	case "windows":
		if _, err := exec.LookPath("winget"); err != nil {
			return errors.New("winget is not available; install Tailscale from https://tailscale.com/download/windows")
		}
		return t.run(ictx, "winget", "install", "--id", "Tailscale.Tailscale", "--exact", "--silent",
			"--accept-package-agreements", "--accept-source-agreements")
	case "darwin":
		return errors.New("install Tailscale from the Mac App Store or https://tailscale.com/download/mac, sign in, and run this again")
	}
	return fmt.Errorf("installing Tailscale on %s is not supported; see https://tailscale.com/download", runtime.GOOS)
}

// startDaemon starts tailscaled where the service manager has it stopped.
// Failures are left for the following status check to report.
func (t *Tailscale) startDaemon(ctx context.Context) {
	sctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	switch runtime.GOOS {
	case "linux":
		if _, err := exec.LookPath("systemctl"); err == nil {
			t.run(sctx, "systemctl", "enable", "--now", "tailscaled") //nolint:errcheck
		}
	case "windows":
		t.run(sctx, "sc.exe", "start", "Tailscale") //nolint:errcheck
	}
}
