//go:build darwin

// File: process_group_darwin.go
// -----------------------------------------------------------------------------
// macOS: the members of a process group (sysctl kern.proc.pgrp), and a
// process's environment (sysctl kern.procargs2). Used to prove a leftover
// group is a session's own before it is ended (endLeftoverProcessTree).
//
// Also a process's parent (sysctl kern.proc.pid) and the process at the other
// end of a Unix socket: how the local messaging endpoint finds the session a
// caller belongs to (findOwningSession, agent_messaging_endpoint_unix.go).
// -----------------------------------------------------------------------------

package main

import (
	"bytes"
	"encoding/binary"
	"errors"

	"golang.org/x/sys/unix"
)

// processGroupMembers lists the processes whose process group is pgid, each
// marked exited when it is a zombie: such a member has no environment to read
// and can neither run nor be signalled.
func processGroupMembers(pgid int) ([]groupMember, error) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil {
		return nil, err
	}
	out := make([]groupMember, 0, len(procs))
	for _, kp := range procs {
		if kp.Proc.P_pid > 0 {
			out = append(out, groupMember{
				PID:    int(kp.Proc.P_pid),
				Exited: kp.Proc.P_stat == darwinZombieState,
			})
		}
	}
	return out, nil
}

// processGroupMembersMap answers the members of each group, one sysctl per
// group. A group that could not be read is missing.
func processGroupMembersMap(pgids []int) map[int][]groupMember {
	groups := make(map[int][]groupMember, len(pgids))
	for _, pgid := range pgids {
		if members, err := processGroupMembers(pgid); err == nil {
			groups[pgid] = members
		}
	}
	return groups
}

// processEnviron returns a process's environment from kern.procargs2:
// argc (int32), the exec path, NUL padding, argc arguments, then the
// environment strings, each NUL-terminated, ended by an empty string.
func processEnviron(pid int) ([]string, error) {
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return nil, err
	}
	return parseProcArgs2Env(raw)
}

func parseProcArgs2Env(raw []byte) ([]string, error) {
	if len(raw) < 4 {
		return nil, errors.New("short procargs2")
	}
	argc := int(binary.LittleEndian.Uint32(raw[:4]))
	rest := raw[4:]
	// The exec path, then NUL padding.
	i := bytes.IndexByte(rest, 0)
	if i < 0 {
		return nil, errors.New("malformed procargs2")
	}
	rest = rest[i:]
	for len(rest) > 0 && rest[0] == 0 {
		rest = rest[1:]
	}
	// argc arguments.
	for n := 0; n < argc; n++ {
		j := bytes.IndexByte(rest, 0)
		if j < 0 {
			return nil, errors.New("malformed procargs2 argv")
		}
		rest = rest[j+1:]
	}
	var env []string
	for len(rest) > 0 {
		j := bytes.IndexByte(rest, 0)
		if j <= 0 {
			break
		}
		env = append(env, string(rest[:j]))
		rest = rest[j+1:]
	}
	return env, nil
}

// processParentPID returns the parent of a live process.
func processParentPID(pid int) (int, error) {
	if pid <= 0 {
		return 0, errors.New("invalid pid")
	}
	kp, err := kinfoForPID(pid)
	if err != nil {
		return 0, err
	}
	if int(kp.Proc.P_pid) != pid {
		return 0, errors.New("sysctl answered another pid")
	}
	return int(kp.Eproc.Ppid), nil
}

// socketPeerProcess returns the process id and the user id of the process at
// the other end of a connected Unix socket, as the kernel recorded them.
func socketPeerProcess(fd int) (pid, uid int, err error) {
	pid, err = unix.GetsockoptInt(fd, unix.SOL_LOCAL, unix.LOCAL_PEERPID)
	if err != nil {
		return 0, 0, err
	}
	cred, err := unix.GetsockoptXucred(fd, unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	if err != nil {
		return 0, 0, err
	}
	return pid, int(cred.Uid), nil
}
