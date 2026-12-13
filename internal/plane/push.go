package plane

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/nedanwr/fleet/internal/keys"
)

// Push install: the plane reaches a machine over SSH (the user's own ssh,
// with their ~/.ssh/config, agent and Tailscale SSH), detects its OS and
// architecture, copies the node binary there and runs 'fleet-node install'
// with a fresh join token. SSH is used only for this; the node then
// connects to the plane over the tailnet like any other.

// SSH runs commands on and copies files to an SSH destination.
type SSH interface {
	// Run runs command on target, writing its stdout and stderr to out.
	Run(ctx context.Context, target, command string, out io.Writer) error
	// Copy copies the local file to the remote path, relative to the
	// remote user's home directory.
	Copy(ctx context.Context, target, local, remote string) error
}

// SystemSSH uses the ssh and scp commands, so the user's SSH config, keys
// and agent apply. It never prompts: a host that needs a password fails.
type SystemSSH struct{}

var sshOptions = []string{
	"-o", "BatchMode=yes",
	"-o", "ConnectTimeout=15",
	"-o", "StrictHostKeyChecking=accept-new",
}

// Run implements SSH.
func (SystemSSH) Run(ctx context.Context, target, command string, out io.Writer) error {
	args := append(append([]string{"-T"}, sshOptions...), "--", target, command)
	cmd := exec.CommandContext(ctx, "ssh", args...)
	cmd.Stdout, cmd.Stderr = out, out
	return cmd.Run()
}

// Copy implements SSH.
func (SystemSSH) Copy(ctx context.Context, target, local, remote string) error {
	args := append(append([]string{"-q"}, sshOptions...), "--", local, target+":"+remote)
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, "scp", args...)
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(out.String()))
	}
	return nil
}

// Device is a machine the dashboard offers as a push install target.
type Device struct {
	Name        string `json:"name"` // what to pass to ssh
	DNSName     string `json:"dns_name,omitempty"`
	OS          string `json:"os,omitempty"`
	Online      bool   `json:"online"`
	Source      string `json:"source"` // "tailnet" or "ssh_config"
	TailscaleID string `json:"tailscale_id,omitempty"`
	NodeID      string `json:"node_id,omitempty"` // already a node
}

// Devices lists push install targets: the devices on the tailnet and the
// hosts in the user's ~/.ssh/config, each marked if it is already a node.
func (p *Plane) Devices(ctx context.Context) ([]Device, error) {
	nodes, err := p.store.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	var out []Device
	if p.devices != nil {
		list, err := p.devices(ctx)
		if err != nil {
			p.log.Warn("listing tailnet devices", "err", err)
		}
		out = append(out, list...)
	}
	for _, h := range sshConfigHosts() {
		if !slices.ContainsFunc(out, func(d Device) bool { return strings.EqualFold(d.Name, h) }) {
			out = append(out, Device{Name: h, Source: "ssh_config"})
		}
	}
	for i := range out {
		for _, n := range nodes {
			if (out[i].TailscaleID != "" && out[i].TailscaleID == n.TailscaleID) || strings.EqualFold(out[i].Name, n.Hostname) {
				out[i].NodeID = n.ID
			}
		}
	}
	if out == nil {
		out = []Device{}
	}
	return out, nil
}

// gitHosts are ssh config entries for code hosting, never install targets.
var gitHosts = map[string]bool{
	"github.com": true, "gitlab.com": true, "bitbucket.org": true, "ssh.dev.azure.com": true,
	"codeberg.org": true, "git.sr.ht": true,
}

// sshConfigHosts lists the concrete Host names in ~/.ssh/config (and the
// files it includes directly), skipping patterns.
func sshConfigHosts() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	var hosts []string
	seen := map[string]bool{}
	var read func(path string, depth int)
	read = func(path string, depth int) {
		f, err := os.Open(path)
		if err != nil || depth > 2 {
			return
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fields := strings.Fields(strings.ReplaceAll(sc.Text(), "=", " "))
			if len(fields) < 2 {
				continue
			}
			switch strings.ToLower(fields[0]) {
			case "host":
				for _, h := range fields[1:] {
					if strings.ContainsAny(h, "*?!") || seen[h] || gitHosts[strings.ToLower(h)] {
						continue
					}
					seen[h] = true
					hosts = append(hosts, h)
				}
			case "include":
				for _, pat := range fields[1:] {
					if strings.HasPrefix(pat, "~/") {
						pat = filepath.Join(home, pat[2:])
					} else if !filepath.IsAbs(pat) {
						pat = filepath.Join(home, ".ssh", pat)
					}
					matches, _ := filepath.Glob(pat)
					for _, m := range matches {
						read(m, depth+1)
					}
				}
			}
		}
	}
	read(filepath.Join(home, ".ssh", "config"), 0)
	return hosts
}

// InstallRequest asks for a push install.
type InstallRequest struct {
	Target    string `json:"target"` // ssh destination: host or user@host
	RunAs     string `json:"run_as,omitempty"`
	AllowRoot bool   `json:"allow_root,omitempty"`
	Elevation string `json:"elevation,omitempty"`
}

// Install job states.
const (
	InstallRunning = "running"
	InstallDone    = "done"
	InstallFailed  = "failed"
)

// InstallJob is a push install in progress or finished.
type InstallJob struct {
	ID       string    `json:"id"`
	Target   string    `json:"target"`
	State    string    `json:"state"`
	Step     string    `json:"step"`
	OS       string    `json:"os,omitempty"`
	Arch     string    `json:"arch,omitempty"`
	NodeID   string    `json:"node_id,omitempty"`
	Error    string    `json:"error,omitempty"`
	Log      string    `json:"log"`
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished,omitzero"`
}

type installJob struct {
	mu    sync.Mutex
	job   InstallJob
	log   bytes.Buffer
	scrub []string // never shown in the log (the join token)
}

func (j *installJob) snapshot() InstallJob {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := j.job
	out.Log = j.log.String()
	return out
}

func (j *installJob) Write(b []byte) (int, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	s := string(b)
	for _, x := range j.scrub {
		s = strings.ReplaceAll(s, x, "[token]")
	}
	if j.log.Len() < maxInstallLog {
		j.log.WriteString(s)
	}
	return len(b), nil
}

func (j *installJob) step(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	j.mu.Lock()
	j.job.Step = msg
	j.mu.Unlock()
	fmt.Fprintf(j, "==> %s\n", msg)
}

const (
	maxInstallLog  = 256 << 10
	maxInstallJobs = 50
)

type installJobs struct {
	mu    sync.Mutex
	jobs  map[string]*installJob
	order []string
}

func (js *installJobs) add(j *installJob) {
	js.mu.Lock()
	defer js.mu.Unlock()
	if js.jobs == nil {
		js.jobs = map[string]*installJob{}
	}
	js.jobs[j.job.ID] = j
	js.order = append(js.order, j.job.ID)
	if len(js.order) > maxInstallJobs {
		delete(js.jobs, js.order[0])
		js.order = js.order[1:]
	}
}

// Install returns a push install job.
func (p *Plane) Install(id string) (InstallJob, bool) {
	p.installs.mu.Lock()
	j := p.installs.jobs[id]
	p.installs.mu.Unlock()
	if j == nil {
		return InstallJob{}, false
	}
	return j.snapshot(), true
}

// Installs lists recent push installs, newest first, without their logs.
func (p *Plane) Installs() []InstallJob {
	p.installs.mu.Lock()
	ids := slices.Clone(p.installs.order)
	jobs := p.installs.jobs
	p.installs.mu.Unlock()
	out := []InstallJob{}
	for i := len(ids) - 1; i >= 0; i-- {
		if j := jobs[ids[i]]; j != nil {
			s := j.snapshot()
			s.Log = ""
			out = append(out, s)
		}
	}
	return out
}

var (
	sshTargetRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.@:%-]{0,253}$`)
	runAsRE     = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,31}$`)
)

// StartInstall validates req and starts a push install in the background.
func (p *Plane) StartInstall(req InstallRequest) (InstallJob, error) {
	req.Target = strings.TrimSpace(req.Target)
	if !sshTargetRE.MatchString(req.Target) {
		return InstallJob{}, fmt.Errorf("invalid SSH destination %q", req.Target)
	}
	if req.RunAs != "" && !runAsRE.MatchString(req.RunAs) {
		return InstallJob{}, fmt.Errorf("invalid user name %q", req.RunAs)
	}
	switch req.Elevation {
	case "", "always", "approve", "off":
	default:
		return InstallJob{}, errors.New("elevation must be always, approve or off")
	}
	if p.url == "" {
		return InstallJob{}, errors.New("the plane has no tailnet address for the node to connect to")
	}
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return InstallJob{}, err
	}
	j := &installJob{job: InstallJob{
		ID: "i-" + keys.ShortHash(b, 8), Target: req.Target, State: InstallRunning, Started: p.now(),
	}}
	p.installs.add(j)
	p.log.Info("push install started", "id", j.job.ID, "target", req.Target)
	go p.runInstall(j, req)
	return j.snapshot(), nil
}

func (p *Plane) runInstall(j *installJob, req InstallRequest) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	nodeID, err := p.pushInstall(ctx, j, req)
	j.mu.Lock()
	j.job.Finished = p.now()
	if err != nil {
		j.job.State, j.job.Error = InstallFailed, err.Error()
	} else {
		j.job.State, j.job.NodeID, j.job.Step = InstallDone, nodeID, "Online"
	}
	j.mu.Unlock()
	if err != nil {
		fmt.Fprintf(j, "\nInstall failed: %v\n", err)
		p.log.Warn("push install failed", "id", j.job.ID, "target", req.Target, "err", err)
	} else {
		p.log.Info("push install done", "id", j.job.ID, "target", req.Target, "node", nodeID)
	}
}

func (p *Plane) pushInstall(ctx context.Context, j *installJob, req InstallRequest) (string, error) {
	j.step("Connecting to %s over SSH", req.Target)
	goos, goarch, err := p.detect(ctx, req.Target)
	if err != nil {
		return "", err
	}
	j.mu.Lock()
	j.job.OS, j.job.Arch = goos, goarch
	j.mu.Unlock()
	fmt.Fprintf(j, "    %s/%s\n", goos, goarch)

	nb, _, err := p.nodeBinary(ctx, goos, goarch)
	if err != nil {
		return "", err
	}
	defer nb.Release()
	bin := nb.Path
	remote := ".fleet-node-install"
	if goos == "windows" {
		remote = "fleet-node-install.exe"
	}
	j.step("Copying fleet-node to %s", req.Target)
	if err := p.ssh.Copy(ctx, req.Target, bin, remote); err != nil {
		return "", fmt.Errorf("copying the binary: %w", err)
	}

	token, _, err := p.IssueToken(ctx, 0)
	if err != nil {
		return "", err
	}
	j.mu.Lock()
	j.scrub = append(j.scrub, token)
	j.mu.Unlock()

	args := []string{"install", "--plane", p.url, "--token", token, "--yes"}
	if req.RunAs != "" {
		args = append(args, "--run-as", req.RunAs)
	}
	if req.AllowRoot {
		args = append(args, "--allow-root")
	}
	if req.Elevation != "" {
		args = append(args, "--elevation", req.Elevation)
	}
	j.step("Running fleet-node install on %s", req.Target)
	var tail tailBuffer
	out := io.MultiWriter(j, &tail)
	if goos == "windows" {
		err = p.ssh.Run(ctx, req.Target, windowsInstallCommand(remote, args), out)
	} else {
		err = p.ssh.Run(ctx, req.Target, unixInstallCommand(remote, args), out)
	}
	if err != nil {
		if strings.Contains(tail.String(), "password is required") {
			return "", errors.New("sudo needs a password on this machine; connect as root, allow passwordless sudo, or use the install command instead")
		}
		return "", fmt.Errorf("fleet-node install: %w", err)
	}

	j.step("Waiting for the node to connect")
	nodeID, err := p.store.TokenUsedBy(ctx, tokenHash(token))
	if err != nil {
		return "", fmt.Errorf("the install finished but the machine did not pair: %w", err)
	}
	deadline := time.Now().Add(time.Minute)
	for !p.Online(nodeID) {
		if time.Now().After(deadline) {
			return nodeID, fmt.Errorf("node %s paired but has not connected; check 'fleet node status' on it", nodeID)
		}
		select {
		case <-ctx.Done():
			return nodeID, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return nodeID, nil
}

// detect finds the target's OS and architecture: uname on Unix, PowerShell
// on Windows.
func (p *Plane) detect(ctx context.Context, target string) (string, string, error) {
	var out bytes.Buffer
	uerr := p.ssh.Run(ctx, target, "uname -sm", &out)
	if uerr == nil {
		if goos, goarch, ok := parseUname(out.String()); ok {
			return goos, goarch, nil
		}
	}
	first := strings.TrimSpace(out.String())
	out.Reset()
	if err := p.ssh.Run(ctx, target, powershell(`(Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Environment').PROCESSOR_ARCHITECTURE`), &out); err == nil {
		switch strings.ToUpper(strings.TrimSpace(lastLine(out.String()))) {
		case "AMD64":
			return "windows", "amd64", nil
		case "ARM64":
			return "windows", "arm64", nil
		}
	}
	if uerr != nil {
		return "", "", fmt.Errorf("cannot reach %s over SSH (%v): %s. The plane uses your ssh config and agent; check that 'ssh %s' works without a password prompt",
			target, uerr, first, target)
	}
	return "", "", fmt.Errorf("unsupported platform on %s: %s", target, first)
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
}

// parseUname reads 'uname -sm' output such as "Linux x86_64".
func parseUname(s string) (string, string, bool) {
	f := strings.Fields(lastLine(s))
	if len(f) != 2 {
		return "", "", false
	}
	var goos, goarch string
	switch strings.ToLower(f[0]) {
	case "linux":
		goos = "linux"
	case "darwin":
		goos = "darwin"
	default:
		return "", "", false
	}
	switch strings.ToLower(f[1]) {
	case "x86_64", "amd64":
		goarch = "amd64"
	case "aarch64", "arm64":
		goarch = "arm64"
	default:
		return "", "", false
	}
	return goos, goarch, true
}

// shQuote quotes s for a POSIX shell.
func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// unixInstallCommand runs the copied binary as root (directly, or with
// sudo -n so it fails instead of prompting) and removes it. It goes through
// sh -c, whatever the user's login shell is.
func unixInstallCommand(remote string, args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = shQuote(a)
	}
	argv := strings.Join(quoted, " ")
	script := `f="$HOME/` + remote + `"; chmod +x "$f"; ` +
		`if [ "$(id -u)" -eq 0 ]; then "$f" ` + argv + `; else sudo -n "$f" ` + argv + `; fi; ` +
		`rc=$?; rm -f "$f"; exit $rc`
	return "sh -c " + shQuote(script)
}

// psQuote quotes s for PowerShell.
func psQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// windowsInstallCommand runs the copied binary and removes it. Admin users
// get an elevated token over SSH, so no UAC prompt is involved.
func windowsInstallCommand(remote string, args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = psQuote(a)
	}
	return powershell(`$f = Join-Path $HOME ` + psQuote(remote) + `; & $f ` + strings.Join(quoted, " ") +
		`; $rc = $LASTEXITCODE; Remove-Item -Force -ErrorAction SilentlyContinue $f; exit $rc`)
}

// powershell wraps a script as an -EncodedCommand, which reads the same
// whether the SSH server's shell is cmd.exe or PowerShell.
func powershell(script string) string {
	u := utf16.Encode([]rune(script))
	b := make([]byte, 0, 2*len(u))
	for _, c := range u {
		b = binary.LittleEndian.AppendUint16(b, c)
	}
	return "powershell -NoProfile -NonInteractive -EncodedCommand " + base64.StdEncoding.EncodeToString(b)
}

// tailBuffer keeps the last few KB written to it.
type tailBuffer struct{ b []byte }

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > 8<<10 {
		t.b = t.b[len(t.b)-8<<10:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { return string(t.b) }
