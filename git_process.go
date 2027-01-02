// File: git_process.go
// -----------------------------------------------------------------------------
// A process that was written down as a git of ours, and is ended only when it runs git.
// The PID and the start time say that it is the recorded process (probeRecordedProcess),
// and its program says what it is.
// -----------------------------------------------------------------------------

package main

import "strings"

// gitProbe is what a live recorded process, whose program is called name, is to us: ours
// when that is git, and not ours, like one that is gone, when it is anything else. One
// whose name cannot be read (err) is unknown, and is not ended.
func gitProbe(name string, err error) processProbeResult {
	switch {
	case err != nil || name == "":
		return processUnknown
	case strings.EqualFold(name, "git") || strings.EqualFold(name, "git.exe"):
		return processOurs
	}
	return processGone
}
