//go:build !windows

package main

// The app's local endpoint for its sessions on macOS and Linux
// (session_endpoint.go): a Unix socket in the app's config directory, mode
// 0600, so only the person's own processes can connect. The peer's process id
// and user come from the kernel's record of the connection
// (socketPeerProcess), never from what the caller writes.

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"
)

// sessionEndpointSocketName is short on purpose: a socket path has to fit in
// 104 bytes on macOS, config directory included. The name is the one the
// endpoint had when `sessions` was its only command.
const sessionEndpointSocketName = "sessions.sock"

// sessionEndpointAddress is where the running app listens and where a
// session's commands (`aiexpedite sessions`, `aiexpedite mcp`) connect.
func sessionEndpointAddress() string {
	return filepath.Join(GetConfigDir(), sessionEndpointSocketName)
}

// errSessionEndpointInUse: another running app answers on the socket.
var errSessionEndpointInUse = errors.New("another AI Expedite app is already listening")

type unixSessionEndpointListener struct {
	listener *net.UnixListener
}

// listenSessionEndpoint opens the socket at address. A socket file left by an
// app that is gone is replaced; one that still answers belongs to another
// running app (Linux has no single-instance guard) and is left alone.
func listenSessionEndpoint(address string) (sessionEndpointListener, error) {
	if err := os.MkdirAll(filepath.Dir(address), 0o700); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(address); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("%s exists and is not a socket", sessionEndpointSocketName)
		}
		if conn, err := net.DialTimeout("unix", address, time.Second); err == nil {
			_ = conn.Close()
			return nil, errSessionEndpointInUse
		}
		if err := os.Remove(address); err != nil {
			return nil, err
		}
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: address, Net: "unix"})
	if err != nil {
		return nil, err
	}
	// The directory is the person's own; the mode says so for the socket too.
	// A caller that got in before this line is still checked by user id.
	if err := os.Chmod(address, 0o600); err != nil {
		_ = listener.Close()
		return nil, err
	}
	return &unixSessionEndpointListener{listener: listener}, nil
}

func (l *unixSessionEndpointListener) Accept() (sessionEndpointConn, error) {
	conn, err := l.listener.AcceptUnix()
	if err != nil {
		return nil, err
	}
	return &unixSessionEndpointConn{UnixConn: conn}, nil
}

// Close stops listening and removes the socket file.
func (l *unixSessionEndpointListener) Close() error {
	return l.listener.Close()
}

type unixSessionEndpointConn struct {
	*net.UnixConn
}

// PeerPID is the connecting process, from the kernel. A connection of another
// user is refused here, whatever the socket's mode let through.
func (c *unixSessionEndpointConn) PeerPID() (int, error) {
	raw, err := c.UnixConn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var pid, uid int
	var peerErr error
	if err := raw.Control(func(fd uintptr) {
		pid, uid, peerErr = socketPeerProcess(int(fd))
	}); err != nil {
		return 0, err
	}
	if peerErr != nil {
		return 0, peerErr
	}
	if uid != os.Getuid() {
		return 0, errors.New("the caller is another user")
	}
	if pid <= 0 {
		return 0, errors.New("the caller's process is unknown")
	}
	return pid, nil
}

// dialSessionEndpoint connects a caller to the running app.
func dialSessionEndpoint(address string, timeout time.Duration) (io.ReadWriteCloser, error) {
	return net.DialTimeout("unix", address, timeout)
}
