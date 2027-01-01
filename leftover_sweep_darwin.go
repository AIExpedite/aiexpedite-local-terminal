//go:build darwin

package main

import (
	"os"

	"golang.org/x/sys/unix"
)

// listOwnProcesses lists this user's processes, without the app itself and its
// parent, up to leftoverSweepMaxProcesses. One sysctl answers the PID, the name
// and the start time together, so they are of one process.
func listOwnProcesses() ([]sweptProcess, bool) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.uid", os.Getuid())
	if err != nil {
		return nil, false
	}
	var own []sweptProcess
	for i := range procs {
		if len(own) >= leftoverSweepMaxProcesses {
			break
		}
		kp := &procs[i]
		pid := int(kp.Proc.P_pid)
		if pid <= 0 || pid == SelfPID() || pid == os.Getppid() || kp.Proc.P_stat == darwinZombieState {
			continue
		}
		token, err := darwinStartToken(kp)
		if err != nil {
			continue
		}
		own = append(own, sweptProcess{
			PID:         pid,
			Name:        unix.ByteSliceToString(kp.Proc.P_comm[:]),
			StartToken:  token,
			CreatedAtMs: kp.Proc.P_starttime.Nano() / 1e6,
		})
	}
	return own, true
}
