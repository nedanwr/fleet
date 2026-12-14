package runner

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"unicode/utf16"
)

// shell is a command interpreter commands run in.
type shell struct {
	Name string // bash, zsh, sh, dash, powershell or pwsh
	Path string
}

func (s shell) powershell() bool { return s.Name == "powershell" || s.Name == "pwsh" }

// Shells a request may name.
var knownShells = []string{"bash", "zsh", "sh", "dash", "powershell", "pwsh"}

// findShell resolves a shell by name, or the platform default for "": pwsh
// or Windows PowerShell on Windows, bash or sh elsewhere.
func findShell(name string) (shell, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	var candidates []string
	switch {
	case name == "":
		if runtime.GOOS == "windows" {
			candidates = []string{"pwsh", "powershell"}
		} else {
			candidates = []string{"bash", "sh"}
		}
	case slices.Contains(knownShells, name):
		candidates = []string{name}
	default:
		return shell{}, fmt.Errorf("unknown shell %q; use one of %s", name, strings.Join(knownShells, ", "))
	}
	for _, c := range candidates {
		if p, err := exec.LookPath(c); err == nil {
			return shell{Name: c, Path: p}, nil
		}
	}
	if name == "" && runtime.GOOS != "windows" {
		return shell{Name: "sh", Path: "/bin/sh"}, nil
	}
	return shell{}, fmt.Errorf("shell %q is not installed on this node", name)
}

// EnvDumpCommand is the hidden subcommand a wrapped command runs on exit to
// record its working directory and environment, so sessions can carry them
// into the next command. The node binary dispatches it to EnvDump.
const EnvDumpCommand = "__env-dump"

// EnvDump writes the working directory and environment to the file in
// args[0]: cwd, then each KEY=value, NUL-separated. An optional args[1]
// overrides the working directory (PowerShell's location is not the
// process's).
func EnvDump(args []string) int {
	if len(args) < 1 {
		return 2
	}
	cwd, err := os.Getwd()
	if len(args) > 1 && args[1] != "" {
		cwd, err = args[1], nil
	}
	if err != nil {
		return 1
	}
	var b bytes.Buffer
	b.WriteString(cwd)
	for _, kv := range os.Environ() {
		b.WriteByte(0)
		b.WriteString(kv)
	}
	if err := os.WriteFile(args[0], b.Bytes(), 0o600); err != nil {
		return 1
	}
	return 0
}

// Variables the wrapper sets for itself; they are never carried over.
const (
	envSelf   = "FLEET_SELF"
	envState  = "FLEET_STATE"
	envScript = "FLEET_SCRIPT"
)

// dropped from captured environments: wrapper plumbing and per-process shell
// bookkeeping.
var transientEnv = []string{envSelf, envState, envScript, "PWD", "OLDPWD", "SHLVL", "_"}

func parseDump(b []byte) (cwd string, env []string, err error) {
	parts := strings.Split(string(b), "\x00")
	if len(parts) == 0 || parts[0] == "" {
		return "", nil, errors.New("empty environment dump")
	}
	for _, kv := range parts[1:] {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "" || slices.ContainsFunc(transientEnv, func(t string) bool { return envKeyEqual(t, k) }) {
			continue
		}
		env = append(env, kv)
	}
	return parts[0], env, nil
}

func envKeyEqual(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// setEnv returns env with key set to value, replacing any existing entry.
func setEnv(env []string, key, value string) []string {
	out := env[:0:0]
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); !envKeyEqual(k, key) {
			out = append(out, kv)
		}
	}
	return append(out, key+"="+value)
}

func getEnv(env []string, key string) string {
	for i := len(env) - 1; i >= 0; i-- {
		if k, v, _ := strings.Cut(env[i], "="); envKeyEqual(k, key) {
			return v
		}
	}
	return ""
}

// posixWrapper sources the command file and, on any exit, records the
// shell's directory and exported environment.
const posixWrapper = `if [ -n "$FLEET_SELF" ]; then
  trap '__fleet_rc=$?; "$FLEET_SELF" ` + EnvDumpCommand + ` "$FLEET_STATE" >/dev/null 2>&1; exit $__fleet_rc' EXIT
fi
. "$FLEET_SCRIPT"`

// psPrelude makes PowerShell write UTF-8 and treat a failing last statement
// as a failure.
const psPrelude = `$ErrorActionPreference = 'Continue'
try { [Console]::OutputEncoding = [System.Text.Encoding]::UTF8 } catch {}
$OutputEncoding = [System.Text.Encoding]::UTF8
$ProgressPreference = 'SilentlyContinue'
`

const psWrapper = psPrelude + `$global:LASTEXITCODE = 0
$__fleet_ok = $true
try {
  . $env:FLEET_SCRIPT
  $__fleet_ok = $?
} catch {
  [Console]::Error.WriteLine(($_ | Out-String))
  $__fleet_ok = $false
} finally {
  $__fleet_rc = $global:LASTEXITCODE
  if ($null -eq $__fleet_rc) { $__fleet_rc = 0 }
  if ($__fleet_rc -eq 0 -and -not $__fleet_ok) { $__fleet_rc = 1 }
  if ($env:FLEET_SELF) {
    & $env:FLEET_SELF ` + EnvDumpCommand + ` $env:FLEET_STATE (Get-Location -PSProvider FileSystem).ProviderPath *> $null
  }
}
exit $__fleet_rc
`

// wrapped returns the argv that runs the command file named by
// $FLEET_SCRIPT and records state on exit.
func (s shell) wrapped() []string {
	if s.powershell() {
		return []string{s.Path, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass",
			"-EncodedCommand", encodePS(psWrapper)}
	}
	return []string{s.Path, "-c", posixWrapper}
}

var psDirectFlags = []string{"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-EncodedCommand"}

// direct returns the argv that runs command as is, without state capture,
// for the supervisor to run elevated.
func (s shell) direct(command string) []string {
	if s.powershell() {
		return slices.Concat([]string{s.Path}, psDirectFlags, []string{encodePS(psPrelude + command)})
	}
	return []string{s.Path, "-c", command}
}

// DisplayCommand renders an elevation request's argv for an admin to
// approve. For an argv direct built for PowerShell it shows the script as
// "-Command <script>" in place of "-EncodedCommand <base64>" and leaves out
// the fixed prelude; it does so only if the program is named as a
// PowerShell and the script encodes back to exactly that base64, so what
// is shown is what runs. Anything else is shown as it is.
func DisplayCommand(argv []string) string {
	if len(argv) == 7 && slices.Equal(argv[1:6], psDirectFlags) && isPowerShell(argv[0]) {
		b, err := base64.StdEncoding.DecodeString(argv[6])
		if err == nil && len(b)%2 == 0 {
			u := make([]uint16, len(b)/2)
			for i := range u {
				u[i] = uint16(b[2*i]) | uint16(b[2*i+1])<<8
			}
			script := string(utf16.Decode(u))
			if cmd, ok := strings.CutPrefix(script, psPrelude); ok && encodePS(script) == argv[6] {
				argv = append(slices.Clone(argv[:5]), "-Command", cmd)
			}
		}
	}
	return strings.Join(argv, " ")
}

// isPowerShell reports whether path's file name is powershell or pwsh,
// whichever separator and case it is written with.
func isPowerShell(path string) bool {
	name := strings.ToLower(path[strings.LastIndexAny(path, `\/`)+1:])
	name = strings.TrimSuffix(name, ".exe")
	return name == "powershell" || name == "pwsh"
}

// writeScript writes command to a temporary file the wrapper sources.
func (s shell) writeScript(command string) (string, error) {
	ext := ".sh"
	var data []byte
	if s.powershell() {
		// Windows PowerShell reads BOM-less scripts in the ANSI code page.
		ext, data = ".ps1", []byte("\xef\xbb\xbf")
	}
	data = append(data, command...)
	if !strings.HasSuffix(command, "\n") {
		data = append(data, '\n')
	}
	f, err := os.CreateTemp("", "fleet-cmd-*"+ext)
	if err != nil {
		return "", err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), f.Close()
}

func encodePS(script string) string {
	u := utf16.Encode([]rune(script))
	b := make([]byte, 2*len(u))
	for i, c := range u {
		b[2*i], b[2*i+1] = byte(c), byte(c>>8)
	}
	return base64.StdEncoding.EncodeToString(b)
}

// loginEnv asks a login shell for its environment, which picks up PATH
// additions from profile files (rustup, nvm, Homebrew and so on).
func loginEnv(ctx context.Context, sh shell, self string) ([]string, error) {
	if sh.powershell() || self == "" {
		return nil, errors.New("not supported")
	}
	f, err := os.CreateTemp("", "fleet-env-*")
	if err != nil {
		return nil, err
	}
	f.Close()
	defer os.Remove(f.Name())
	cmd := exec.CommandContext(ctx, sh.Path, "-l", "-c", `"$FLEET_SELF" `+EnvDumpCommand+` "$FLEET_STATE"`)
	cmd.Env = append(os.Environ(), envSelf+"="+self, envState+"="+f.Name())
	if home, err := os.UserHomeDir(); err == nil {
		cmd.Dir = home
	}
	setProcAttrs(cmd)
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(f.Name())
	if err != nil {
		return nil, err
	}
	_, env, err := parseDump(b)
	return env, err
}
