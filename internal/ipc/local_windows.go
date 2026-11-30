package ipc

import (
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/tailscale/go-winio"
	"golang.org/x/sys/windows"
)

// Listen creates the named pipe addr (\\.\pipe\name). Only SYSTEM, the
// Administrators group and a.SID may open it.
func Listen(addr string, a Access) (net.Listener, error) {
	sddl := "D:P(A;;GA;;;SY)(A;;GA;;;BA)"
	if a.SID != "" {
		if _, err := windows.StringToSid(a.SID); err != nil {
			return nil, fmt.Errorf("ipc: bad SID %q: %w", a.SID, err)
		}
		sddl += "(A;;GRGW;;;" + a.SID + ")"
	}
	return winio.ListenPipe(addr, &winio.PipeConfig{
		SecurityDescriptor: sddl,
		// The default of 0 makes every write wait for the reader.
		InputBufferSize:  pipeBuffer,
		OutputBufferSize: pipeBuffer,
	})
}

// pipeBuffer is the pipe's in and out buffer size, enough for a stream chunk.
const pipeBuffer = 64 << 10

// Dial connects to the named pipe addr.
func Dial(ctx context.Context, addr string) (net.Conn, error) {
	return winio.DialPipeContext(ctx, addr)
}

// PeerOf identifies the process on the client end of a pipe from its token.
func PeerOf(c net.Conn) (Peer, error) {
	fc, ok := c.(interface{ Fd() uintptr })
	if !ok {
		return Peer{}, errors.New("ipc: not a named pipe connection")
	}
	var pid uint32
	if err := windows.GetNamedPipeClientProcessId(windows.Handle(fc.Fd()), &pid); err != nil {
		return Peer{}, fmt.Errorf("ipc: client process: %w", err)
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return Peer{}, fmt.Errorf("ipc: open client process: %w", err)
	}
	defer windows.CloseHandle(h)
	var tok windows.Token
	if err := windows.OpenProcessToken(h, windows.TOKEN_QUERY, &tok); err != nil {
		return Peer{}, fmt.Errorf("ipc: client token: %w", err)
	}
	defer tok.Close()
	tu, err := tok.GetTokenUser()
	if err != nil {
		return Peer{}, fmt.Errorf("ipc: client user: %w", err)
	}
	sid := tu.User.Sid.String()
	admin := sid == "S-1-5-18" || tok.IsElevated()
	return Peer{UserID: sid, PID: int(pid), Admin: admin}, nil
}
