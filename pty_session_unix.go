//go:build !windows
// +build !windows

// File: pty_session_unix.go
// The environment of a macOS/Linux PTY session child
// (pty_session_manager_unix.go).
package main

import "strings"

// ensurePTYTerm guarantees a TERM entry in a PTY child's environment. TUI/curses
// agents (agy/antigravity) read TERM to select their rendering; when the tray/
// desktop app is launched outside a terminal the inherited environment often has
// no TERM, so such an agent sees it unset and aborts even though a real PTY was
// allocated. A caller-supplied TERM (including an intentional TERM=dumb) is left
// untouched; only a missing one is defaulted to xterm-256color.
func ensurePTYTerm(env []string) []string {
	for _, e := range env {
		if strings.HasPrefix(e, "TERM=") {
			return env
		}
	}
	return append(env, "TERM=xterm-256color")
}
