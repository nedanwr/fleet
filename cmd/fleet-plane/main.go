// Command fleet-plane is the Fleet control plane: it joins the tailnet, serves
// the dashboard and MCP endpoint, and accepts node connections.
package main

import (
	"fmt"
	"os"

	"github.com/nedanwr/fleet/internal/version"
	"github.com/nedanwr/fleet/web"
)

const usage = `fleet-plane: the Fleet control plane

Usage:
  fleet-plane <command>

Commands:
  version   Print build information
  help      Show this help
`

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	switch args[0] {
	case "version", "--version", "-v":
		ui := "none"
		if web.Built() {
			ui = "embedded"
		}
		fmt.Printf("fleet-plane %s, ui %s\n", version.Get(), ui)
		return 0
	case "help", "--help", "-h":
		fmt.Print(usage)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "fleet-plane: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}
