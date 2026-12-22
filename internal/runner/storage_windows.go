package runner

import (
	"io/fs"
	"os"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

// final returns the directory dir names, with its links and junctions
// resolved.
func final(dir string) (string, error) {
	f, err := os.Open(dir)
	if err != nil {
		return "", err
	}
	defer f.Close()
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetFinalPathNameByHandle(windows.Handle(f.Fd()), &buf[0], uint32(len(buf)), 0)
	if err != nil {
		return "", err
	}
	p := windows.UTF16ToString(buf[:n])
	if share, ok := strings.CutPrefix(p, `\\?\UNC\`); ok {
		return `\\` + share, nil
	}
	return strings.TrimPrefix(p, `\\?\`), nil
}

// list calls f for up to 256 more entries of d, with the details Windows
// lists through d's handle.
func list(_ *os.Root, d *os.File, f func(name string, fi fs.FileInfo, err error)) error {
	des, err := d.ReadDir(256)
	for _, de := range des {
		fi, err := de.Info()
		f(de.Name(), fi, err)
	}
	return err
}

// usage returns fi's length and whether it is a reparse point (a link,
// junction, folder mount or cloud placeholder), which is not counted or
// descended into. Windows needs no device: reparse points are the only way
// off the volume.
func usage(fi fs.FileInfo) (size, dev uint64, id [2]uint64, link bool) {
	a := fi.Sys().(*syscall.Win32FileAttributeData)
	return uint64(fi.Size()), 0, id, a.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0
}
