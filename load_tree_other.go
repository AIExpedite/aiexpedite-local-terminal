//go:build !windows

// File: load_tree_other.go
// -----------------------------------------------------------------------------
// The processes of each session on macOS and Linux: the members of the process
// group its recorded process leads (process_group_*.go). A descendant that left
// the group (setsid, or a shell with job control) is not in the list, so its
// memory is not counted.
//
// A record can outlive its group, and the system then gives the number to an
// unrelated program, so a group counts only while it is proved the session's:
//
//   - its recorded leader still holds the PID (same start time), or
//   - that leader is gone, or was recorded without a start time, and a member
//     carries the session's owner marker (session_owner.go). One is enough,
//     where ending a group asks for all of them (endLeftoverProcessTree): only a
//     process of the same kernel session can join a group, so its members have
//     one origin.
//
// The kernel gives no process a PID that is still a group's id, so another
// process at the recorded PID proves the recorded group empty.
// -----------------------------------------------------------------------------

package main

import "slices"

// jobTreeMembers is Windows-only (Job Objects).
func jobTreeMembers(owned []ownedSessionProcess) map[ledgerProcess][]int { return nil }

// processTrees answers the tree of each recorded process, in their order.
//
// Call it without the ledger's lock: every spawn takes that lock, and on Linux
// this reads all of /proc.
func (l *spawnLedger) processTrees(owned []ownedSessionProcess, _ map[ledgerProcess][]int, over map[ledgerProcess]bool) []processTree {
	var pgids []int
	for _, o := range owned {
		if leadsGroup(o.Process) && !over[o.Process] {
			pgids = append(pgids, o.Process.PGID)
		}
	}
	// Listed before anything is proved: a leader found at its PID afterwards led
	// the group that was listed.
	var groups map[int][]groupMember
	if len(pgids) > 0 {
		groups = processGroupMembersMap(pgids)
	}
	trees := make([]processTree, len(owned))
	for i, o := range owned {
		switch {
		case over[o.Process]:
			trees[i] = processTree{Known: true, Over: true}
		case leadsGroup(o.Process):
			trees[i] = l.groupTree(o, groups[o.Process.PGID])
		default:
			trees[i] = l.treeAlone(o.Process)
		}
	}
	return trees
}

func leadsGroup(p ledgerProcess) bool { return p.PGID > 0 && p.PGID == p.PID }

// groupTree is the tree of a process recorded as the leader of a group whose
// members were listed; none are when the group could not be read. Exited members
// hold no memory and are left out.
func (l *spawnLedger) groupTree(o ownedSessionProcess, members []groupMember) processTree {
	p := o.Process
	var live []int
	for _, m := range members {
		if !m.Exited {
			live = append(live, m.PID)
		}
	}
	tree := processTree{PIDs: live, Known: true}

	listed := slices.ContainsFunc(members, func(m groupMember) bool { return m.PID == p.PID })
	leader := l.probe(p)
	if leader == processGone {
		if token, err := l.startToken(p.PID); err == nil {
			if token != p.StartTime {
				return processTree{Known: true, Over: true}
			}
			// Exited and not reaped yet: it still holds the number.
			leader, listed = processOurs, len(members) > 0
		}
	}
	switch {
	case leader == processOurs && listed:
		return tree
	case leader == processOurs:
		// Not read, or the leader has moved to another group.
		return processTree{PIDs: append(live, l.treeAlone(p).PIDs...)}
	case len(live) == 0 && l.treeGone(p, 0):
		return processTree{Known: true, Over: true}
	case len(live) == 0:
		// Exited members alone, or a group that the listing missed.
		return processTree{Known: len(members) > 0}
	case anyHasSessionOwner(live, sessionOwnerValue(l.bootID, o.SessionID)):
		return tree
	}
	return processTree{}
}

// anyHasSessionOwner reports whether one of the processes carries the marker.
func anyHasSessionOwner(pids []int, owner string) bool {
	for _, pid := range pids {
		if env, err := ownershipEnviron(pid); err == nil && envHasSessionOwner(env, owner) {
			return true
		}
	}
	return false
}
