//go:build linux

package main

import (
	"errors"
	"os"
	"testing"
)

func TestPgrpFromStat(t *testing.T) {
	for _, tc := range []struct {
		raw   string
		pgrp  int
		state byte
		ok    bool
	}{
		{"123 (cli) S 1 456 456 0 -1", 456, 'S', true},
		{"123 (a) b) Z 1 77 77 0", 77, 'Z', true}, // a ')' inside the command name
		{"123 (cli", 0, 0, false},
		{"123 (cli) S 1", 0, 0, false},
	} {
		g, st, ok := pgrpFromStat([]byte(tc.raw))
		if ok != tc.ok || (ok && (g != tc.pgrp || st != tc.state)) {
			t.Fatalf("pgrpFromStat(%q) = %d %q %v, want %d %q %v", tc.raw, g, st, ok, tc.pgrp, tc.state, tc.ok)
		}
	}
}

// TestProcessGroupMembersMapWalksProcOnce: one walk answers every group, so a
// sample costs the same however many sessions are open.
func TestProcessGroupMembersMapWalksProcOnce(t *testing.T) {
	previous := listProc
	t.Cleanup(func() { listProc = previous })
	walks := 0
	listProc = func() ([]os.DirEntry, error) {
		walks++
		return previous()
	}

	first, _ := startLedgerChild(t, "grok-smoke-hang")
	second, _ := startLedgerChild(t, "grok-smoke-hang")
	const empty = 1 << 30
	groups := processGroupMembersMap([]int{first.Process.Pid, second.Process.Pid, empty})
	if walks != 1 {
		t.Fatalf("/proc was walked %d times, want 1", walks)
	}
	for _, pid := range []int{first.Process.Pid, second.Process.Pid} {
		if members := groups[pid]; len(members) != 1 || members[0].PID != pid || members[0].Exited {
			t.Fatalf("group %d = %+v, want its leader", pid, members)
		}
	}
	if members, read := groups[empty]; !read || len(members) != 0 {
		t.Fatalf("an empty group = %+v (read %v), want read and empty", members, read)
	}

	listProc = func() ([]os.DirEntry, error) { return nil, errors.New("no /proc") }
	if groups := processGroupMembersMap([]int{first.Process.Pid}); groups != nil {
		t.Fatalf("groups = %+v without /proc, want none", groups)
	}
}
