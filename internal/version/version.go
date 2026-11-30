// Package version reports build information for Fleet binaries.
package version

import (
	"fmt"
	"runtime"
	"runtime/debug"

	"github.com/nedanwr/fleet/internal/proto"
)

// Version is the release version, set at link time:
//
//	-ldflags "-X github.com/nedanwr/fleet/internal/version.Version=v0.1.0-beta.1"
var Version = "dev"

// Info describes one build of a Fleet binary.
type Info struct {
	Version  string
	Commit   string // VCS revision, "unknown" outside a git checkout
	Dirty    bool   // working tree had uncommitted changes at build time
	Protocol uint16 // highest wire protocol version this build speaks
	Go       string
	OS       string
	Arch     string
}

// Get returns the build information of the running binary.
func Get() Info {
	info := Info{
		Version:  Version,
		Commit:   "unknown",
		Protocol: proto.Version,
		Go:       runtime.Version(),
		OS:       runtime.GOOS,
		Arch:     runtime.GOARCH,
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				info.Commit = s.Value
			case "vcs.modified":
				info.Dirty = s.Value == "true"
			}
		}
	}
	return info
}

// String formats the info as a single line for `--version` output.
func (i Info) String() string {
	commit := i.Commit
	if len(commit) > 12 {
		commit = commit[:12]
	}
	if i.Dirty {
		commit += "-dirty"
	}
	return fmt.Sprintf("%s (commit %s, protocol v%d, %s, %s/%s)",
		i.Version, commit, i.Protocol, i.Go, i.OS, i.Arch)
}
