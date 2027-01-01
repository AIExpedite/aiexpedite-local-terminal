//go:build linux

package main

import (
	"os"
	"strconv"
	"strings"
	"syscall"

	"github.com/shirou/gopsutil/v4/process"
)

// linuxCreateTimeCutMs is the most by which gopsutil's creation time is early: it
// counts from a boot time cut to whole seconds, in ticks of 10 ms.
const linuxCreateTimeCutMs = 1010

// listOwnProcesses lists this user's processes, without the app itself and its
// parent, up to leftoverSweepMaxProcesses. Of another user's process only the
// owner is read.
func listOwnProcesses() ([]sweptProcess, bool) {
	entries, err := listProc()
	if err != nil {
		return nil, false
	}
	var own []sweptProcess
	for _, e := range entries {
		if len(own) >= leftoverSweepMaxProcesses {
			break
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 || pid == SelfPID() || pid == os.Getppid() {
			continue
		}
		info, err := os.Stat("/proc/" + e.Name())
		if err != nil {
			continue // exited meanwhile
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); !ok || int(stat.Uid) != os.Getuid() {
			continue
		}
		token, err := processStartToken(pid)
		if err != nil {
			continue
		}
		name, err := os.ReadFile("/proc/" + e.Name() + "/comm")
		if err != nil {
			continue
		}
		p, err := process.NewProcess(int32(pid))
		if err != nil {
			continue
		}
		createdAtMs, err := p.CreateTime()
		if err != nil {
			continue
		}
		own = append(own, sweptProcess{
			PID:        pid,
			Name:       strings.TrimSuffix(string(name), "\n"),
			StartToken: token,
			// Rounded up: a process of this boot must not look older than it.
			CreatedAtMs: createdAtMs + linuxCreateTimeCutMs,
		})
	}
	return own, true
}
