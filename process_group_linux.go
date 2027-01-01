//go:build linux

// File: process_group_linux.go
// -----------------------------------------------------------------------------
// Linux: the members of a process group, and a process's environment, read
// from /proc. Used to prove a leftover group is a session's own before it is
// ended (endLeftoverProcessTree).
//
// Also a process's parent (/proc/<pid>/stat) and the process at the other end
// of a Unix socket: how the local messaging endpoint finds the session a
// caller belongs to (findOwningSession, agent_messaging_endpoint_unix.go).
// -----------------------------------------------------------------------------

package main

import (
	"bytes"
	"errors"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// processGroupMembers lists the processes whose process group is pgid, each
// marked exited when it is a zombie (or dead): such a member has no
// environment to read and can neither run nor be signalled.
func processGroupMembers(pgid int) ([]groupMember, error) {
	groups, err := readProcessGroups([]int{pgid})
	return groups[pgid], err
}

// processGroupMembersMap answers the members of each group, an empty list for
// one that has none. It is nil when /proc cannot be read.
func processGroupMembersMap(pgids []int) map[int][]groupMember {
	groups, err := readProcessGroups(pgids)
	if err != nil {
		return nil
	}
	return groups
}

// listProc is a seam, so a test can count the walks.
var listProc = func() ([]os.DirEntry, error) { return os.ReadDir("/proc") }

// readProcessGroups walks /proc ONCE for all the groups: a process's group is
// found only by reading the process.
func readProcessGroups(pgids []int) (map[int][]groupMember, error) {
	entries, err := listProc()
	if err != nil {
		return nil, err
	}
	out := make(map[int][]groupMember, len(pgids))
	for _, pgid := range pgids {
		out[pgid] = nil
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		raw, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue // exited meanwhile
		}
		g, state, ok := pgrpFromStat(raw)
		if !ok {
			continue
		}
		if members, wanted := out[g]; wanted {
			out[g] = append(members, groupMember{PID: pid, Exited: state == 'Z' || state == 'X' || state == 'x'})
		}
	}
	return out, nil
}

// pgrpFromStat reads field 5 (pgrp) and field 3 (state) of /proc/<pid>/stat.
func pgrpFromStat(raw []byte) (int, byte, bool) {
	s := string(raw)
	end := strings.LastIndexByte(s, ')')
	if end < 0 {
		return 0, 0, false
	}
	fields := strings.Fields(s[end+1:])
	// fields[0] is field 3 (state), [1] ppid, [2] pgrp.
	if len(fields) < 3 || len(fields[0]) != 1 {
		return 0, 0, false
	}
	g, err := strconv.Atoi(fields[2])
	return g, fields[0][0], err == nil
}

// processEnviron returns a process's environment.
func processEnviron(pid int) ([]string, error) {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/environ")
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, errors.New("empty environment")
	}
	var out []string
	for _, kv := range bytes.Split(raw, []byte{0}) {
		if len(kv) > 0 {
			out = append(out, string(kv))
		}
	}
	return out, nil
}

// processParentPID returns the parent of a live process.
func processParentPID(pid int) (int, error) {
	if pid <= 0 {
		return 0, errors.New("invalid pid")
	}
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, err
	}
	_, ppid, ok := parseProcStatParent(raw)
	if !ok {
		return 0, errors.New("malformed /proc stat")
	}
	return ppid, nil
}

// socketPeerProcess returns the process id and the user id of the process at
// the other end of a connected Unix socket, as the kernel recorded them.
func socketPeerProcess(fd int) (pid, uid int, err error) {
	cred, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil {
		return 0, 0, err
	}
	return int(cred.Pid), int(cred.Uid), nil
}
