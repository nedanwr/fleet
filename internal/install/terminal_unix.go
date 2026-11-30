//go:build !windows

package install

import (
	"io"
	"os"
)

func openTerminal() (io.ReadCloser, io.WriteCloser, error) {
	f, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return nil, nil, err
	}
	return f, nopCloser{f}, nil
}

// nopCloser lets one file serve as reader and writer with a single Close.
type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }
