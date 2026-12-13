package install

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/nedanwr/fleet/internal/release"
)

// Link makes the `fleet` command in bin's directory a symlink to bin, so
// users type `fleet node …` (see package fleetcmd, which this package does
// not import: the supervisor links this one and keeps its dependencies few).
// A link that already points to a Fleet binary is kept: either binary
// forwards to the other, so on a machine with both the first one installed
// keeps the name. A file or link Fleet did not make is left alone and
// reported. Link reports the link's path and whether it created it.
func Link(bin string) (string, bool, error) {
	link := filepath.Join(filepath.Dir(bin), release.Exe("fleet", runtime.GOOS))
	if fi, err := os.Lstat(link); err == nil {
		if fi.Mode()&os.ModeSymlink == 0 {
			return link, false, fmt.Errorf("%s exists and is not a link Fleet made; leaving it", link)
		}
		target, err := os.Readlink(link)
		if err != nil {
			return link, false, err
		}
		if !isFleetBinary(target) {
			return link, false, fmt.Errorf("%s links to %s, not a Fleet binary; leaving it", link, target)
		}
		if _, err := os.Stat(link); err == nil {
			return link, false, nil
		}
		// A dangling link to a removed Fleet binary: replace it.
	} else if !os.IsNotExist(err) {
		return link, false, err
	}
	// A relative target keeps the link valid if the directory moves, and
	// renaming a temporary link into place replaces a dangling one in one
	// step.
	tmp := link + ".new"
	os.Remove(tmp) //nolint:errcheck // left by an interrupted run, or absent
	if err := os.Symlink(filepath.Base(bin), tmp); err != nil {
		return link, false, err
	}
	if err := os.Rename(tmp, link); err != nil {
		os.Remove(tmp)
		return link, false, err
	}
	return link, true, nil
}

func isFleetBinary(path string) bool {
	name := strings.TrimSuffix(strings.ToLower(filepath.Base(path)), ".exe")
	return name == "fleet-node" || name == "fleet-plane"
}
