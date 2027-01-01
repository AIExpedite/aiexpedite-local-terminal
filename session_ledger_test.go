// Tests for the spawn ledger and the boot classification (session_ledger.go).
// These use fake probes; session_ledger_process_test.go drives real processes.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// newTestLedger returns a ledger on a temp path whose process-facing seams
// never touch a real process (no Job Object, no process group, no /proc).
func newTestLedger(t *testing.T, dir, bootID string) *spawnLedger {
	t.Helper()
	path := filepath.Join(dir, spawnLedgerFileName)
	l := newSpawnLedger(func() string { return path }, bootID)
	l.attachJob = func(*os.Process, bool) (uintptr, bool, error) { return 0, false, nil }
	l.releaseJob = func(uintptr) {}
	l.groupOf = func(*os.Process) int { return 0 }
	l.descendants = func(ledgerProcess) processProbeResult { return processGone }
	l.treeGone = func(ledgerProcess, uintptr) bool { return true }
	l.endLeftovers = func(ledgerProcess, uintptr, string) bool { return false }
	l.acquireOwnership = func() bool { return true }
	l.startToken = func(pid int) (string, error) { return fmt.Sprintf("tok-%d", pid), nil }
	// Every test ledger runs under the same OS boot unless a test says
	// otherwise, so the same-boot rules below are what they exercise.
	l.osBoot = func() osBootStamp { return osBootStamp{ID: testOSBootA} }
	l.probe = func(ledgerProcess) processProbeResult {
		t.Fatalf("unexpected probe")
		return processUnknown
	}
	l.end = func(ledgerProcess, time.Duration) processProbeResult {
		t.Fatalf("unexpected end")
		return processUnknown
	}
	var tick int64
	l.now = func() time.Time { tick++; return time.UnixMilli(1_700_000_000_000 + tick) }
	return l
}

func readLedgerFile(t *testing.T, dir string) ledgerFileData {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, spawnLedgerFileName))
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	var data ledgerFileData
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatalf("ledger is not valid JSON: %v\n%s", err, raw)
	}
	return data
}

func writeLedgerFixture(t *testing.T, dir string, data ledgerFileData) {
	t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, spawnLedgerFileName), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func proc(pid int) *os.Process { return &os.Process{Pid: pid} }

// newRealLedger is a ledger with every real seam (process probes, Job
// Objects, the ownership lock) on path; its lock is released at cleanup.
func newRealLedger(t *testing.T, path, bootID string) *spawnLedger {
	t.Helper()
	l := newSpawnLedger(func() string { return path }, bootID)
	t.Cleanup(func() {
		if l.lockFile != nil {
			_ = l.lockFile.Close()
		}
	})
	return l
}

func TestNewBootIDIsAUniqueUUID(t *testing.T) {
	a, b := newBootID(), newBootID()
	if a == b {
		t.Fatalf("two boots share an id: %s", a)
	}
	if len(a) != 36 || strings.Count(a, "-") != 4 || a[14] != '4' {
		t.Fatalf("not a v4 UUID: %q", a)
	}
	if CurrentBootID() != agentBootID || agentBootID == "" {
		t.Fatalf("CurrentBootID mismatch")
	}
}

func TestSpawnLedgerPersistsEveryChangeAtomically(t *testing.T) {
	dir := t.TempDir()
	l := newTestLedger(t, dir, "boot-1")

	l.BeginSpawn("s1")
	data := readLedgerFile(t, dir)
	if data.BootID != "boot-1" || len(data.Entries) != 1 || data.Entries[0].PendingSpawns != 1 {
		t.Fatalf("BeginSpawn not persisted before Start: %+v", data)
	}

	l.TrackProcess("s1", proc(101), false)
	l.OpenLogicalSession("s2")
	data = readLedgerFile(t, dir)
	if len(data.Entries) != 2 {
		t.Fatalf("want 2 entries, got %+v", data.Entries)
	}
	e := data.Entries[0]
	if e.SessionID != "s1" || e.BootID != "boot-1" || e.PendingSpawns != 0 ||
		!reflect.DeepEqual(e.PIDs, []ledgerProcess{{PID: 101, StartTime: "tok-101"}}) {
		t.Fatalf("tracked entry wrong: %+v", e)
	}
	if !data.Entries[1].Logical || len(data.Entries[1].PIDs) != 0 {
		t.Fatalf("logical entry wrong: %+v", data.Entries[1])
	}

	// Written through a temp file + rename: no temp file is left behind.
	files, _ := os.ReadDir(dir)
	for _, f := range files {
		if f.Name() != spawnLedgerFileName {
			t.Fatalf("stray file left in ledger dir: %s", f.Name())
		}
	}

	// A clean end removes the session.
	l.ReleaseSession("s1")
	data = readLedgerFile(t, dir)
	if len(data.Entries) != 1 || data.Entries[0].SessionID != "s2" {
		t.Fatalf("ReleaseSession did not remove s1: %+v", data.Entries)
	}
}

func TestSpawnLedgerAbortAndLogicalTurns(t *testing.T) {
	dir := t.TempDir()
	l := newTestLedger(t, dir, "boot-1")

	// A failed Start leaves nothing behind.
	l.BeginSpawn("failed")
	l.AbortSpawn("failed")
	if got := readLedgerFile(t, dir).Entries; len(got) != 0 {
		t.Fatalf("aborted spawn left an entry: %+v", got)
	}

	// A logical session keeps its entry between per-turn processes.
	l.OpenLogicalSession("agy")
	l.BeginSpawn("agy")
	l.TrackProcess("agy", proc(7), false)
	l.UntrackProcess("agy", 7)
	got := readLedgerFile(t, dir).Entries
	if len(got) != 1 || !got[0].Logical || len(got[0].PIDs) != 0 || got[0].PendingSpawns != 0 {
		t.Fatalf("logical session between turns: %+v", got)
	}
	l.ReleaseSession("agy")
	if got := readLedgerFile(t, dir).Entries; len(got) != 0 {
		t.Fatalf("released logical session kept: %+v", got)
	}

	// A turn that outlived its session's release does not leave a bare entry.
	l.BeginSpawn("late")
	l.TrackProcess("late", proc(8), false)
	l.UntrackProcess("late", 8)
	if got := readLedgerFile(t, dir).Entries; len(got) != 0 {
		t.Fatalf("bare entry kept after its only process: %+v", got)
	}
}

func TestSpawnLedgerMissingStartTimeIsIncomplete(t *testing.T) {
	dir := t.TempDir()
	l := newTestLedger(t, dir, "boot-1")
	l.startToken = func(int) (string, error) { return "", fmt.Errorf("denied") }
	l.BeginSpawn("s")
	l.TrackProcess("s", proc(9), false)
	got := readLedgerFile(t, dir).Entries
	if len(got) != 1 || !got[0].Incomplete || len(got[0].PIDs) != 0 {
		t.Fatalf("a PID without a start time must mark the entry incomplete: %+v", got)
	}
}

func TestSpawnLedgerIsBounded(t *testing.T) {
	dir := t.TempDir()
	l := newTestLedger(t, dir, "boot-1")
	for i := 0; i < spawnLedgerMaxEntries+5; i++ {
		l.OpenLogicalSession(fmt.Sprintf("s%03d", i))
	}
	got := readLedgerFile(t, dir).Entries
	if len(got) != spawnLedgerMaxEntries {
		t.Fatalf("want %d entries, got %d", spawnLedgerMaxEntries, len(got))
	}
	// Full of unresolved (live) entries: nothing is evicted, the newcomers
	// are simply not recorded.
	if got[0].SessionID != "s000" || got[len(got)-1].SessionID != "s199" {
		t.Fatalf("an unresolved entry was evicted: first %s last %s", got[0].SessionID, got[len(got)-1].SessionID)
	}
	l.ReleaseSession("s000")

	// Too many processes for one session: never certifiable.
	for i := 0; i < spawnLedgerMaxPIDs+1; i++ {
		l.TrackProcess("many", proc(1000+i), false)
	}
	for _, e := range readLedgerFile(t, dir).Entries {
		if e.SessionID == "many" && (!e.Incomplete || len(e.PIDs) != spawnLedgerMaxPIDs) {
			t.Fatalf("PID cap: %+v", e)
		}
	}
}

func TestBootHistoryRemembersTheLastBoots(t *testing.T) {
	dir := t.TempDir()
	// A file that a build without the history wrote.
	writeLedgerFixture(t, dir, ledgerFileData{Version: spawnLedgerVersion, BootID: "boot-old"})
	l := newTestLedger(t, dir, "boot-0")
	first := l.BootHistory()
	if len(first) != 2 || first[0] != (bootHistoryEntry{BootID: "boot-old"}) ||
		first[1].BootID != "boot-0" || first[1].StartedAtMs <= 0 {
		t.Fatalf("history = %+v, want the previous boot without a start time, then this one", first)
	}
	first[0].BootID = "changed"
	if got := l.BootHistory()[0].BootID; got != "boot-old" {
		t.Fatalf("a caller changed the history to %q", got)
	}
	l.OpenLogicalSession("s")
	if got := readLedgerFile(t, dir).BootHistory; !reflect.DeepEqual(got, l.BootHistory()) {
		t.Fatalf("persisted history = %+v, want %+v", got, l.BootHistory())
	}

	for i := 1; i <= 40; i++ {
		l = newTestLedger(t, dir, fmt.Sprintf("boot-%d", i))
		l.OpenLogicalSession("s")
	}
	got := readLedgerFile(t, dir).BootHistory
	if len(got) != 32 || got[0].BootID != "boot-9" || got[31].BootID != "boot-40" {
		t.Fatalf("history = %+v, want the last 32 boots, oldest first", got)
	}
	for _, b := range got {
		if b.StartedAtMs <= 0 {
			t.Fatalf("a boot that is in the history lost its start time: %+v", b)
		}
	}
}

func TestBootHistoryStartsWithThisBootWhenTheFileIsUnreadable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, spawnLedgerFileName)
	if err := os.WriteFile(path, []byte(`{"bootId":"boot-torn","bootHistory":[{"bootId":"x"}],"entries":7}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := newTestLedger(t, dir, "boot-now").BootHistory(); len(got) != 1 || got[0].BootID != "boot-now" {
		t.Fatalf("history = %+v, want this boot alone", got)
	}
}

func TestCurrentBootFullyRecorded(t *testing.T) {
	l := newTestLedger(t, t.TempDir(), "boot-1")
	for i := range spawnLedgerMaxEntries {
		l.OpenLogicalSession(fmt.Sprintf("s%03d", i))
	}
	if !l.CurrentBootFullyRecorded() {
		t.Fatal("a ledger with every session read as incomplete")
	}
	l.BeginSpawn("one-too-many")
	l.ReleaseSession("s000") // room again, but the session is still missing
	if l.CurrentBootFullyRecorded() {
		t.Fatal("a ledger that refused a session read as complete")
	}

	owned := newTestLedger(t, t.TempDir(), "boot-2")
	owned.acquireOwnership = func() bool { return false }
	if owned.CurrentBootFullyRecorded() {
		t.Fatal("a ledger that another process owns read as complete")
	}
	if got := owned.BootHistory(); len(got) != 0 {
		t.Fatalf("history of a ledger that another process owns = %+v", got)
	}
}

// TestBootReapClassification pins reaped / surviving / unknown: only
// recorded PIDs are probed, only ones still ours are ended, and an
// undeterminable session is never listed.
func TestBootReapClassification(t *testing.T) {
	dir := t.TempDir()
	writeLedgerFixture(t, dir, ledgerFileData{
		Version: spawnLedgerVersion,
		BootID:  "boot-1",
		Entries: []*ledgerEntry{
			{SessionID: "gone", BootID: "boot-1", PIDs: []ledgerProcess{{PID: 1, StartTime: "t1"}}},
			{SessionID: "ended", BootID: "boot-1", PIDs: []ledgerProcess{{PID: 2, StartTime: "t2", PGID: 2}}},
			{SessionID: "stuck", BootID: "boot-1", PIDs: []ledgerProcess{{PID: 3, StartTime: "t3"}}},
			{SessionID: "denied", BootID: "boot-1", PIDs: []ledgerProcess{{PID: 4, StartTime: "t4"}}},
			{SessionID: "mixed", BootID: "boot-1", PIDs: []ledgerProcess{{PID: 1, StartTime: "t1"}, {PID: 4, StartTime: "t4"}}},
			{SessionID: "idle-agy", BootID: "boot-1", Logical: true, PIDs: []ledgerProcess{}},
			// Leader gone, but its group / job cannot be proven empty.
			{SessionID: "left-a-tool", BootID: "boot-1", PIDs: []ledgerProcess{{PID: 5, StartTime: "t5", PGID: 5}}},
			// Ended at boot, but uncontained: the kill proves nothing about
			// a descendant that escaped it.
			{SessionID: "ended-uncontained", BootID: "boot-1", PIDs: []ledgerProcess{{PID: 6, StartTime: "t6"}}},
			{SessionID: "pending", BootID: "boot-1", PendingSpawns: 1, PIDs: []ledgerProcess{}},
			{SessionID: "incomplete", BootID: "boot-1", Incomplete: true, PIDs: []ledgerProcess{{PID: 1, StartTime: "t1"}}},
		},
	})

	l := newTestLedger(t, dir, "boot-2")
	var mu sync.Mutex
	var probed, ended []int
	l.probe = func(p ledgerProcess) processProbeResult {
		mu.Lock()
		probed = append(probed, p.PID)
		mu.Unlock()
		switch p.PID {
		case 1, 5:
			return processGone
		case 2, 3, 6:
			return processOurs
		default:
			return processUnknown
		}
	}
	l.descendants = func(p ledgerProcess) processProbeResult {
		if p.PID == 5 || p.PID == 6 {
			return processUnknown
		}
		return processGone
	}
	l.end = func(p ledgerProcess, _ time.Duration) processProbeResult {
		mu.Lock()
		ended = append(ended, p.PID)
		mu.Unlock()
		if p.PID == 2 || p.PID == 6 {
			return processGone
		}
		return processOurs // pid 3 refuses to die
	}

	l.RunBootReap()
	r := l.Report(context.Background())

	if r.BootID != "boot-2" || r.PreviousBootID != "boot-1" {
		t.Fatalf("boot ids: %+v", r)
	}
	if want := []string{"ended", "gone", "idle-agy"}; !reflect.DeepEqual(r.SessionsReaped, want) {
		t.Fatalf("reaped = %v, want %v", r.SessionsReaped, want)
	}
	if want := []string{"stuck"}; !reflect.DeepEqual(r.SessionsSurviving, want) {
		t.Fatalf("surviving = %v, want %v", r.SessionsSurviving, want)
	}
	sort.Ints(ended)
	if !reflect.DeepEqual(ended, []int{2, 3, 6}) {
		t.Fatalf("only processes still ours may be ended, ended = %v", ended)
	}
	for _, pid := range probed {
		if pid < 1 || pid > 6 {
			t.Fatalf("probed a PID the ledger never recorded: %d", pid)
		}
	}

	// Surviving and unknown are kept for a retry; the permanently
	// unknowable (pending / incomplete) are kept as unknown tombstones.
	states := map[string]string{}
	for _, e := range readLedgerFile(t, dir).Entries {
		states[e.SessionID] = e.State
	}
	want := map[string]string{
		"gone": ledgerStateReaped, "ended": ledgerStateReaped, "idle-agy": ledgerStateReaped,
		"stuck": ledgerStateSurviving, "denied": ledgerStateUnknown, "mixed": ledgerStateUnknown,
		"left-a-tool": ledgerStateUnknown, "ended-uncontained": ledgerStateUnknown,
		"pending": ledgerStateUnknown, "incomplete": ledgerStateUnknown,
	}
	if !reflect.DeepEqual(states, want) {
		t.Fatalf("persisted states = %v, want %v", states, want)
	}

	// Only an accepted /online drops a reaped entry.
	l.AckReaped([]string{"gone"})
	if got := l.Report(context.Background()).SessionsReaped; !reflect.DeepEqual(got, []string{"ended", "idle-agy"}) {
		t.Fatalf("after ack: %v", got)
	}

	// The next boot retries the survivors and the unknown, and re-reports
	// the reaped sessions whose report was never accepted.
	l3 := newTestLedger(t, dir, "boot-3")
	l3.probe = func(ledgerProcess) processProbeResult { return processGone }
	l3.RunBootReap()
	r3 := l3.Report(context.Background())
	if r3.PreviousBootID != "boot-2" {
		t.Fatalf("previousBootId = %q", r3.PreviousBootID)
	}
	if want := []string{"denied", "ended", "ended-uncontained", "idle-agy", "left-a-tool", "mixed", "stuck"}; !reflect.DeepEqual(r3.SessionsReaped, want) {
		t.Fatalf("boot-3 reaped = %v, want %v", r3.SessionsReaped, want)
	}
	if len(r3.SessionsSurviving) != 0 {
		t.Fatalf("boot-3 surviving = %v", r3.SessionsSurviving)
	}
}

func TestBootReapLeavesCurrentBootAlone(t *testing.T) {
	dir := t.TempDir()
	l := newTestLedger(t, dir, "boot-now")
	l.BeginSpawn("live")
	l.TrackProcess("live", proc(55), false)
	// probe / end fail the test if called: a current-boot session is never
	// probed, ended or reported.
	l.RunBootReap()
	r := l.Report(context.Background())
	if len(r.SessionsReaped) != 0 || len(r.SessionsSurviving) != 0 {
		t.Fatalf("current boot reported: %+v", r)
	}
}

func TestReportBeforeReapCarriesBootIDOnly(t *testing.T) {
	l := newTestLedger(t, t.TempDir(), "boot-x")
	r := l.Report(context.Background())
	if r.BootID != "boot-x" || r.PreviousBootID != "" || len(r.SessionsReaped) != 0 {
		t.Fatalf("report without a reap: %+v", r)
	}
}

func TestBootReapDropsStaleUnresolvedEntries(t *testing.T) {
	dir := t.TempDir()
	old := time.UnixMilli(1_700_000_000_000).Add(-spawnLedgerMaxAge - time.Hour).UnixMilli()
	writeLedgerFixture(t, dir, ledgerFileData{
		BootID: "boot-1",
		Entries: []*ledgerEntry{
			{SessionID: "ancient", BootID: "boot-1", UpdatedAt: old, PIDs: []ledgerProcess{{PID: 4, StartTime: "t4"}}},
		},
	})
	l := newTestLedger(t, dir, "boot-2")
	l.probe = func(ledgerProcess) processProbeResult { return processUnknown }
	l.RunBootReap()
	if got := readLedgerFile(t, dir).Entries; len(got) != 0 {
		t.Fatalf("stale unresolved entry kept: %+v", got)
	}
}

func TestLedgerIgnoresUnreadableFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, spawnLedgerFileName), []byte("{torn"), 0o600); err != nil {
		t.Fatal(err)
	}
	l := newTestLedger(t, dir, "boot-2")
	l.RunBootReap()
	if r := l.Report(context.Background()); len(r.SessionsReaped) != 0 || r.PreviousBootID != "" {
		t.Fatalf("a torn ledger must certify nothing: %+v", r)
	}
}

// TestReapedIDSuppressedWhileAnyGenerationIsUnresolved: a session id proven
// reaped in one boot but unknown (or surviving, or open) in another is never
// certified — the other generation may still act.
func TestReapedIDSuppressedWhileAnyGenerationIsUnresolved(t *testing.T) {
	dir := t.TempDir()
	writeLedgerFixture(t, dir, ledgerFileData{
		BootID: "boot-2",
		Entries: []*ledgerEntry{
			{SessionID: "s-twice", BootID: "boot-1", State: ledgerStateUnknown, PIDs: []ledgerProcess{{PID: 4, StartTime: "t4"}}},
			{SessionID: "s-twice", BootID: "boot-2", State: ledgerStateReaped, PIDs: []ledgerProcess{}},
			{SessionID: "s-clean", BootID: "boot-2", State: ledgerStateReaped, PIDs: []ledgerProcess{}},
			{SessionID: "s-reused", BootID: "boot-2", State: ledgerStateReaped, PIDs: []ledgerProcess{}},
		},
	})
	l := newTestLedger(t, dir, "boot-3")
	l.probe = func(ledgerProcess) processProbeResult { return processUnknown }
	l.RunBootReap()
	l.OpenLogicalSession("s-reused") // the same id open again in this boot
	r := l.Report(context.Background())
	if !reflect.DeepEqual(r.SessionsReaped, []string{"s-clean"}) {
		t.Fatalf("reaped = %v, want only s-clean", r.SessionsReaped)
	}
}

// TestUntrackKeepsATurnWhoseGroupOrJobIsNotEmpty: a per-turn leader that
// exited but left a tool running keeps its record (and its job) for the boot
// reap, so the logical session is never reaped on zero PIDs.
func TestUntrackKeepsATurnWhoseGroupOrJobIsNotEmpty(t *testing.T) {
	dir := t.TempDir()
	l := newTestLedger(t, dir, "boot-1")
	var jobReleased []uintptr
	l.attachJob = func(*os.Process, bool) (uintptr, bool, error) { return 77, true, nil }
	l.releaseJob = func(j uintptr) { jobReleased = append(jobReleased, j) }
	treeGone := false
	l.treeGone = func(p ledgerProcess, job uintptr) bool {
		if job != 77 {
			t.Errorf("treeGone got job %d", job)
		}
		return treeGone
	}
	l.OpenLogicalSession("agy")
	l.BeginSpawn("agy")
	l.TrackProcess("agy", proc(21), true)
	l.UntrackProcess("agy", 21)
	got := readLedgerFile(t, dir).Entries
	if len(got) != 1 || len(got[0].PIDs) != 1 || got[0].PIDs[0].PID != 21 {
		t.Fatalf("a turn with a live group/job was dropped: %+v", got)
	}
	if len(jobReleased) != 0 {
		t.Fatalf("the job of a non-empty turn was released")
	}

	// A later boot must not certify it on descendants alone.
	l2 := newTestLedger(t, dir, "boot-2")
	l2.probe = func(ledgerProcess) processProbeResult { return processGone }
	l2.descendants = func(ledgerProcess) processProbeResult { return processUnknown }
	l2.RunBootReap()
	if r := l2.Report(context.Background()); len(r.SessionsReaped) != 0 {
		t.Fatalf("reported reaped with a live tool in its group: %+v", r)
	}

	// Once the group / job is empty the record goes and the job is released.
	treeGone = true
	l.UntrackProcess("agy", 21)
	if got := readLedgerFile(t, dir).Entries; len(got) == 0 {
		t.Fatalf("logical session entry lost")
	}
	if !reflect.DeepEqual(jobReleased, []uintptr{77}) {
		t.Fatalf("job released = %v", jobReleased)
	}
}

// TestSecondAgentNeverReapsTheLiveOwnersLedger: a second live agent on the
// same config dir (Linux has no instance guard) can take no ownership of the
// ledger, so it neither reaps nor rewrites the first one's sessions.
func TestSecondAgentNeverReapsTheLiveOwnersLedger(t *testing.T) {
	prev := ledgerLockWait
	ledgerLockWait = 300 * time.Millisecond
	t.Cleanup(func() { ledgerLockWait = prev })
	dir := t.TempDir()
	path := filepath.Join(dir, spawnLedgerFileName)

	first := newRealLedger(t, path, "boot-first")
	first.startToken = func(pid int) (string, error) { return "tok", nil }
	first.attachJob = func(*os.Process, bool) (uintptr, bool, error) { return 0, false, nil }
	first.groupOf = func(*os.Process) int { return 0 }
	first.RunBootReap()
	first.BeginSpawn("live")
	first.TrackProcess("live", proc(4242), false)
	before, _ := os.ReadFile(path)

	second := newRealLedger(t, path, "boot-second")
	second.probe = func(ledgerProcess) processProbeResult {
		t.Fatalf("the second agent probed the owner's processes")
		return processUnknown
	}
	second.end = func(ledgerProcess, time.Duration) processProbeResult {
		t.Fatalf("the second agent ended the owner's processes")
		return processUnknown
	}
	second.RunBootReap()
	second.OpenLogicalSession("other")
	if r := second.Report(context.Background()); len(r.SessionsReaped) != 0 || r.PreviousBootID != "" {
		t.Fatalf("second agent report: %+v", r)
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatalf("the second agent rewrote the owner's ledger")
	}
}

// TestReleaseKeepsRecordsWhoseTreeIsNotEmpty: a session ending does not prove
// its tree ended; a record whose group / job still holds a process stays
// (with its job) so the next boot never certifies the session.
func TestReleaseKeepsRecordsWhoseTreeIsNotEmpty(t *testing.T) {
	dir := t.TempDir()
	l := newTestLedger(t, dir, "boot-1")
	var released []uintptr
	l.attachJob = func(p *os.Process, _ bool) (uintptr, bool, error) { return uintptr(p.Pid), true, nil }
	l.releaseJob = func(j uintptr) { released = append(released, j) }
	l.treeGone = func(p ledgerProcess, _ uintptr) bool { return p.PID == 1 }
	l.BeginSpawn("s")
	l.TrackProcess("s", proc(1), true)
	l.BeginSpawn("s")
	l.TrackProcess("s", proc(2), true)
	l.ReleaseSession("s")
	got := readLedgerFile(t, dir).Entries
	if len(got) != 1 || len(got[0].PIDs) != 1 || got[0].PIDs[0].PID != 2 || got[0].Logical {
		t.Fatalf("kept = %+v", got)
	}
	if !reflect.DeepEqual(released, []uintptr{1}) {
		t.Fatalf("released jobs = %v, want only the empty one", released)
	}

	l2 := newTestLedger(t, dir, "boot-2")
	l2.probe = func(ledgerProcess) processProbeResult { return processGone }
	l2.descendants = func(ledgerProcess) processProbeResult { return processUnknown }
	l2.RunBootReap()
	if r := l2.Report(context.Background()); len(r.SessionsReaped) != 0 {
		t.Fatalf("a session with a live descendant was certified: %+v", r)
	}
}

// A spawn that never starts must not resurrect the ended session. `BeginSpawn`
// runs before `cmd.Start`; on a failed start `AbortSpawn` keeps the entry,
// because the old session's leftover PIDs are still in it. Clearing the marker
// on the begun spawn therefore reported a live session that never existed for
// the rest of the boot — so the clear hangs on a tracked process instead.
// (Codex, PR #232.)
func TestAbortedSpawnOnAReusedIDDoesNotResurrectTheEndedSession(t *testing.T) {
	l := newTestLedger(t, t.TempDir(), "boot-1")
	l.treeGone = func(ledgerProcess, uintptr) bool { return false }
	l.BeginSpawn("reused")
	l.TrackProcess("reused", proc(41), false)
	l.ReleaseSession("reused")
	if sessions, _ := l.loadCounts(); sessions != 0 {
		t.Fatalf("sessions = %d after the release, want 0", sessions)
	}

	// The id is reused, but the process fails to start.
	l.BeginSpawn("reused")
	l.AbortSpawn("reused")

	if sessions, pids := l.loadCounts(); sessions != 0 {
		t.Fatalf("sessions = %d after an aborted spawn, want 0 (pids %v)", sessions, pids)
	}

	// A spawn that DOES start is a live session again.
	l.BeginSpawn("reused")
	l.TrackProcess("reused", proc(42), false)
	if sessions, _ := l.loadCounts(); sessions != 1 {
		t.Fatalf("sessions = %d once the replacement started, want 1", sessions)
	}
}

// A session id reused in the same boot is live again, so the `ended` marker
// that kept the old generation out of the load report must come off — left on,
// the replacement session was invisible to `loadCounts` for the rest of the
// boot. (Codex, PR #232.)
func TestReusedSessionIDCountsAgainAfterARetainedRelease(t *testing.T) {
	l := newTestLedger(t, t.TempDir(), "boot-1")
	l.treeGone = func(ledgerProcess, uintptr) bool { return false }
	l.BeginSpawn("reused")
	l.TrackProcess("reused", proc(31), false)
	l.ReleaseSession("reused")

	if sessions, _ := l.loadCounts(); sessions != 0 {
		t.Fatalf("sessions = %d after the release, want 0", sessions)
	}

	// The same id opens a new session.
	l.BeginSpawn("reused")
	l.TrackProcess("reused", proc(32), false)

	if sessions, _ := l.loadCounts(); sessions != 1 {
		t.Fatalf("sessions = %d after the id was reused, want 1", sessions)
	}
}

// ...and the entry it keeps is marked as a session that ENDED, so the load
// report stops counting it as one. The retained entry keeps `State: live` for
// the reap, so the count needs its own marker; this test drives the real
// ReleaseSession rather than setting the field, which is the only way it is
// ever set. (Codex, PR #231.)
func TestReleaseMarksTheKeptEntryAsEndedForTheLoadReport(t *testing.T) {
	l := newTestLedger(t, t.TempDir(), "boot-1")
	l.treeGone = func(p ledgerProcess, _ uintptr) bool { return false }
	l.BeginSpawn("ends")
	l.TrackProcess("ends", proc(21), false)
	l.BeginSpawn("stays")
	l.TrackProcess("stays", proc(22), false)

	if sessions, pids := l.loadCounts(); sessions != 2 || len(pids) != 2 {
		t.Fatalf("before the release: sessions %d pids %v, want 2 and 2", sessions, pids)
	}

	l.ReleaseSession("ends")

	sessions, pids := l.loadCounts()
	if sessions != 1 {
		t.Fatalf("sessions = %d after one of two ended, want 1", sessions)
	}
	if len(pids) != 2 {
		t.Fatalf("pids = %v, want both — the leftover process still occupies memory", pids)
	}
}

// TestIncompleteGenerationBlocksAReapedOne: a pending / incomplete record is
// kept as an unknown tombstone, so a reaped entry of the same session id in
// another generation is never certified.
func TestIncompleteGenerationBlocksAReapedOne(t *testing.T) {
	dir := t.TempDir()
	writeLedgerFixture(t, dir, ledgerFileData{
		BootID: "boot-2",
		Entries: []*ledgerEntry{
			{SessionID: "s", BootID: "boot-1", Incomplete: true, PIDs: []ledgerProcess{}},
			{SessionID: "s", BootID: "boot-2", PIDs: []ledgerProcess{}, Logical: true},
			{SessionID: "p", BootID: "boot-1", PendingSpawns: 1, PIDs: []ledgerProcess{}},
			{SessionID: "p", BootID: "boot-2", PIDs: []ledgerProcess{}, Logical: true},
		},
	})
	l := newTestLedger(t, dir, "boot-3")
	l.RunBootReap()
	if r := l.Report(context.Background()); len(r.SessionsReaped) != 0 {
		t.Fatalf("certified despite an unrecorded generation: %+v", r)
	}
}

// TestLedgerCapEvictsOnlyReapedEvidence: at the cap, only already-reaped
// entries are evicted (oldest first). An unresolved generation is never
// evicted; when nothing reaped is left the newcomer is refused and every
// other generation of its id becomes uncertifiable.
func TestLedgerCapEvictsOnlyReapedEvidence(t *testing.T) {
	dir := t.TempDir()
	entries := []*ledgerEntry{}
	for i := 0; i < spawnLedgerMaxEntries; i++ {
		e := &ledgerEntry{SessionID: fmt.Sprintf("u%03d", i), BootID: "boot-1", State: ledgerStateUnknown, UpdatedAt: int64(1_699_999_000_000 + i), PIDs: []ledgerProcess{{PID: 4, StartTime: "t"}}}
		if i < 2 {
			e.State = ledgerStateReaped
			e.SessionID = fmt.Sprintf("r%d", i)
			e.PIDs = []ledgerProcess{}
		}
		entries = append(entries, e)
	}
	// A reaped generation of an id whose other generation is unknown.
	entries[spawnLedgerMaxEntries-1].SessionID = "twin"
	writeLedgerFixture(t, dir, ledgerFileData{BootID: "boot-1", Entries: entries})

	l := newTestLedger(t, dir, "boot-2")
	l.probe = func(ledgerProcess) processProbeResult { return processUnknown }
	l.RunBootReap()

	l.OpenLogicalSession("new-1") // evicts r0
	l.OpenLogicalSession("new-2") // evicts r1
	ids := map[string]bool{}
	for _, e := range readLedgerFile(t, dir).Entries {
		ids[e.SessionID] = true
	}
	if ids["r0"] || ids["r1"] || !ids["new-1"] || !ids["new-2"] || !ids["u002"] {
		t.Fatalf("eviction chose wrong entries: %v", ids)
	}

	// Nothing reaped is left: "twin" is refused, and its unknown
	// generation becomes permanently uncertifiable.
	l.BeginSpawn("twin")
	l.TrackProcess("twin", proc(9), false)
	var twin []*ledgerEntry
	for _, e := range readLedgerFile(t, dir).Entries {
		if e.SessionID == "twin" {
			twin = append(twin, e)
		}
	}
	if len(twin) != 1 || twin[0].BootID != "boot-1" || !twin[0].Incomplete {
		t.Fatalf("twin generations = %+v", twin)
	}
	l3 := newTestLedger(t, dir, "boot-3")
	l3.probe = func(ledgerProcess) processProbeResult { return processGone }
	l3.RunBootReap()
	for _, id := range l3.Report(context.Background()).SessionsReaped {
		if id == "twin" {
			t.Fatalf("a refused session id was certified")
		}
	}
}

// TestUntrackWithoutDescendantProofMakesTheSessionIncomplete: once a turn's
// record is dropped, a session whose descendants cannot be proven gone
// (Unix, uncontained Windows) can never be certified by that record's
// absence — it is marked incomplete.
func TestUntrackWithoutDescendantProofMakesTheSessionIncomplete(t *testing.T) {
	dir := t.TempDir()
	l := newTestLedger(t, dir, "boot-1")
	l.descendants = func(ledgerProcess) processProbeResult { return processUnknown }
	l.OpenLogicalSession("agy")
	l.BeginSpawn("agy")
	l.TrackProcess("agy", proc(31), false)
	l.UntrackProcess("agy", 31)
	e := readLedgerFile(t, dir).Entries
	if len(e) != 1 || !e[0].Incomplete || len(e[0].PIDs) != 0 {
		t.Fatalf("entry = %+v, want incomplete", e)
	}
	l2 := newTestLedger(t, dir, "boot-2")
	l2.RunBootReap()
	if r := l2.Report(context.Background()); len(r.SessionsReaped) != 0 {
		t.Fatalf("certified without descendant proof: %+v", r)
	}
}

// TestReleaseEndsLeftoversBeforeDecidingWhatToKeep: a release asks every
// recorded process whose tree is not empty to have its leftovers ended, and
// keeps only what is still not gone afterwards.
func TestReleaseEndsLeftoversBeforeDecidingWhatToKeep(t *testing.T) {
	dir := t.TempDir()
	l := newTestLedger(t, dir, "boot-1")
	ended := map[int]bool{}
	var asked []int
	l.attachJob = func(p *os.Process, _ bool) (uintptr, bool, error) { return uintptr(p.Pid), true, nil }
	l.treeGone = func(p ledgerProcess, _ uintptr) bool { return p.PID == 1 || ended[p.PID] }
	l.endLeftovers = func(p ledgerProcess, job uintptr, owner string) bool {
		asked = append(asked, p.PID)
		if owner != sessionOwnerValue("boot-1", "s") {
			t.Fatalf("endLeftovers got owner %q", owner)
		}
		if job != uintptr(p.PID) {
			t.Fatalf("endLeftovers got job %v for PID %d", job, p.PID)
		}
		// PID 2's leftovers end; PID 3's survive (a live CLI, say).
		if p.PID == 2 {
			ended[2] = true
			return true
		}
		return false
	}
	for _, pid := range []int{1, 2, 3} {
		l.BeginSpawn("s")
		l.TrackProcess("s", proc(pid), true)
	}
	l.ReleaseSession("s")
	if !reflect.DeepEqual(asked, []int{2, 3}) {
		t.Fatalf("asked to end leftovers of %v, want [2 3] (never an empty tree)", asked)
	}
	got := readLedgerFile(t, dir).Entries
	if len(got) != 1 || len(got[0].PIDs) != 1 || got[0].PIDs[0].PID != 3 {
		t.Fatalf("kept = %+v, want only PID 3", got)
	}
}

// The spawn helpers hold each session's place in the feature-folder fence
// (worktree_busy.go). beginSessionSpawn registers the directory FIRST, and a
// refusal does nothing else: no owner stamp, no ledger spawn, no keep-awake
// hold. abortSessionSpawn releases only a session that is not running
// otherwise, the condition it already uses for the keep-awake hold, and
// releaseLedgerSession always releases.
func TestSpawnHelpersHoldTheFeatureFolderRegistration(t *testing.T) {
	keepAwake := helperFakeKeepAwake(t)
	dir := t.TempDir()
	prev := globalSpawnLedger
	globalSpawnLedger = newTestLedger(t, dir, "boot-1")
	t.Cleanup(func() { globalSpawnLedger = prev })
	work := tempRootDir(t)
	before := liveWorkDirKeys()

	// A session that started and ended.
	if err := beginSessionSpawn("t111-reg-1", nil, work); err != nil {
		t.Fatalf("beginSessionSpawn: %v", err)
	}
	assertLiveWorkDir(t, "t111-reg-1", work)
	releaseLedgerSession("t111-reg-1")
	if _, ok := liveWorkDirOf("t111-reg-1"); ok {
		t.Fatal("releaseLedgerSession kept the registration")
	}

	// A start that failed, for a session that never ran.
	if err := beginSessionSpawn("t111-reg-2", nil, work); err != nil {
		t.Fatalf("beginSessionSpawn: %v", err)
	}
	abortSessionSpawn("t111-reg-2")
	if _, ok := liveWorkDirOf("t111-reg-2"); ok {
		t.Fatal("an aborted spawn of a session that never ran kept its registration")
	}

	// A logical session keeps it across a failed turn; its end releases it.
	openLedgerLogicalSession("t111-reg-3")
	if err := registerLiveWorkDir("t111-reg-3", work); err != nil {
		t.Fatal(err)
	}
	if err := beginSessionSpawn("t111-reg-3", nil, work); err != nil {
		t.Fatalf("beginSessionSpawn: %v", err)
	}
	abortSessionSpawn("t111-reg-3")
	assertLiveWorkDir(t, "t111-reg-3", work)
	releaseLedgerSession("t111-reg-3")
	if _, ok := liveWorkDirOf("t111-reg-3"); ok {
		t.Fatal("the logical session's end kept its registration")
	}
	assertNoNewLiveWorkDirs(t, before)
	if keepAwake.holding() {
		t.Fatal("the computer is still held awake with no session")
	}

	// Refused by the fence: nothing else happens.
	release, hit, ok := fenceFeatureFolder(work)
	if !ok {
		t.Fatalf("fence refused: %s", hit)
	}
	t.Cleanup(release)
	cmd := exec.Command("x")
	cmd.Env = []string{"A=1"}
	var fenced *featureFolderFencedError
	if err := beginSessionSpawn("t111-reg-4", cmd, filepath.Join(work, "repo")); !errors.As(err, &fenced) {
		t.Fatalf("beginSessionSpawn inside a fenced folder = %v", err)
	}
	if envHasSessionOwner(cmd.Env, sessionOwnerValue(globalSpawnLedger.bootID, "t111-reg-4")) {
		t.Fatal("a refused spawn stamped its owner")
	}
	if globalSpawnLedger.HasLiveSession("t111-reg-4") {
		t.Fatal("a refused spawn reached the ledger")
	}
	for _, e := range readLedgerFile(t, dir).Entries {
		if e.SessionID == "t111-reg-4" {
			t.Fatalf("a refused spawn left a ledger entry: %+v", e)
		}
	}
	if keepAwake.holding() {
		t.Fatal("a refused spawn held the computer awake")
	}
	abortSessionSpawn("t111-reg-4") // the caller's failed-start cleanup
	assertNoNewLiveWorkDirs(t, before)
}
