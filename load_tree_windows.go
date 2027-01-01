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

// jobTreeMembers answers, by recorded PID, the processes in that one's job.
// A record without a readable job is missing from the answer.
//
// THE CALLER HOLDS THE LEDGER'S LOCK: releaseJobLocked closes these handles
// under it, and Windows may give a closed handle's value to another object.
func jobTreeMembers(owned []ownedSessionProcess) map[int][]int {
	members := make(map[int][]int, len(owned))
	for _, o := range owned {
		if o.Job == 0 {
			continue
		}
		if pids, err := jobProcessIDs(o.Job); err == nil {
			members[o.Process.PID] = pids
		}
	}
	return members
}

// processTrees answers the tree of each recorded process, in their order, from
// what jobTreeMembers read. Call it without the ledger's lock.
//
// The ledger keeps one job per PID. When two records name one PID, a kept one
// and the process that got its number, the job is the live one's.
func (l *spawnLedger) processTrees(owned []ownedSessionProcess, jobs map[int][]int, _ map[ledgerProcess]bool) []processTree {
	records := make(map[int]int, len(owned))
	for _, o := range owned {
		records[o.Process.PID]++
	}
	trees := make([]processTree, len(owned))
	for i, o := range owned {
		pids, read := jobs[o.Process.PID]
		switch {
		case !read:
			trees[i] = l.treeAlone(o.Process)
		case records[o.Process.PID] == 1 || l.probe(o.Process) == processOurs:
			trees[i] = processTree{PIDs: pids, Known: true}
		}
	}
	return trees
}
