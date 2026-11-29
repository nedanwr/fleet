package node

import (
	"bufio"
	"bytes"
	"context"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nedanwr/fleet/internal/gateway"
	"github.com/nedanwr/fleet/internal/proto"
	"github.com/nedanwr/fleet/internal/version"
)

// CollectProfile describes this machine: OS and version, toolchains, package
// managers and running services. It runs a few short commands, so it takes
// up to a few seconds.
func CollectProfile() gateway.Profile {
	host, _ := os.Hostname()
	p := gateway.Profile{
		Hostname:  host,
		OS:        runtime.GOOS,
		Arch:      runtime.GOARCH,
		OSVersion: osVersion(),
		Kernel:    kernel(),
		CPUs:      runtime.NumCPU(),
		Software:  version.Version,
		Protocol:  proto.Version,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	wg.Go(func() { p.Toolchains = toolchains(ctx) })
	wg.Go(func() { p.Services = services(ctx) })
	p.PackageManagers = packageManagers()
	wg.Wait()
	return p
}

var packageManagerNames = []string{
	"apt", "dnf", "yum", "zypper", "pacman", "apk", "nix", "snap", "flatpak",
	"brew", "port", "winget", "choco", "scoop",
}

func packageManagers() []string {
	var out []string
	for _, n := range packageManagerNames {
		if _, err := exec.LookPath(n); err == nil {
			out = append(out, n)
		}
	}
	return out
}

// toolchainProbes maps a toolchain to the command that prints its version.
var toolchainProbes = map[string][]string{
	"go":      {"go", "version"},
	"node":    {"node", "--version"},
	"npm":     {"npm", "--version"},
	"pnpm":    {"pnpm", "--version"},
	"yarn":    {"yarn", "--version"},
	"bun":     {"bun", "--version"},
	"deno":    {"deno", "--version"},
	"python":  {"python3", "--version"},
	"ruby":    {"ruby", "--version"},
	"rust":    {"rustc", "--version"},
	"cargo":   {"cargo", "--version"},
	"java":    {"java", "-version"},
	"dotnet":  {"dotnet", "--version"},
	"gcc":     {"gcc", "--version"},
	"clang":   {"clang", "--version"},
	"make":    {"make", "--version"},
	"cmake":   {"cmake", "--version"},
	"zig":     {"zig", "version"},
	"php":     {"php", "--version"},
	"git":     {"git", "--version"},
	"docker":  {"docker", "--version"},
	"podman":  {"podman", "--version"},
	"kubectl": {"kubectl", "version", "--client"},
}

var versionRE = regexp.MustCompile(`\d+\.\d+(?:\.\d+)?`)

func toolchains(ctx context.Context) map[string]string {
	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		out = map[string]string{}
	)
	for name, argv := range toolchainProbes {
		if runtime.GOOS == "windows" && name == "python" {
			argv = []string{"python", "--version"}
		}
		path, err := exec.LookPath(argv[0])
		if err != nil {
			continue
		}
		wg.Go(func() {
			cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(cctx, path, argv[1:]...)
			hideWindow(cmd)
			b, _ := cmd.CombinedOutput()
			if v := versionRE.Find(b); v != nil {
				mu.Lock()
				out[name] = string(v)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(out) == 0 {
		return nil
	}
	return out
}

// maxServices bounds the service list so a busy machine's profile stays
// small.
const maxServices = 100

func services(ctx context.Context) []string {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "linux":
		if _, err := exec.LookPath("systemctl"); err != nil {
			return nil
		}
		cmd = exec.CommandContext(ctx, "systemctl", "list-units", "--type=service", "--state=running",
			"--no-legend", "--plain", "--no-pager")
	case "windows":
		cmd = exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command",
			"Get-Service | Where-Object Status -eq Running | ForEach-Object Name")
		hideWindow(cmd)
	default:
		return nil
	}
	b, err := cmd.Output()
	if err != nil {
		return nil
	}
	var out []string
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 0 {
			continue
		}
		out = append(out, strings.TrimSuffix(f[0], ".service"))
	}
	slices.Sort(out)
	if len(out) > maxServices {
		out = out[:maxServices]
	}
	return out
}

func osVersion() string {
	switch runtime.GOOS {
	case "linux":
		b, err := os.ReadFile("/etc/os-release")
		if err != nil {
			return ""
		}
		for line := range strings.Lines(string(b)) {
			if v, ok := strings.CutPrefix(strings.TrimSpace(line), "PRETTY_NAME="); ok {
				return strings.Trim(v, `"'`)
			}
		}
	case "darwin":
		b, err := exec.Command("sw_vers", "-productVersion").Output()
		if err == nil {
			return "macOS " + strings.TrimSpace(string(b))
		}
	case "windows":
		return windowsVersion()
	}
	return ""
}
