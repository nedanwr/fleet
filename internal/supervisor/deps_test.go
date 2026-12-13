package supervisor

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// allowedDeps are the only non-standard packages the supervisor may link,
// on any platform. It runs as root or SYSTEM, so it stays small: no
// WebSocket, HTTP, Tailscale or database code, and none of the worker's.
var allowedDeps = map[string]bool{
	"github.com/nedanwr/fleet/internal/gateway":   true,
	"github.com/nedanwr/fleet/internal/install":   true,
	"github.com/nedanwr/fleet/internal/ipc":       true,
	"github.com/nedanwr/fleet/internal/keys":      true,
	"github.com/nedanwr/fleet/internal/nodestate": true,
	"github.com/nedanwr/fleet/internal/planesvc":  true,
	"github.com/nedanwr/fleet/internal/proto":     true,
	"github.com/nedanwr/fleet/internal/release":   true,
	"github.com/nedanwr/fleet/internal/version":   true,
	"github.com/tailscale/peercred":               true,
	"github.com/tailscale/go-winio":               true,
	"golang.org/x/sys":                            true,
}

// forbiddenStd are standard packages the supervisor must not link.
var forbiddenStd = []string{"net/http", "crypto/tls", "net/rpc", "plugin"}

func TestDependencies(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go list")
	}
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go tool not found")
	}
	for _, goos := range []string{"linux", "darwin", "windows"} {
		cmd := exec.Command(gobin, "list", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}{{else}}std:{{.ImportPath}}{{end}}", ".")
		cmd.Env = append(os.Environ(), "GOOS="+goos, "CGO_ENABLED=0")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("go list for %s: %v", goos, err)
		}
		for _, pkg := range strings.Fields(string(out)) {
			if std, ok := strings.CutPrefix(pkg, "std:"); ok {
				for _, bad := range forbiddenStd {
					if std == bad {
						t.Errorf("%s: the supervisor links %s", goos, std)
					}
				}
				continue
			}
			if pkg == "github.com/nedanwr/fleet/internal/supervisor" || allowed(pkg) {
				continue
			}
			t.Errorf("%s: the supervisor links %s; keep it out, or review it and add it to allowedDeps", goos, pkg)
		}
	}
}

func allowed(pkg string) bool {
	for p := range allowedDeps {
		if pkg == p || strings.HasPrefix(pkg, p+"/") {
			return true
		}
	}
	return false
}
