package install

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/nedanwr/fleet/internal/fleetcmd"
	"github.com/nedanwr/fleet/internal/release"
)

// TestMain lets the test binary stand in for the tailscale CLI, or for a
// Fleet binary whose 'plane' command prints Self, after updating itself
// from the file named by a further argument.
func TestMain(m *testing.M) {
	if os.Getenv("FAKE_TAILSCALE") == "1" {
		fakeTailscale(os.Args[1:])
		return
	}
	if os.Getenv("PRINT_SELF") == "1" {
		os.Exit(fleetcmd.Main(fleetcmd.Plane, os.Args[1:], func(args []string) int {
			if exe, _ := Self(); len(args) > 0 {
				Binary(args[0], exe) //nolint:errcheck // shows in what Self prints
			}
			fmt.Print(Self())
			return 0
		}))
	}
	os.Exit(m.Run())
}

// fakeTailscale keeps its state in $FAKE_STATE: "" (daemon down),
// "NeedsLogin" or "Running".
func fakeTailscale(args []string) {
	state, _ := os.ReadFile(os.Getenv("FAKE_STATE"))
	switch strings.Join(args, " ") {
	case "status --json":
		if len(state) == 0 {
			fmt.Fprintln(os.Stderr, "failed to connect to local tailscaled; it doesn't appear to be running")
			os.Exit(1)
		}
		fmt.Printf(`{"BackendState":%q,"Self":{"HostName":"vps1","DNSName":"vps1.example.ts.net."},"CurrentTailnet":{"Name":"example.com"}}`, state)
	case "up":
		fmt.Println("To authenticate, visit:\n\n\thttps://login.tailscale.com/a/abc123")
		os.WriteFile(os.Getenv("FAKE_STATE"), []byte("Running"), 0o600)
	default:
		fmt.Fprintln(os.Stderr, "unexpected:", args)
		os.Exit(2)
	}
	os.Exit(0)
}

func fake(t *testing.T, state string) (*Tailscale, *bytes.Buffer, *[]string) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "state")
	os.WriteFile(file, []byte(state), 0o600)
	var (
		out  bytes.Buffer
		mu   sync.Mutex
		runs []string
	)
	ts := &Tailscale{
		Out:      &out,
		LookPath: func() string { return "tailscale" },
		Command: func(ctx context.Context, name string, args ...string) *exec.Cmd {
			mu.Lock()
			runs = append(runs, strings.Join(append([]string{name}, args...), " "))
			mu.Unlock()
			cmd := exec.CommandContext(ctx, os.Args[0], args...)
			cmd.Env = append(os.Environ(), "FAKE_TAILSCALE=1", "FAKE_STATE="+file)
			return cmd
		},
	}
	return ts, &out, &runs
}

func TestParseStatus(t *testing.T) {
	st, err := ParseStatus([]byte(`{"BackendState":"Running","Self":{"HostName":"box","DNSName":"box.tail1.ts.net."},"CurrentTailnet":{"Name":"me@example.com"}}`))
	if err != nil || !st.Running() || st.Hostname != "box" || st.DNSName != "box.tail1.ts.net" || st.Tailnet != "me@example.com" {
		t.Fatalf("ParseStatus = %+v, %v", st, err)
	}
	st, err = ParseStatus([]byte(`{"BackendState":"NeedsLogin","AuthURL":"https://login.tailscale.com/a/x","Self":null}`))
	if err != nil || st.Running() || st.AuthURL == "" {
		t.Fatalf("ParseStatus(needs login) = %+v, %v", st, err)
	}
	if _, err := ParseStatus([]byte("nope")); err == nil {
		t.Fatal("ParseStatus accepted junk")
	}
}

func TestEnsureRunning(t *testing.T) {
	ts, _, runs := fake(t, "Running")
	st, err := ts.Ensure(context.Background(), EnsureOptions{})
	if err != nil || !st.Running() || st.DNSName != "vps1.example.ts.net" {
		t.Fatalf("Ensure = %+v, %v", st, err)
	}
	if len(*runs) != 1 {
		t.Fatalf("ran %v; want only a status check", *runs)
	}
}

func TestEnsureLogsIn(t *testing.T) {
	ts, out, runs := fake(t, "NeedsLogin")
	st, err := ts.Ensure(context.Background(), EnsureOptions{})
	if err != nil || !st.Running() {
		t.Fatalf("Ensure = %+v, %v", st, err)
	}
	if !strings.Contains(out.String(), "https://login.tailscale.com/a/abc123") {
		t.Errorf("login URL not shown:\n%s", out)
	}
	if !strings.Contains(strings.Join(*runs, "\n"), "tailscale up") {
		t.Errorf("tailscale up not run: %v", *runs)
	}
}

func TestEnsureNotInstalled(t *testing.T) {
	ts := &Tailscale{Out: &bytes.Buffer{}, LookPath: func() string { return "" }}
	if _, err := ts.Ensure(context.Background(), EnsureOptions{}); err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Fatalf("Ensure without Tailscale and without Install = %v", err)
	}
}

func TestAskRunAs(t *testing.T) {
	for in, want := range map[string]RunAsChoice{
		"\n":                 {RunAs: "fleet"},
		"1\n":                {RunAs: "fleet"},
		"  1  \r\n":          {RunAs: "fleet"},
		"2\nbuilder\n":       {RunAs: "builder"},
		"2\n carol \r\n":     {RunAs: "carol"},
		"9\n2\n\n2\nalice\n": {RunAs: "alice"}, // bad choice, then an empty name
		"2\nbob":             {RunAs: "bob"},   // no trailing newline
		"3\nroot\n":          {RunAs: "root", AllowRoot: true},
		"3\nROOT\n":          {RunAs: "root", AllowRoot: true},
		"3\nno\n1\n":         {RunAs: "fleet"}, // root not confirmed
		"x\nx\nx\nx\n1\n":    {RunAs: "fleet"},
	} {
		got, err := AskRunAs(strings.NewReader(in), &bytes.Buffer{}, "root")
		if err != nil || got != want {
			t.Errorf("AskRunAs(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	if _, err := AskRunAs(strings.NewReader(""), &bytes.Buffer{}, "root"); err == nil {
		t.Error("AskRunAs with no input succeeded")
	}
	if _, err := AskRunAs(strings.NewReader("x\nx\nx\nx\nx\nx\n"), &bytes.Buffer{}, "root"); err == nil {
		t.Error("AskRunAs with only bad answers succeeded")
	}
}

func TestBinary(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "download", "fleet-node")
	dst := filepath.Join(dir, "bin", "fleet-node")
	os.MkdirAll(filepath.Dir(src), 0o755)
	os.WriteFile(src, []byte("v1"), 0o755)
	if changed, err := Binary(src, dst); err != nil || !changed {
		t.Fatalf("first install: %v, %v", changed, err)
	}
	os.WriteFile(src, []byte("v2"), 0o755)
	if changed, err := Binary(src, dst); err != nil || !changed {
		t.Fatalf("upgrade: %v, %v", changed, err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "v2" {
		t.Fatalf("installed %q", b)
	}
	if changed, err := Binary(dst, dst); err != nil || changed {
		t.Fatalf("installing over itself: %v, %v", changed, err)
	}
	if _, err := os.Stat(dst + ".new"); !os.IsNotExist(err) {
		t.Error("temporary file left behind")
	}
}

// A hard link named fleet, which install.ps1 makes where it cannot make a
// symlink, is the binary for Self (what the service runs and an update
// replaces); once an update replaced the binary, it runs the new one.
func TestHardLinkedFleet(t *testing.T) {
	dir := t.TempDir()
	plane := filepath.Join(dir, release.Exe("fleet-plane", runtime.GOOS))
	fleet := filepath.Join(dir, release.Exe("fleet", runtime.GOOS))
	self, _ := os.Executable()
	if _, err := Binary(self, plane); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(plane, fleet); err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.EvalSymlinks(plane)
	check := func(when string, update ...string) {
		cmd := exec.Command(fleet, append([]string{"plane"}, update...)...)
		cmd.Env = append(os.Environ(), "PRINT_SELF=1")
		if out, err := cmd.Output(); err != nil || string(out) != want+"<nil>" {
			t.Fatalf("Self through %s, %s = %q, %v; want %s", fleet, when, out, err, want)
		}
	}
	// The update makes fleet-plane a new file; fleet stays the old one. Its
	// Self must not become fleet in that process, nor, with the hand-off to
	// fleet-plane, in a later one.
	check("installed, then updating", self)
	if same(fleet, plane) {
		t.Fatal("the update did not replace fleet-plane")
	}
	check("updated")
	// The hand-off keeps the name fleet, so fleet's own commands still apply.
	cmd := exec.Command(fleet, "bogus")
	cmd.Env = append(os.Environ(), "PRINT_SELF=1")
	if out, _ := cmd.CombinedOutput(); !strings.Contains(string(out), "did you mean 'fleet plane bogus'") {
		t.Fatalf("fleet bogus after the update: %s", out)
	}
	// A marker that does not name this hand-off, such as one inherited from
	// an older binary, does not stop it.
	cmd = exec.Command(fleet, "plane")
	cmd.Env = append(os.Environ(), "PRINT_SELF=1", "FLEET_HANDOFF=1")
	if out, _ := cmd.Output(); string(out) != want+"<nil>" {
		t.Fatalf("fleet with FLEET_HANDOFF=1 = %q", out)
	}
}

// The Windows path: the running binary is renamed aside, not replaced, and
// a second update while the first aside copy still runs picks a new name.
func TestBinaryMoveAside(t *testing.T) {
	defer func(v bool) { moveAsideFirst = v }(moveAsideFirst)
	moveAsideFirst = true
	dir := t.TempDir()
	dst := filepath.Join(dir, "fleet-plane")
	src := filepath.Join(dir, "new")
	os.WriteFile(dst, []byte("v1"), 0o755)
	os.WriteFile(src, []byte("v2"), 0o755)
	if _, err := Binary(src, dst); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dst + ".old"); string(b) != "v1" {
		t.Fatalf("aside copy holds %q", b)
	}
	// Stand in for a still-running dst.old: a non-empty directory cannot
	// be removed either.
	os.Remove(dst + ".old")
	os.MkdirAll(filepath.Join(dst+".old", "busy"), 0o755)
	os.WriteFile(src, []byte("v3"), 0o755)
	if _, err := Binary(src, dst); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "v3" {
		t.Fatalf("installed %q", b)
	}
	aside, _ := filepath.Glob(dst + ".old-*")
	if len(aside) != 1 {
		t.Fatalf("aside copies: %v", aside)
	}
	if b, _ := os.ReadFile(aside[0]); string(b) != "v2" {
		t.Fatalf("second aside copy holds %q", b)
	}
	os.RemoveAll(dst + ".old")
	for _, name := range []string{".old-notes", ".old-", ".old-12x"} {
		os.WriteFile(dst+name, nil, 0o644)
	}
	RemoveAside(dst)
	left, _ := filepath.Glob(dst + ".old*")
	want := []string{dst + ".old-", dst + ".old-12x", dst + ".old-notes"}
	if !slices.Equal(left, want) {
		t.Errorf("RemoveAside left %v, want %v", left, want)
	}
	if _, err := os.Stat(dst); err != nil {
		t.Errorf("RemoveAside removed the binary: %v", err)
	}
}

func TestLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks needs a privilege test runners may lack")
	}
	dir := t.TempDir()
	node := filepath.Join(dir, "fleet-node")
	plane := filepath.Join(dir, "fleet-plane")
	os.WriteFile(node, []byte("node"), 0o755)
	os.WriteFile(plane, []byte("plane"), 0o755)
	link, created, err := Link(node)
	if err != nil || !created {
		t.Fatalf("first link: %v, %v", created, err)
	}
	if target, _ := os.Readlink(link); target != "fleet-node" {
		t.Fatalf("link points to %q", target)
	}
	// The second binary keeps the first one's link: either forwards.
	if _, created, err := Link(plane); err != nil || created {
		t.Fatalf("second binary: %v, %v", created, err)
	}
	// A dangling link to a removed Fleet binary is replaced.
	os.Remove(node)
	if _, created, err := Link(plane); err != nil || !created {
		t.Fatalf("dangling link: %v, %v", created, err)
	}
	if target, _ := os.Readlink(link); target != "fleet-plane" {
		t.Fatalf("link points to %q after replacing a dangling one", target)
	}
	// Anything Fleet did not make is left alone.
	os.Remove(link)
	os.Symlink("/usr/bin/true", link)
	if _, _, err := Link(plane); err == nil {
		t.Error("replaced a foreign link")
	}
	os.Remove(link)
	os.WriteFile(link, []byte("mine"), 0o755)
	if _, _, err := Link(plane); err == nil {
		t.Error("replaced a regular file")
	}
	if b, _ := os.ReadFile(link); string(b) != "mine" {
		t.Error("regular file changed")
	}
}
