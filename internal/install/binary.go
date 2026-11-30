package install

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
)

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
// moved aside first.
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
	if runtime.GOOS == "windows" {
		old := dst + ".old"
		os.Remove(old) //nolint:errcheck // left by an earlier upgrade, or absent
		if err := os.Rename(dst, old); err != nil && !errors.Is(err, os.ErrNotExist) {
			os.Remove(tmp)
			return false, fmt.Errorf("moving the old binary aside: %w", err)
		}
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return false, err
	}
	return true, nil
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
