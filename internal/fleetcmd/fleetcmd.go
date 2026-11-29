// Package fleetcmd routes the `fleet` command.
//
// Fleet ships two binaries: fleet-node, which a machine needs to be a node,
// and fleet-plane, the control plane. They stay separate so a node does not
// carry the plane. Installers link `fleet` to whichever is installed, and
// both binaries take `fleet <role> <command>`: a binary runs its own role
// and hands the other role to its sibling, found next to it or on PATH. So
// `fleet node …` and `fleet plane …` work on any machine where that role is
// installed, whichever binary `fleet` points to.
//
// Called by their own names (fleet-node status), the binaries behave as
// before, and they also accept a role first (fleet-node node status).
package fleetcmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// Role is a part of Fleet that has its own binary.
type Role string

const (
	Node  Role = "node"
	Plane Role = "plane"
)

// Other is the role this one forwards to.
func (r Role) Other() Role {
	if r == Node {
		return Plane
	}
	return Node
}

// Binary is the role's executable name: fleet-node, or fleet-node.exe on
// Windows.
func (r Role) Binary() string {
	if runtime.GOOS == "windows" {
		return "fleet-" + string(r) + ".exe"
	}
	return "fleet-" + string(r)
}

// Command is how users type the role: "fleet node".
func (r Role) Command() string { return "fleet " + string(r) }

// Main runs a binary for role self. args are the arguments after the program
// name; run handles the role's own commands and returns the exit code.
func Main(self Role, args []string, run func(args []string) int) int {
	return main(self, invokedAsFleet(os.Args[0]), args, run, forward, os.Stdout, os.Stderr)
}

func main(self Role, asFleet bool, args []string, run func([]string) int,
	fwd func(Role, []string, io.Writer) int, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch Role(args[0]) {
		case self:
			return run(args[1:])
		case self.Other():
			return fwd(self.Other(), args[1:], stderr)
		}
	}
	if !asFleet {
		return run(args)
	}
	if len(args) == 0 {
		usage(stderr, self)
		return 2
	}
	switch cmd := args[0]; {
	case cmd == "help" || cmd == "--help" || cmd == "-h":
		usage(stdout, self)
		return 0
	case cmd == "version" || cmd == "--version" || cmd == "-v":
		code := run([]string{"version"})
		if v := otherVersion(self.Other()); v != "" {
			fmt.Fprint(stdout, v)
		}
		return code
	case strings.HasPrefix(cmd, "__"):
		// A hidden command the binary runs on itself, e.g. the runner's
		// environment dump, reached through the link on macOS, where
		// os.Executable does not resolve symlinks.
		return run(args)
	default:
		fmt.Fprintf(stderr, "fleet: unknown command %q; did you mean '%s %s'?\n\n", cmd, self.Command(), cmd)
		usage(stderr, self)
		return 2
	}
}

func usage(w io.Writer, self Role) {
	installed := func(r Role) string {
		if r == self {
			return "installed"
		}
		if _, err := find(r); err == nil {
			return "installed"
		}
		return "not installed"
	}
	fmt.Fprintf(w, `fleet: Fleet gives coding agents tools on your other machines

Usage:
  fleet node <command>    this machine as a node (%s)
  fleet plane <command>   the control plane (%s)
  fleet version           print build information

Run 'fleet node help' or 'fleet plane help' for their commands.
`, installed(Node), installed(Plane))
}

// otherVersion is the version line of role's binary, or "" if it is not
// installed.
var otherVersion = func(r Role) string {
	path, err := find(r)
	if err != nil {
		return ""
	}
	out, err := exec.Command(path, "version").Output()
	if err != nil {
		return ""
	}
	return string(out)
}

// invokedAsFleet reports whether the program was started as fleet rather
// than by its own name.
func invokedAsFleet(arg0 string) bool {
	// Either separator, so a Windows path parses the same everywhere.
	name := strings.ToLower(arg0[strings.LastIndexAny(arg0, `/\`)+1:])
	return strings.TrimSuffix(name, ".exe") == "fleet"
}

// errNotInstalled is returned by find when the role's binary is missing.
var errNotInstalled = errors.New("not installed")

// find locates role's binary: next to this executable (the real file, then
// the link it was started through), then on PATH. It never returns this
// executable, so a misnamed link cannot loop.
func find(r Role) (string, error) {
	self, _ := os.Executable()
	real, _ := filepath.EvalSymlinks(self)
	var dirs []string
	if real != "" {
		dirs = append(dirs, filepath.Dir(real))
	}
	if self != "" {
		dirs = append(dirs, filepath.Dir(self))
	}
	var candidates []string
	for _, d := range dirs {
		candidates = append(candidates, filepath.Join(d, r.Binary()))
	}
	if p, err := exec.LookPath(r.Binary()); err == nil {
		candidates = append(candidates, p)
	}
	for _, c := range candidates {
		fi, err := os.Stat(c)
		if err != nil || fi.IsDir() {
			continue
		}
		if real != "" && sameFile(c, real) {
			continue
		}
		return c, nil
	}
	return "", errNotInstalled
}

func sameFile(a, b string) bool {
	fa, err1 := os.Stat(a)
	fb, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(fa, fb)
}

// forward runs role's binary with args and returns its exit code. On Unix
// it replaces this process.
func forward(r Role, args []string, stderr io.Writer) int {
	path, err := find(r)
	if err != nil {
		fmt.Fprintf(stderr, "fleet: %s is not installed on this machine (no %s next to %s or on PATH).\n%s\n",
			r.Command(), r.Binary(), selfName(), installHint(r))
		return 1
	}
	code, err := execRole(path, args)
	if err != nil {
		fmt.Fprintf(stderr, "fleet: running %s: %v\n", path, err)
		return 1
	}
	return code
}

func selfName() string {
	if self, err := os.Executable(); err == nil {
		if real, err := filepath.EvalSymlinks(self); err == nil {
			return real
		}
		return self
	}
	return "this binary"
}

func installHint(r Role) string {
	if r == Node {
		return "To make this machine a node, run the command from the dashboard's Add machine page,\n" +
			"or 'fleet plane install <ssh-host>' from the plane."
	}
	return "To run the plane here, install fleet-plane from https://github.com/nedanwr/fleet/releases\n" +
		"next to this binary (see FLEET_SETUP.md)."
}
