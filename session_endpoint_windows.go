//go:build windows

package main

// The app's local endpoint for its sessions on Windows (session_endpoint.go):
// a named pipe that only the current user may open. Pipes live in one
// namespace for the whole computer, not in a folder, so the name carries a
// hash of the app's config directory: one pipe per person and release
// channel. The client's process id comes from the pipe
// (GetNamedPipeClientProcessId), never from what the caller writes.
//
// Built on golang.org/x/sys/windows alone. Each caller gets a pipe instance of
// its own; the handles are synchronous, and closing one ends its pending read
// (os.File cancels a pipe's I/O on Close), which is how every wait here ends.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	sessionEndpointPipePrefix = `\\.\pipe\aiexpedite-sessions-`
	sessionEndpointPipeBuffer = 64 * 1024

	// CreateNamedPipe modes golang.org/x/sys/windows does not name.
	pipeWaitMode            = 0x00000000 // PIPE_WAIT
	pipeRejectRemoteClients = 0x00000008 // PIPE_REJECT_REMOTE_CLIENTS
)

// sessionEndpointAddress is where the running app listens and where a
// session's commands (`aiexpedite sessions`, `aiexpedite mcp`) connect.
func sessionEndpointAddress() string {
	sum := sha256.Sum256([]byte(strings.ToLower(GetConfigDir())))
	return sessionEndpointPipePrefix + hex.EncodeToString(sum[:12])
}

// currentUserSID is the user this process runs as.
func currentUserSID() (*windows.SID, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	return user.User.Sid, nil
}

type windowsSessionEndpointListener struct {
	address  string
	name     *uint16
	security *windows.SecurityAttributes

	mu sync.Mutex
	// pending is the instance waiting for its client, 0 while there is none.
	pending windows.Handle
	closed  atomic.Bool
	// done closes when Accept has seen the close and given its instance up.
	done     chan struct{}
	doneOnce sync.Once
}

// listenSessionEndpoint creates the pipe at address, for the current user only:
// a protected access list with one entry, and no remote clients. It must be the
// FIRST instance of that name, so a pipe somebody else already made under it is
// an error, never something to share.
func listenSessionEndpoint(address string) (sessionEndpointListener, error) {
	name, err := windows.UTF16PtrFromString(address)
	if err != nil {
		return nil, err
	}
	sid, err := currentUserSID()
	if err != nil {
		return nil, err
	}
	descriptor, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;" + sid.String() + ")")
	if err != nil {
		return nil, err
	}
	security := &windows.SecurityAttributes{SecurityDescriptor: descriptor}
	security.Length = uint32(unsafe.Sizeof(*security))
	l := &windowsSessionEndpointListener{
		address:  address,
		name:     name,
		security: security,
		done:     make(chan struct{}),
	}
	first, err := l.newInstance(true)
	if err != nil {
		return nil, err
	}
	l.pending = first
	return l, nil
}

func (l *windowsSessionEndpointListener) newInstance(first bool) (windows.Handle, error) {
	flags := uint32(windows.PIPE_ACCESS_DUPLEX)
	if first {
		flags |= windows.FILE_FLAG_FIRST_PIPE_INSTANCE
	}
	return windows.CreateNamedPipe(l.name, flags,
		windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|pipeWaitMode|pipeRejectRemoteClients,
		windows.PIPE_UNLIMITED_INSTANCES, sessionEndpointPipeBuffer, sessionEndpointPipeBuffer, 0, l.security)
}

// takePending hands the waiting instance to Accept, making one when the last
// client took it.
func (l *windowsSessionEndpointListener) takePending() (windows.Handle, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.pending != 0 {
		h := l.pending
		l.pending = 0
		return h, nil
	}
	return l.newInstance(false)
}

// finish gives up the instance nobody will accept and marks the listener done.
func (l *windowsSessionEndpointListener) finish() {
	l.doneOnce.Do(func() {
		l.mu.Lock()
		if l.pending != 0 {
			_ = windows.CloseHandle(l.pending)
			l.pending = 0
		}
		l.mu.Unlock()
		close(l.done)
	})
}

// Accept waits for the next caller. The next instance exists before this one
// is handed on, so the name never disappears between two callers.
func (l *windowsSessionEndpointListener) Accept() (sessionEndpointConn, error) {
	for {
		if l.closed.Load() {
			l.finish()
			return nil, net.ErrClosed
		}
		h, err := l.takePending()
		if err != nil {
			l.finish()
			return nil, err
		}
		err = windows.ConnectNamedPipe(h, nil)
		if l.closed.Load() {
			_ = windows.CloseHandle(h)
			l.finish()
			return nil, net.ErrClosed
		}
		if err != nil && !errors.Is(err, windows.ERROR_PIPE_CONNECTED) {
			if errors.Is(err, windows.ERROR_NO_DATA) && windows.DisconnectNamedPipe(h) == nil {
				// The client connected and left before we looked. The same
				// instance waits for the next one: closing it first would
				// leave the name free for a moment, for anyone to take.
				l.mu.Lock()
				l.pending = h
				l.mu.Unlock()
				continue
			}
			_ = windows.CloseHandle(h)
			if errors.Is(err, windows.ERROR_NO_DATA) {
				continue
			}
			l.finish()
			return nil, err
		}
		// A failure here is not lost: with nothing pending, the next Accept
		// makes the instance itself (takePending) and reports what it gets.
		if next, err := l.newInstance(false); err == nil {
			l.mu.Lock()
			l.pending = next
			l.mu.Unlock()
		}
		return &windowsSessionEndpointConn{File: os.NewFile(uintptr(h), l.address), handle: h}, nil
	}
}

// Close stops listening. Accept may be waiting in ConnectNamedPipe, which
// nothing but a client ends on a synchronous handle: so Close connects as one,
// until Accept has seen it.
func (l *windowsSessionEndpointListener) Close() error {
	if l.closed.Swap(true) {
		return nil
	}
	for attempt := 0; attempt < 50; attempt++ {
		if h, err := openSessionEndpointPipe(l.name); err == nil {
			_ = windows.CloseHandle(h)
		}
		select {
		case <-l.done:
			return nil
		case <-time.After(20 * time.Millisecond):
		}
	}
	// Nobody was in Accept to see the close: the waiting instance is given up
	// here, so the name is released with the listener and not at exit.
	l.finish()
	return nil
}

type windowsSessionEndpointConn struct {
	*os.File
	handle windows.Handle
}

// PeerPID is the process at the other end of the pipe, from the kernel.
func (c *windowsSessionEndpointConn) PeerPID() (int, error) {
	var pid uint32
	if err := windows.GetNamedPipeClientProcessId(c.handle, &pid); err != nil {
		return 0, err
	}
	if pid == 0 {
		return 0, errors.New("the caller's process is unknown")
	}
	return int(pid), nil
}

// openSessionEndpointPipe opens the pipe as a client. The server may identify
// the client and no more (SECURITY_IDENTIFICATION): it can never act as it.
func openSessionEndpointPipe(name *uint16) (windows.Handle, error) {
	return windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil,
		windows.OPEN_EXISTING, windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION, 0)
}

// sessionEndpointPipeIsOurs reports whether the pipe behind h was made by this
// person's own app: its owner is the current user (or, for an app started
// elevated, the Administrators group or the system). A caller writes its
// message into the pipe, so one made under the same name by somebody else's
// program is never used.
func sessionEndpointPipeIsOurs(h windows.Handle) bool {
	descriptor, err := windows.GetSecurityInfo(h, windows.SE_KERNEL_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	owner, _, err := descriptor.Owner()
	if err != nil || owner == nil {
		return false
	}
	if owner.IsWellKnown(windows.WinBuiltinAdministratorsSid) || owner.IsWellKnown(windows.WinLocalSystemSid) {
		return true
	}
	user, err := currentUserSID()
	return err == nil && owner.Equals(user)
}

// dialSessionEndpoint connects a caller to the running app. Every instance may
// be taken for a moment (ERROR_PIPE_BUSY): the next one is there shortly.
func dialSessionEndpoint(address string, timeout time.Duration) (io.ReadWriteCloser, error) {
	name, err := windows.UTF16PtrFromString(address)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(timeout)
	for {
		h, err := openSessionEndpointPipe(name)
		if err == nil {
			if !sessionEndpointPipeIsOurs(h) {
				_ = windows.CloseHandle(h)
				return nil, errors.New("the pipe belongs to another user")
			}
			return os.NewFile(uintptr(h), address), nil
		}
		if !errors.Is(err, windows.ERROR_PIPE_BUSY) || time.Now().After(deadline) {
			return nil, err
		}
		time.Sleep(20 * time.Millisecond)
	}
}
