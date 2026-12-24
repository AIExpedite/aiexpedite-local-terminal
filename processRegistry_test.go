package main

import (
	"os"
	"os/exec"
	"slices"
	"testing"
	"time"
)

// newAgedRegistry returns a registry holding pids, all registered and last
// confirmed age ago.
func newAgedRegistry(age time.Duration, pids ...int) *processRegistry {
	r := &processRegistry{entries: make(map[int]processRegistryEntry)}
	at := time.Now().Add(-age)
	for _, pid := range pids {
		r.entries[pid] = processRegistryEntry{PID: pid, Source: "test", Added: at, LastConfirmed: at}
	}
	return r
}

func TestProcessRegistry_TouchedEntryOutlivesTheAgeCutoff(t *testing.T) {
	const touched, untouched = 101, 102
	r := newAgedRegistry(registryEntryMaxAge+time.Hour, touched, untouched)
	added := r.entries[touched].Added

	r.Touch(touched)

	snapshot := r.GetSnapshot()
	if got, ok := snapshot[touched]; !ok || !got.Equal(added) {
		t.Errorf("snapshot[touched] = %v, %v; want the unchanged registration time %v", got, ok, added)
	}
	if _, ok := snapshot[untouched]; ok {
		t.Error("GetSnapshot kept an entry nothing confirmed for over the maximum age")
	}
	if got := r.GetAll(); !slices.Equal(got, []int{touched}) {
		t.Errorf("GetAll = %v, want only the touched entry", got)
	}
	if r.IsRegistered(untouched) {
		t.Error("the untouched entry was not pruned")
	}
}

func TestProcessRegistry_GetAllDropsAnUnconfirmedEntry(t *testing.T) {
	r := newAgedRegistry(registryEntryMaxAge+time.Hour, 101)
	if got := r.GetAll(); len(got) != 0 {
		t.Errorf("GetAll = %v, want none", got)
	}
}

func TestProcessRegistry_TouchNeverCreatesAnEntry(t *testing.T) {
	r := newAgedRegistry(0)
	r.Touch(101)
	r.Touch(0)
	if len(r.entries) != 0 {
		t.Errorf("Touch created %v", r.entries)
	}
}

// The cleanup scan vouches for a live session's process, but not for one that
// is being stopped or has already exited.
func TestCleanupScanTouchesOnlyLiveSessions(t *testing.T) {
	const livePID, stoppedPID, exitedPID = 1<<30 + 1, 1<<30 + 2, 1<<30 + 3
	prev := globalProcessRegistry
	globalProcessRegistry = newAgedRegistry(registryEntryMaxAge+time.Hour, livePID, stoppedPID, exitedPID)
	t.Cleanup(func() { globalProcessRegistry = prev })

	m := NewClaudeNativeManager(nil)
	add := func(id string, pid int) *ClaudeNativeSession {
		s := &ClaudeNativeSession{
			ID: id, status: "running", StartedAt: time.Now(),
			Process:       &exec.Cmd{Process: &os.Process{Pid: pid}},
			processExited: make(chan struct{}),
			done:          make(chan struct{}),
		}
		m.sessions[id] = s
		return s
	}
	add("live", livePID)
	add("stopped", stoppedPID).requestStop()
	close(add("exited", exitedPID).processExited)

	m.endStaleSessions(6 * time.Hour)

	if got := globalProcessRegistry.GetAll(); !slices.Equal(got, []int{livePID}) {
		t.Errorf("registered after the scan: %v, want only the live session's %d", got, livePID)
	}
}
