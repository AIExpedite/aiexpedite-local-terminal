//go:build windows

// File: process_ownership_windows.go
// -----------------------------------------------------------------------------
// Windows process ownership for CLI sessions (session_ledger.go).
//
// Every CLI session process is assigned, right after Start, to its own Job
// Object created with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE. Only this agent
// holds the job handle (it is not inheritable), so when the agent process
// dies for ANY reason — crash, kill, power-button restart of the tray app —
// Windows closes the handle and ends the CLI and every descendant it started.
// That is what the 2026-09-25 AIE2 incident lacked: claude.exe and codex.exe
// survived the agent as orphans.
//
// Descendants inherit the job from the moment they are created, so a CLI's
// own children are covered too. The CLI is created SUSPENDED
// (prepareOwnedStart), assigned while it cannot run, and only then resumed,
// so no child of it can ever be created outside the job. A failed
// assignment is logged and the session runs unowned: it is then not recorded
// "contained", so its descendants are never vouched for at the next boot.
//
// When a session ends normally the job's kill-on-close limit is cleared
// before the handle is closed, so a clean end keeps exactly the behaviour it
// had before Job Objects (session teardown owns what happens to the tree).
//
// The same jobs answer the opposite question for cross-session messaging:
// which session does THIS process belong to (findOwningSession)? A process is
// a session's when the session's Job Object holds it.
// -----------------------------------------------------------------------------

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// probeRecordedDescendants answers, once the recorded process is gone,
// whether what it started is provably gone too: only when it ran in a
// kill-on-close job, which ended every descendant when the agent died.
// Nothing else is looked up.
func probeRecordedDescendants(rec ledgerProcess) processProbeResult {
	if rec.Contained {
		return processGone
	}
	return processUnknown
}

// jobBasicAccounting mirrors JOBOBJECT_BASIC_ACCOUNTING_INFORMATION.
type jobBasicAccounting struct {
	TotalUserTime             int64
	TotalKernelTime           int64
	ThisPeriodTotalUserTime   int64
	ThisPeriodTotalKernelTime int64
	TotalPageFaultCount       uint32
	TotalProcesses            uint32
	ActiveProcesses           uint32
	TotalTerminatedProcesses  uint32
}

const jobObjectBasicAccountingInformation = 1

// jobActiveProcesses returns how many processes are still in our job.
func jobActiveProcesses(job uintptr) (uint32, error) {
	var info jobBasicAccounting
	err := windows.QueryInformationJobObject(windows.Handle(job), jobObjectBasicAccountingInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil)
	return info.ActiveProcesses, err
}

// jobPIDListFirst is how many ids the first read has room for. A var so a test
// can make it too small.
var jobPIDListFirst = 64

const (
	// jobPIDListHeaderWords is the size of the two DWORD counts that precede the
	// ids in a JOBOBJECT_BASIC_PROCESS_ID_LIST, in the ids' own unit.
	jobPIDListHeaderWords = 8 / int(unsafe.Sizeof(uintptr(0)))
	// jobPIDListMax bounds the list, so a job that grows while it is read
	// cannot keep the loop going.
	jobPIDListMax = 1 << 16
)

// jobProcessIDs lists the processes in our job, those of a nested job included.
func jobProcessIDs(job uintptr) ([]int, error) {
	for capacity := jobPIDListFirst; ; capacity *= 4 {
		list := make([]uintptr, jobPIDListHeaderWords+capacity)
		err := windows.QueryInformationJobObject(windows.Handle(job), windows.JobObjectBasicProcessIdList,
			uintptr(unsafe.Pointer(&list[0])), uint32(len(list))*uint32(unsafe.Sizeof(list[0])), nil)
		if errors.Is(err, windows.ERROR_MORE_DATA) && capacity < jobPIDListMax {
			continue
		}
		if err != nil {
			return nil, err
		}
		// {NumberOfAssignedProcesses, NumberOfProcessIdsInList}
		counts := *(*[2]uint32)(unsafe.Pointer(&list[0]))
		ids := list[jobPIDListHeaderWords:][:min(int(counts[1]), capacity)]
		pids := make([]int, len(ids))
		for i, id := range ids {
			pids[i] = int(id)
		}
		return pids, nil
	}
}

// processTreeGone: an exited per-turn leader's job holds no process. Without
// a job nothing can be proven, so the record is kept.
func processTreeGone(p ledgerProcess, job uintptr) bool {
	if job == 0 {
		return false
	}
	n, err := jobActiveProcesses(job)
	return err == nil && n == 0
}

// leftoverWait bounds how long ending a session's leftovers waits for the
// job to empty.
var leftoverWait = 3 * time.Second

// endLeftoverProcessTree terminates everything still in a session's
// kill-on-close Job Object, ONLY once the recorded process itself is gone
// (its own END stopped it): then every process left in the job is something
// the session started. A live recorded process is never touched here, and a
// process outside any job (job == 0, an assignment that failed) is out of
// reach. Reports whether the job is empty afterwards.
// owner is unused here: the Job Object is the kernel's own proof that a
// process belongs to the session.
func endLeftoverProcessTree(rec ledgerProcess, job uintptr, owner string) bool {
	if job == 0 {
		return false
	}
	if probeRecordedProcess(rec) != processGone {
		return false
	}
	if processTreeGone(rec, job) {
		return true
	}
	_ = windows.TerminateJobObject(windows.Handle(job), 1)
	deadline := time.Now().Add(leftoverWait)
	for !processTreeGone(rec, job) {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
	return true
}

// ownProcessGroup is Unix-only (process groups); Windows uses Job Objects.
func ownProcessGroup(cmd *exec.Cmd) {}

// processGroupOf is Unix-only.
func processGroupOf(proc *os.Process) int { return 0 }

func setJobKillOnClose(job windows.Handle, on bool) error {
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	if on {
		info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	}
	_, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	)
	return err
}

// prepareOwnedStart creates the session process SUSPENDED: its main thread
// does not run until trackSessionProcess has put it in its job, so no child
// of it can ever be created outside the job.
func prepareOwnedStart(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED
}

// startedSuspended reports whether cmd was created suspended.
func startedSuspended(cmd *exec.Cmd) bool {
	return cmd != nil && cmd.SysProcAttr != nil &&
		cmd.SysProcAttr.CreationFlags&windows.CREATE_SUSPENDED != 0
}

var procNtResumeProcess = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtResumeProcess")

// resumeProcess resumes every thread of a process created suspended.
//
// os/exec returns no thread handle, so the main thread must be found another
// way. NtResumeProcess (ntdll, present on every supported Windows) resumes
// the threads of the ONE process whose handle we already hold pinned, in one
// call. The alternative, CreateToolhelp32Snapshot(TH32CS_SNAPTHREAD), snapshots
// every thread on the machine and filters by PID: it touches other processes'
// state (which this agent deliberately never enumerates) and names threads by
// id, which can be reused. A failed resume terminates the process (see
// attachSessionJob), so a session never hangs suspended.
var resumeProcess = func(h windows.Handle) error {
	if err := procNtResumeProcess.Find(); err != nil {
		return err
	}
	status, _, _ := procNtResumeProcess.Call(uintptr(h))
	if status != 0 {
		return fmt.Errorf("NtResumeProcess: NTSTATUS 0x%08x", uint32(status))
	}
	return nil
}

// attachSessionJob creates a kill-on-close Job Object and assigns proc to it,
// then, when proc was created suspended, resumes it. A suspended process is
// ALWAYS resumed — or, when it cannot be, terminated, so it never hangs —
// whatever happened to the job. contained is true only when the assignment
// happened before the process ran (suspended): then nothing it started can be
// outside the job. The returned handle must be passed to releaseSessionJob
// when the session ends. proc's own handle is pinned throughout, so a reused
// PID can never be confused with it.
func attachSessionJob(proc *os.Process, suspended bool) (uintptr, bool, error) {
	if proc == nil {
		return 0, false, errors.New("no process")
	}
	var (
		job       windows.Handle
		assignErr error
		resumeErr error
	)
	handleErr := proc.WithHandle(func(raw uintptr) {
		h := windows.Handle(raw)
		job, assignErr = windows.CreateJobObject(nil, nil)
		if assignErr == nil {
			if assignErr = setJobKillOnClose(job, true); assignErr == nil {
				assignErr = windows.AssignProcessToJobObject(job, h)
			}
			if assignErr != nil {
				windows.CloseHandle(job)
				job = 0
			}
		}
		if suspended {
			if resumeErr = resumeProcess(h); resumeErr != nil {
				_ = windows.TerminateProcess(h, 1)
			}
		}
	})
	if handleErr != nil {
		return 0, false, handleErr
	}
	if resumeErr != nil {
		if job != 0 {
			windows.CloseHandle(job)
		}
		return 0, false, fmt.Errorf("resume suspended session process: %w", resumeErr)
	}
	if assignErr != nil {
		return 0, false, assignErr
	}
	return uintptr(job), suspended, nil
}

// releaseSessionJob clears the kill-on-close limit and closes the handle.
func releaseSessionJob(job uintptr) {
	if job == 0 {
		return
	}
	h := windows.Handle(job)
	_ = setJobKillOnClose(h, false)
	_ = windows.CloseHandle(h)
}

var procIsProcessInJob = windows.NewLazySystemDLL("kernel32.dll").NewProc("IsProcessInJob")

// processHandleInJob reports whether the process behind h runs in job.
func processHandleInJob(h, job windows.Handle) (bool, error) {
	if err := procIsProcessInJob.Find(); err != nil {
		return false, err
	}
	var inJob int32
	ok, _, callErr := procIsProcessInJob.Call(uintptr(h), uintptr(job), uintptr(unsafe.Pointer(&inJob)))
	if ok == 0 {
		return false, callErr
	}
	return inJob != 0, nil
}

// findOwningSession names the session that process pid belongs to, among the
// session processes this agent boot recorded (spawnLedger.SessionOfProcess):
// the one whose Job Object holds it. Everything a session process starts is in
// its job from the moment it is created and cannot leave it, so membership is
// the kernel's own answer; a process the agent did not start, and a session
// whose job assignment failed (job == 0), have none. The caller holds the
// ledger's lock, so no job handle is closed while it is asked.
//
// The owner marker is not read here: Windows offers no supported way to read
// another process's environment. The messaging endpoint compares the marker
// the caller declares with this answer (agentMessagingIdentifier.identify).
func findOwningSession(pid int, owned []ownedSessionProcess, bootID string) (string, bool) {
	if pid <= 0 || len(owned) == 0 {
		return "", false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return "", false
	}
	defer windows.CloseHandle(h)
	for _, o := range owned {
		if o.Job == 0 {
			continue
		}
		if in, err := processHandleInJob(h, windows.Handle(o.Job)); err == nil && in {
			return o.SessionID, true
		}
	}
	return "", false
}
