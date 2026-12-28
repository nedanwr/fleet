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
	"unicode/utf8"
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

// psPrelude makes PowerShell keep going after errors and write UTF-8
// without colour codes, which PowerShell 7 adds to errors.
const psPrelude = `$ErrorActionPreference = 'Continue'
try { [Console]::OutputEncoding = [System.Text.Encoding]::UTF8 } catch {}
$OutputEncoding = [System.Text.Encoding]::UTF8
$ProgressPreference = 'SilentlyContinue'
if ($PSStyle) { $PSStyle.OutputRendering = 'PlainText' }
`

// psOK follows the command and records whether its last statement
// succeeded: $? is lost once a dot-sourced script returns. A native program
// that writes to a redirected stderr clears $? even when it exits 0; only
// its exit code counts, if the last statement ran it: the newest error's
// command is then, at every level, inside the last statement of its block.
// The user's last statement is third from the end, before the two here. The
// ; keeps an unfinished last line from taking this in.
const psOK = `;$__fleet_ok = $?
if (-not $__fleet_ok -and $Error.Count -and $Error[0].FullyQualifiedErrorId -in 'NativeCommandError', 'NativeCommandErrorMessage') {
  $__fleet_i = $Error[0].InvocationInfo
  $__fleet_t = $MyInvocation.MyCommand.ScriptBlock.Ast.EndBlock
  $__fleet_p = $__fleet_t.Find({ param($n) $n -is [Management.Automation.Language.CommandAst] -and
    $n.Extent.StartLineNumber -eq $__fleet_i.ScriptLineNumber -and $n.Extent.StartColumnNumber -eq $__fleet_i.OffsetInLine }, $true)
  $__fleet_ok = $__fleet_p -and "$($__fleet_i.ScriptName)" -eq "$($__fleet_p.Extent.File)"
  for (; $__fleet_ok -and $__fleet_p -ne $__fleet_t; $__fleet_p = $__fleet_p.Parent) {
    $__fleet_b = $__fleet_p.Parent
    if ($__fleet_b -is [Management.Automation.Language.StatementBlockAst] -or $__fleet_b -is [Management.Automation.Language.NamedBlockAst]) {
      $__fleet_ok = $__fleet_p -eq $__fleet_b.Statements[$__fleet_b.Statements.Count - $(if ($__fleet_b -eq $__fleet_t) { 3 } else { 1 })]
    }
  }
}
`

// psRun runs the command that the expression text yields and exits with a
// native program's exit code, else 1 if the last statement failed or the
// command threw. after runs in its finally block. The command is parsed on its
// own, so it cannot reach into the code around it, and under a name, which
// errors give as their location. It becomes a function because Write-Error
// names an unnamed script block by its whole text.
//
// It sets the exit code without exit, which would discard a table PowerShell
// still holds back to work out its column widths.
func psRun(text, after string) string {
	return psPrelude + `$global:LASTEXITCODE = 0
$__fleet_ok = $true
try {
  $__fleet_e = $null
  $__fleet_a = [Management.Automation.Language.Parser]::ParseInput(` + text + `, 'command', [ref]$null, [ref]$__fleet_e)
  if ($__fleet_e) { throw [Management.Automation.ParseException]::new($__fleet_e) }
  Set-Item function:__fleet_command $__fleet_a.GetScriptBlock()
  . __fleet_command
} catch {
  $__fleet_ok = $false
  [Console]::Error.WriteLine(($_ | Out-String))
} finally {
  $__fleet_rc = $global:LASTEXITCODE
  if ($null -eq $__fleet_rc) { $__fleet_rc = 0 }
  if ($__fleet_rc -eq 0 -and -not $__fleet_ok) { $__fleet_rc = 1 }
` + after + `}
$host.SetShouldExit($__fleet_rc)
`
}

var psWrapper = psRun("[IO.File]::ReadAllText($env:FLEET_SCRIPT)", `  if ($env:FLEET_SELF) {
    & $env:FLEET_SELF `+EnvDumpCommand+` $env:FLEET_STATE (Get-Location -PSProvider FileSystem).ProviderPath *> $null
  }
`)

// psDecode starts the text of an elevated command, which is passed as base64.
const psDecode = `[Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('`

// wrapped returns the argv that runs the command file named by
// $FLEET_SCRIPT and records state on exit.
func (s shell) wrapped() []string {
	if s.powershell() {
		return slices.Concat([]string{s.Path}, psFlags, []string{psWrapper})
	}
	return []string{s.Path, "-c", posixWrapper}
}

// -Command, not -EncodedCommand: with that, Windows PowerShell writes its
// errors to a redirected stderr as CLIXML.
var psFlags = []string{"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command"}

// direct returns the argv that runs command as the wrapper does, without
// state capture, for the supervisor to run elevated.
func (s shell) direct(command string) []string {
	if s.powershell() {
		text := psDecode + base64.StdEncoding.EncodeToString([]byte(command+"\n"+psOK)) + "'))"
		return slices.Concat([]string{s.Path}, psFlags, []string{psRun(text, "")})
	}
	return []string{s.Path, "-c", command}
}

// DisplayCommand renders an elevation request's argv for an admin to
// approve. For an argv direct built for PowerShell it shows the command in
// place of the script around it: only if the program is named as a
// PowerShell and direct builds exactly that argv from the command. Anything
// else is shown as it is.
func DisplayCommand(argv []string) string {
	if n := len(psFlags); len(argv) == n+2 && isPowerShell(argv[0]) {
		_, rest, _ := strings.Cut(argv[n+1], psDecode)
		enc, _, _ := strings.Cut(rest, "'")
		b, _ := base64.StdEncoding.DecodeString(enc)
		cmd := strings.TrimSuffix(string(b), "\n"+psOK)
		// Invalid UTF-8 survives the rebuild but not PowerShell's decoding.
		if utf8.ValidString(cmd) && slices.Equal(shell{Name: "powershell", Path: argv[0]}.direct(cmd), argv) {
			argv = append(slices.Clone(argv[:n+1]), cmd)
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

// writeScript writes command to a temporary file the wrapper runs.
func (s shell) writeScript(command string) (string, error) {
	ext, data := ".sh", []byte(command)
	if !strings.HasSuffix(command, "\n") {
		data = append(data, '\n')
	}
	if s.powershell() {
		ext, data = ".ps1", append(data, psOK...)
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
