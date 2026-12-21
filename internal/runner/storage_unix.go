//go:build !windows

package runner

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// final returns the directory dir names, with its links resolved. The OS
// resolves dir first: EvalSymlinks drops a .. without searching what
// precedes it.
func final(dir string) (string, error) {
	if _, err := os.Stat(dir); err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(dir)
}

// list calls f for up to 256 more entries of d, the open directory r, each
// described through r rather than by path. (ReadDir on a File in a Root
// would describe them too, but stop at the first it cannot.)
func list(r *os.Root, d *os.File, f func(name string, fi fs.FileInfo, err error)) error {
	names, err := d.Readdirnames(256)
	for _, name := range names {
		fi, err := r.Lstat(name)
		f(name, fi, err)
	}
	return err
}

// usage returns the space fi takes on disk, its device, an ID for a file
// with several hard links (zero otherwise), and whether it is a link not to
// descend into, which Lstat already reports as a non-directory.
func usage(fi fs.FileInfo) (size, dev uint64, id [2]uint64, link bool) {
	st := fi.Sys().(*syscall.Stat_t)
	if st.Nlink > 1 && !fi.IsDir() {
		id = [2]uint64{uint64(st.Dev), st.Ino}
	}
	return uint64(st.Blocks) * 512, uint64(st.Dev), id, false
}
