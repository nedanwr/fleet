// Command fleet-node runs on every machine in the fleet. It starts as a
// root/SYSTEM supervisor and spawns an unprivileged worker that holds the
// connection to the plane.
package main

import (
	"fmt"
	"os"

	"github.com/nedanwr/fleet/internal/version"
)

const usage = `fleet-node: the Fleet node

Usage:
  fleet-node <command>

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
		fmt.Printf("fleet-node %s\n", version.Get())
		return 0
	case "help", "--help", "-h":
		fmt.Print(usage)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "fleet-node: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}
