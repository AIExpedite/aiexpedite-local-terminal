//go:build !windows

// File: load_tree_other.go
// -----------------------------------------------------------------------------
// The processes of each session on macOS and Linux: the members of the process
// group its recorded process leads (process_group_*.go). A descendant that left
// the group (setsid, or a shell with job control) is not in the list, so its
// memory is not counted.
// -----------------------------------------------------------------------------

package main

// jobTreeMembers is Windows-only (Job Objects).
func jobTreeMembers(recorded []ledgerProcess, jobs map[int]uintptr) map[int][]int { return nil }

// groupTreeMembers answers, by recorded PID, the processes in the group that
// one leads. A record that leads no group, or whose group could not be read, is
// missing from the answer. Exited members hold no memory and are left out.
//
// Call it without the ledger's lock: every spawn takes that lock, and on Linux
// this reads all of /proc.
func groupTreeMembers(recorded []ledgerProcess) map[int][]int {
	var pgids []int
	for _, p := range recorded {
		if p.PGID > 0 && p.PGID == p.PID {
			pgids = append(pgids, p.PGID)
		}
	}
	if len(pgids) == 0 {
		return nil
	}
	members := make(map[int][]int, len(pgids))
	for pgid, group := range processGroupMembersMap(pgids) {
		pids := []int{}
		for _, m := range group {
			if !m.Exited {
				pids = append(pids, m.PID)
			}
		}
		members[pgid] = pids
	}
	return members
}
