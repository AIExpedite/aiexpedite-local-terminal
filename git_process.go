// File: git_process.go
// -----------------------------------------------------------------------------
// A process that was written down as a git of ours, and is ended only when it runs git.
// The PID and the start time say that it is the recorded process (probeRecordedProcess),
// and its program says what it is.
// -----------------------------------------------------------------------------

package main

// isGitProgramName reports whether a process with the program name is a git.
func isGitProgramName(name string) bool { return cliSessionProcessName(name) == "git" }

// gitProbe is what a live recorded process, whose program is called name, is to us: ours
// when that is git, and not ours, like one that is gone, when it is anything else. One
// whose name cannot be read (err) is unknown, and is not ended.
func gitProbe(name string, err error) processProbeResult {
	switch {
	case err != nil || name == "":
		return processUnknown
	case isGitProgramName(name):
		return processOurs
	}
	return processGone
}
