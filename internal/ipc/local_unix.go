//go:build !windows

package ipc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/tailscale/peercred"
)

// Listen listens on the Unix socket at addr, replacing a stale socket from an
// earlier run. The socket gets mode 0660 and, if a.GID is set, that group.
func Listen(addr string, a Access) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(addr), 0o755); err != nil {
		return nil, err
	}
	if c, err := net.DialTimeout("unix", addr, time.Second); err == nil {
		c.Close()
		return nil, fmt.Errorf("ipc: %s is already being served", addr)
	}
	if err := os.Remove(addr); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ln, err := net.Listen("unix", addr)
	if err != nil {
		return nil, err
	}
	if a.GID >= 0 {
		if err := os.Chown(addr, -1, a.GID); err != nil {
			ln.Close()
			return nil, fmt.Errorf("ipc: chown %s: %w", addr, err)
		}
	}
	if err := os.Chmod(addr, 0o660); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

// Dial connects to the socket at addr.
func Dial(ctx context.Context, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", addr)
}

// PeerOf asks the kernel who is on the other end of c.
func PeerOf(c net.Conn) (Peer, error) {
	cr, err := peercred.Get(c)
	if err != nil {
		return Peer{}, fmt.Errorf("ipc: peer credentials: %w", err)
	}
	uid, ok := cr.UserID()
	if !ok {
		return Peer{}, errors.New("ipc: peer credentials carry no uid")
	}
	pid, _ := cr.PID()
	return Peer{UserID: uid, PID: pid, Admin: uid == "0"}, nil
}
