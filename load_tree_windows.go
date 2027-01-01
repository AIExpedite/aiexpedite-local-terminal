//go:build windows

// File: load_tree_windows.go
// -----------------------------------------------------------------------------
// The processes of each session on Windows: everything in its Job Object
// (process_ownership_windows.go). A process that broke away from the job is not
// in the list, so neither its memory nor its leftovers are seen here.
// -----------------------------------------------------------------------------

package main

// jobTreeMembers answers, by recorded PID, the processes in that one's job.
// A record without a readable job is missing from the answer.
//
// THE CALLER HOLDS THE LEDGER'S LOCK: releaseJobLocked closes these handles
// under it, and Windows may give a closed handle's value to another object.
func jobTreeMembers(recorded []ledgerProcess, jobs map[int]uintptr) map[int][]int {
	members := make(map[int][]int, len(recorded))
	for _, p := range recorded {
		job := jobs[p.PID]
		if job == 0 {
			continue
		}
		if pids, err := jobProcessIDs(job); err == nil {
			members[p.PID] = pids
		}
	}
	return members
}

// groupTreeMembers is Unix-only (process groups); Windows uses Job Objects.
func groupTreeMembers(recorded []ledgerProcess) map[int][]int { return nil }
