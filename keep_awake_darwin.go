//go:build darwin
// +build darwin

// File: keep_awake_darwin.go
// -----------------------------------------------------------------------------
// macOS keep-awake (keep_awake.go): a `caffeinate -i -s -w <agent pid>` child.
//
// `-i` holds a PreventUserIdleSystemSleep assertion (idle sleep only: the
// display may sleep, a closed lid still sleeps). `-s` adds PreventSystemSleep,
// which macOS honours only on AC power: a plugged-in Mac then stays up even
// where idle-sleep rules alone would let it drop into Power Nap's dark wakes;
// on battery it does nothing. Neither refuses a sleep the person asks for.
// `-w` makes caffeinate exit on its own when this agent's process does, so a
// crashed agent never leaves the computer awake. No cgo, the same as
// presence_darwin.go.
// -----------------------------------------------------------------------------

package main

import (
	"os"
	"os/exec"
	"strconv"
)

// caffeinateCommand builds the child. A var so tests replace the binary.
var caffeinateCommand = func(agentPID int) *exec.Cmd {
	return exec.Command("caffeinate", "-i", "-s", "-w", strconv.Itoa(agentPID))
}

func acquirePlatformKeepAwake(onLost func(error)) (func(), error) {
	return holdWhileChildRuns(caffeinateCommand(os.Getpid()), onLost)
}
