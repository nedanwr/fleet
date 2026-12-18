package install

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/nedanwr/fleet/internal/release"
)

// Self is this executable, with symlinks resolved. Started through a hard
// link named fleet (install.ps1 makes one where it cannot make a symlink),
// it is the Fleet binary beside it that the link is; resolved once, as an
// update by this process leaves the link the old file.
var Self = sync.OnceValues(func() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return "", err
	}
	if strings.EqualFold(filepath.Base(exe), release.Exe("fleet", runtime.GOOS)) {
		for _, name := range []string{"fleet-plane", "fleet-node"} {
			if p := filepath.Join(filepath.Dir(exe), release.Exe(name, runtime.GOOS)); same(p, exe) {
				return p, nil
			}
		}
	}
	return exe, nil
})

// SystemBinary is where the node binary is installed, so the service keeps
// working after the downloaded copy is gone: /usr/local/bin/fleet-node, or
// %ProgramFiles%\Fleet\fleet-node.exe on Windows.
func SystemBinary() string {
	if runtime.GOOS == "windows" {
		base := os.Getenv("ProgramFiles")
		if base == "" {
			base = `C:\Program Files`
		}
		return filepath.Join(base, "Fleet", "fleet-node.exe")
	}
	return "/usr/local/bin/fleet-node"
}

// Binary copies the executable at src to dst, replacing what is there. It
// reports false if src already is dst. The copy is written beside dst and
// renamed into place, so a running copy of the old binary is unaffected;
// on Windows, which cannot replace a running executable, the old one is
// moved aside first (see RemoveAside), and put back if the rename fails.
func Binary(src, dst string) (bool, error) {
	if same(src, dst) {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return false, err
	}
	in, err := os.Open(src)
	if err != nil {
		return false, err
	}
	defer in.Close()
	tmp := dst + ".new"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return false, err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return false, err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return false, err
	}
	var old string
	if moveAsideFirst {
		if old, err = moveAside(dst); err != nil {
			os.Remove(tmp)
			return false, err
		}
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		if old != "" {
			if rerr := os.Rename(old, dst); rerr != nil {
				return false, fmt.Errorf("%w; restoring the old binary failed, it is left at %s: %w", err, old, rerr)
			}
		}
		return false, err
	}
	return true, nil
}

// moveAsideFirst is set where a running executable cannot be replaced, only
// renamed: Windows. A variable so tests cover it everywhere.
var moveAsideFirst = runtime.GOOS == "windows"

// moveAside renames dst out of the way, to dst.old, or to dst.old-<n> while
// an earlier dst.old is still running and so cannot be deleted (a process
// that updated itself twice). It returns "" if there is no dst.
func moveAside(dst string) (string, error) {
	old := dst + ".old"
	if err := os.Remove(old); err != nil && !errors.Is(err, os.ErrNotExist) {
		old = fmt.Sprintf("%s.old-%d", dst, time.Now().UnixNano())
	}
	if err := os.Rename(dst, old); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("moving the old binary aside: %w", err)
	}
	return old, nil
}

// RemoveAside deletes the copies Binary moved aside next to dst, once
// nothing runs them any more. Ones still running are left for next time.
func RemoveAside(dst string) {
	old, _ := filepath.Glob(globEscape(dst) + ".old*")
	for _, p := range old {
		if isAside(p, dst) {
			os.Remove(p) //nolint:errcheck // may still be running
		}
	}
}

// isAside reports whether p is a name moveAside gives dst: dst.old or
// dst.old-<nanoseconds>.
func isAside(p, dst string) bool {
	if p == dst+".old" {
		return true
	}
	n, ok := strings.CutPrefix(p, dst+".old-")
	if !ok || n == "" {
		return false
	}
	for _, r := range n {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func globEscape(s string) string {
	if runtime.GOOS == "windows" {
		// Backslash is the path separator there, not an escape.
		return strings.NewReplacer("*", "[*]", "?", "[?]", "[", "[[]").Replace(s)
	}
	return strings.NewReplacer(`\`, `\\`, "*", `\*`, "?", `\?`, "[", `\[`).Replace(s)
}

func same(a, b string) bool {
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	if err1 != nil || err2 != nil {
		return false
	}
	if ra == rb {
		return true
	}
	fa, err1 := os.Stat(ra)
	fb, err2 := os.Stat(rb)
	return err1 == nil && err2 == nil && os.SameFile(fa, fb)
}
