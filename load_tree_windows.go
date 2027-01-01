//go:build windows

// File: load_tree_windows.go
// -----------------------------------------------------------------------------
// The processes of each session on Windows: everything in its Job Object
// (process_ownership_windows.go). The job is read by its handle, so whoever has
// the recorded PID now is never taken for the session's. A process that broke
// away from the job is not in the list, so neither its memory nor its leftovers
// are seen here.
// -----------------------------------------------------------------------------

package main

// jobTreeMembers answers, by recorded process, the processes in its own job.
// A record without a readable job is missing from the answer.
//
// THE CALLER HOLDS THE LEDGER'S LOCK: releaseJobLocked closes these handles
// under it, and Windows may give a closed handle's value to another object.
func jobTreeMembers(owned []ownedSessionProcess) map[ledgerProcess][]int {
	members := make(map[ledgerProcess][]int, len(owned))
	for _, o := range owned {
		if o.Job == 0 {
			continue
		}
		if pids, err := jobProcessIDs(o.Job); err == nil {
			members[o.Process] = pids
		}
	}
	return members
}

// processTrees answers the tree of each recorded process, in their order, from
// what jobTreeMembers read. Call it without the ledger's lock.
func (l *spawnLedger) processTrees(owned []ownedSessionProcess, jobs map[ledgerProcess][]int, _ map[ledgerProcess]bool) []processTree {
	trees := make([]processTree, len(owned))
	for i, o := range owned {
		if pids, read := jobs[o.Process]; read {
			trees[i] = processTree{PIDs: pids, Known: true}
		} else {
			trees[i] = l.treeAlone(o.Process)
		}
	}
	return trees
}
