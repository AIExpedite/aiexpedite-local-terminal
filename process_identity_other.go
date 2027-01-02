//go:build !windows && !linux && !darwin

// File: process_identity_other.go
// Platforms without a start-time reader: no process can be identified, so a
// session is never certified reaped here (every recorded PID reads unknown).

package main

import "errors"

func processStartToken(pid int) (string, error) {
	return "", errors.New("process start time unavailable on this platform")
}

func processProgram(pid int) (string, error) {
	return "", errors.New("process name unavailable on this platform")
}

// processStartTokenErrGone never proves a PID gone where no process can be read.
func processStartTokenErrGone(err error) bool {
	return false
}

func probeRecordedProcess(rec ledgerProcess) processProbeResult {
	return processUnknown
}

func probeRecordedDescendants(rec ledgerProcess) processProbeResult {
	return processUnknown
}
