// File: session_ledger.go
// -----------------------------------------------------------------------------
// Boot identity and the spawn ledger (failover Wave 4 Phase 2, row 2.2 —
// local/documents/features/ship/ORCHESTRATOR_SPEND_GUARD_AND_COMPUTER_LOSS_PLAN.md
// §4.7 and §5.2).
//
// The server has to tell "network blip, same agent process, CLI still
// running" from "agent restarted, CLI gone". Two things make that possible:
//
//   - bootId: a random id minted once per agent process start. It rides on the
//     /online report, every pong and every session error frame, so the server
//     can recognise the SAME boot (a transient drop) and a NEW one (a restart).
//     previousBootId, the last boot's id, is persisted here.
//
//   - the spawn ledger: for each CLI session this agent starts, the session id,
//     the boot that started it, and each process it spawned for it as
//     { pid, start time, process group }. Persisted atomically in the config
//     dir, bounded. An entry is removed when its session ends cleanly.
//
// At boot, before the boot-time /online, runBootReap reads the entries of
// EARLIER boots and looks up ONLY their recorded PIDs. A PID is ours only if
// it is alive AND its start time equals the recorded one, so a reused PID is
// never killed or counted. Any still ours is ended (its process group on
// Unix, its tree on Windows — normally the kill-on-close Job Object already
// did that when the old agent died). Each session is then:
//
//   - reaped    — none of its recorded processes is still ours AND everything
//     they started is provably gone: only a process that ran from its first
//     instruction inside a kill-on-close Job Object (Windows, `contained`)
//     proves that. On Unix nothing does (a setsid'd descendant leaves the
//     group unseen), so a Unix session with a recorded process is never
//     certified; it stays unproven and its run parks;
//   - surviving — one could not be ended (kept, retried every boot);
//   - unknown   — its state could not be determined (access denied, an
//     incomplete record): never listed, kept for a retry.
//
// One proof comes first and needs none of that: each entry also records the
// OS boot its agent process ran under (os_boot.go). An entry whose recorded
// OS boot is proven different from the current one ran on a machine that has
// rebooted since, which ended every process it had — so it is reaped, on
// every platform and whatever its containment, PID state, or incomplete /
// pending / unknown / surviving state, and nothing is probed or signalled.
// An entry without a recorded OS boot (written before v1.0.39) stays on the
// rules above.
//
// sessionsReaped is signed into the /online body (bootReportSignature,
// deregister.go) and a reaped entry is dropped only after an /online carrying
// it was accepted. The ledger never enumerates other processes (sessionTrees
// lists the members of a session's own job or group), reads a process's
// environment only for the session's owner marker (session_owner.go), and never
// signals anything but a recorded PID whose start time still matches. What lists
// the person's own processes, on macOS and Linux, is the leftover sweep
// (leftover_sweep*.go). It compares that one variable of their environment, on
// this computer only, and ends nothing.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"sync"
	"time"
)

// agentBootID is this process's boot id, minted once at start.
var agentBootID = newBootID()

// newBootID returns a random RFC 4122 version-4 UUID.
func newBootID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand never fails on supported platforms; fall back to the
		// clock so a boot id is still unique per process.
		return fmt.Sprintf("boot-%d-%d", time.Now().UnixNano(), os.Getpid())
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// CurrentBootID returns this agent process's boot id.
func CurrentBootID() string { return agentBootID }

// processProbeResult classifies one recorded PID.
type processProbeResult int

const (
	// processGone: not running, or running with another start time (a
	// reused PID, which is not ours).
	processGone processProbeResult = iota
	// processOurs: alive with the recorded start time.
	processOurs
	// processUnknown: the state could not be read.
	processUnknown
)

const (
	spawnLedgerFileName = "session-ledger.json"
	spawnLedgerVersion  = 1
	// spawnLedgerMaxEntries bounds the file. It equals the most session ids
	// terminal-service accepts per /online list, so a report always fits.
	// Evicting an entry is always safe: an unlisted session is never
	// certified, it only stays unproven.
	spawnLedgerMaxEntries = 200
	// spawnLedgerMaxPIDs bounds one session's recorded processes. A session
	// that spawns more is marked incomplete and is never certified reaped.
	spawnLedgerMaxPIDs = 16
	// spawnLedgerMaxAge drops an earlier boot's unresolved entry. Far beyond
	// the longest a run waits for a lost computer (72 h).
	spawnLedgerMaxAge = 7 * 24 * time.Hour
	// spawnLedgerMaxBootHistory bounds the boots the file remembers.
	spawnLedgerMaxBootHistory = 32
	// bootReapKillWait bounds the wait for one ended process to disappear.
	bootReapKillWait = 3 * time.Second
)

// Ledger entry states for an EARLIER boot's session.
const (
	ledgerStateLive      = ""          // current boot, session open
	ledgerStateReaped    = "reaped"    // proven gone, awaiting an accepted /online
	ledgerStateSurviving = "surviving" // a process could not be ended
	ledgerStateUnknown   = "unknown"   // could not be determined
)

type ledgerProcess struct {
	PID       int    `json:"pid"`
	StartTime string `json:"startTime"`
	// PGID is the process group the process leads (Unix), 0 otherwise.
	PGID int `json:"pgid,omitempty"`
	// Contained: the process was in a kill-on-close Job Object (Windows), so
	// the agent's death ended every descendant it started.
	Contained bool `json:"contained,omitempty"`
}

type ledgerEntry struct {
	SessionID string          `json:"sessionId"`
	BootID    string          `json:"bootId"`
	PIDs      []ledgerProcess `json:"pids"`
	// Logical marks a session that lives in the agent between processes (an
	// Antigravity / OpenCode session spawns one process per turn). Such an
	// entry stays while the session is open, with no PIDs between turns.
	Logical bool `json:"logical,omitempty"`
	// PendingSpawns counts spawns begun but not yet recorded. A crash inside
	// that window leaves a process the ledger never saw, so an entry with a
	// pending spawn is never certified.
	PendingSpawns int `json:"pendingSpawns,omitempty"`
	// Incomplete marks an entry missing a process (no start time could be
	// read, or the PID cap was hit): never certified.
	Incomplete bool `json:"incomplete,omitempty"`
	// Released marks a session that ENDED while its group / job still held
	// processes, so ReleaseSession kept the entry as reap evidence. The
	// session is over; what survives is a leftover process tree. The reap
	// paths want this entry, the load report's session count does not.
	Released  bool   `json:"released,omitempty"`
	State     string `json:"state,omitempty"`
	UpdatedAt int64  `json:"updatedAt"`
	// OSBoot is the OS boot identity the entry's agent process ran under
	// ("<kind>:<value>", os_boot.go) and OSUptimeMs the time since that boot
	// when it was read. Refreshed on every change of a current-boot entry;
	// absent when unreadable and in entries written before v1.0.39.
	OSBoot     string `json:"osBoot,omitempty"`
	OSUptimeMs int64  `json:"osUptimeMs,omitempty"`
	// UnrecordedGeneration: a later generation of this session id could not
	// be recorded (the ledger was full). This entry's OS boot says nothing
	// about when that generation ran, so the OS-reboot proof never applies.
	UnrecordedGeneration bool `json:"unrecordedGeneration,omitempty"`
	// unrecorded: the processes of this boot that PIDs misses (Incomplete), until
	// they are untracked. Not in the file.
	unrecorded []int
}

// bootHistoryEntry is one boot of the app. It tells the leftover sweep which
// owner markers are this app's.
type bootHistoryEntry struct {
	BootID string `json:"bootId"`
	// StartedAtMs is 0 for a boot that a build without the history recorded.
	StartedAtMs int64 `json:"startedAtMs"`
}

type ledgerFileData struct {
	Version int            `json:"version"`
	BootID  string         `json:"bootId"`
	Entries []*ledgerEntry `json:"entries"`
	// BootHistory is oldest first and ends with BootID. An older build that
	// rewrites the file drops it, which only makes fewer markers recognisable.
	BootHistory []bootHistoryEntry `json:"bootHistory,omitempty"`
}

// spawnLedger is the in-memory ledger, mirrored to disk on every change.
type spawnLedger struct {
	mu     sync.Mutex
	path   func() string
	bootID string

	loaded     bool
	prevBootID string
	boots      []bootHistoryEntry
	entries    []*ledgerEntry
	// droppedThisBoot: a session of this boot is in no entry, because the ledger
	// was full.
	droppedThisBoot bool
	jobs            map[int]uintptr // pid → Job Object handle (Windows)
	// jobStarts is pid → the start time of the process its job was made for. A
	// kept record can name the same PID, and the job is not that one's.
	jobStarts map[int]string
	// overTrees holds the records whose whole tree sessionTrees saw gone. Their
	// PIDs and group ids may be anybody's now. Replaced, never changed.
	overTrees map[ledgerProcess]bool

	reapStarted bool
	reapDone    chan struct{}

	// Seams for tests.
	now        func() time.Time
	writeFile  func(path string, data []byte) error
	startToken func(pid int) (string, error)
	probe      func(ledgerProcess) processProbeResult
	end        func(ledgerProcess, time.Duration) processProbeResult
	// descendants answers, for a recorded process that is itself gone,
	// whether what it started can be proven gone too (its process group on
	// Unix, its kill-on-close job on Windows).
	descendants func(ledgerProcess) processProbeResult
	attachJob   func(proc *os.Process, suspended bool) (job uintptr, contained bool, err error)
	// treeGone: an exited process's group (Unix) / job (Windows) is empty.
	treeGone func(p ledgerProcess, job uintptr) bool
	// endLeftovers ends what a session left behind once its own process is
	// gone: its process group (Unix) / everything in its Job Object
	// (Windows). It never touches a recorded process that is still alive, and
	// reports whether the tree is empty afterwards.
	endLeftovers func(p ledgerProcess, job uintptr, owner string) bool
	// acquireOwnership takes the ledger's lock file for this process's life.
	// A second live agent on the same config dir (Linux has no instance
	// guard) must never reap or rewrite the first one's ledger.
	acquireOwnership func() bool
	disabled         bool
	lockFile         *os.File // held (locked) for the life of the process
	releaseJob       func(uintptr)
	groupOf          func(*os.Process) int
	// osBoot reads the current OS boot identity (os_boot.go).
	osBoot func() osBootStamp
}

func newSpawnLedger(path func() string, bootID string) *spawnLedger {
	l := &spawnLedger{
		path:         path,
		bootID:       bootID,
		jobs:         make(map[int]uintptr),
		jobStarts:    make(map[int]string),
		reapDone:     make(chan struct{}),
		now:          time.Now,
		writeFile:    writeLedgerFileAtomic,
		startToken:   processStartToken,
		probe:        probeRecordedProcess,
		end:          endRecordedProcess,
		descendants:  probeRecordedDescendants,
		attachJob:    attachSessionJob,
		treeGone:     processTreeGone,
		endLeftovers: endLeftoverProcessTree,
		releaseJob:   releaseSessionJob,
		groupOf:      processGroupOf,
		osBoot:       readOSBootStamp,
	}
	l.acquireOwnership = func() bool {
		f := acquireLedgerLock(l.path() + ".lock")
		l.lockFile = f
		return f != nil
	}
	return l
}

// globalSpawnLedger is the agent's ledger, in the config dir.
var globalSpawnLedger = newSpawnLedger(func() string {
	return filepath.Join(GetConfigDir(), spawnLedgerFileName)
}, agentBootID)

// writeLedgerFileAtomic writes data to a temp file in the same directory,
// flushes it, and renames it over path, so a crash leaves either the old or
// the new ledger, never a torn one.
func writeLedgerFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".session-ledger-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := atomicReplaceConfigFile(tmpName, path); err != nil {
		cleanup()
		return err
	}
	return nil
}

// loadLocked reads the file once. A missing or unreadable file starts empty:
// the ledger can then certify nothing from earlier boots, which is the safe
// direction (unlisted sessions stay unproven).
func (l *spawnLedger) loadLocked() {
	if l.loaded {
		return
	}
	l.loaded = true
	if !l.acquireOwnership() {
		// Another live agent owns this ledger: this process neither reads,
		// reaps nor writes it. Its own sessions stay unrecorded, which can
		// only leave them unproven (never falsely reaped).
		l.disabled = true
		fmt.Printf("%s[ledger] Another agent process owns the spawn ledger — boot reap and session recording disabled for this process%s\n",
			colorYellow, colorReset)
		return
	}
	var data ledgerFileData
	defer func() { l.rememberBootsLocked(data.BootHistory, data.BootID) }()
	raw, err := os.ReadFile(l.path())
	if err != nil {
		if !os.IsNotExist(err) {
			fmt.Printf("%s[ledger] Could not read the spawn ledger: %v%s\n", colorYellow, err, colorReset)
		}
		return
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		fmt.Printf("%s[ledger] Spawn ledger unreadable, starting empty: %v%s\n", colorYellow, err, colorReset)
		data = ledgerFileData{}
		return
	}
	if data.BootID != l.bootID {
		l.prevBootID = data.BootID
	}
	for _, e := range data.Entries {
		if e == nil || e.SessionID == "" || e.BootID == "" {
			continue
		}
		// An entry that claims this boot was not written by this process
		// (a boot id is minted per process); it cannot be trusted as live.
		if e.BootID == l.bootID {
			continue
		}
		l.entries = append(l.entries, e)
	}
}

// rememberBootsLocked sets the boot history: what the file held, the boot that
// wrote the file when its history lacks it, and this boot.
func (l *spawnLedger) rememberBootsLocked(saved []bootHistoryEntry, previous string) {
	known := map[string]bool{"": true, l.bootID: true}
	for _, b := range append(slices.Clone(saved), bootHistoryEntry{BootID: previous}) {
		if !known[b.BootID] {
			known[b.BootID] = true
			l.boots = append(l.boots, b)
		}
	}
	l.boots = append(l.boots, bootHistoryEntry{BootID: l.bootID, StartedAtMs: l.now().UnixMilli()})
	l.boots = l.boots[max(0, len(l.boots)-spawnLedgerMaxBootHistory):]
}

// BootHistory answers the boots the ledger remembers, oldest first. It is empty
// while another app process owns the ledger.
func (l *spawnLedger) BootHistory() []bootHistoryEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loadLocked()
	return slices.Clone(l.boots)
}

// CurrentBootFullyRecorded reports whether every session of this boot has an
// entry. Without that, a session with no live entry may still be running.
func (l *spawnLedger) CurrentBootFullyRecorded() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loadLocked()
	return !l.disabled && !l.droppedThisBoot
}

// releasedGroup reports whether pgid is the recorded process group of a session
// that was released with processes left in it.
func (l *spawnLedger) releasedGroup(sessionID string, pgid int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return pgid > 0 && slices.ContainsFunc(l.entries, func(e *ledgerEntry) bool {
		return e.Released && e.SessionID == sessionID &&
			slices.ContainsFunc(e.PIDs, func(p ledgerProcess) bool { return p.PGID == pgid })
	})
}

// persistLocked mirrors the ledger to disk. Failures are logged, never fatal:
// the agent must keep running sessions, and a stale ledger file can only
// under-certify (see the PendingSpawns / Incomplete guards).
func (l *spawnLedger) persistLocked() {
	if l.disabled {
		return
	}
	data := ledgerFileData{Version: spawnLedgerVersion, BootID: l.bootID, Entries: l.entries, BootHistory: l.boots}
	if data.Entries == nil {
		data.Entries = []*ledgerEntry{}
	}
	raw, err := json.Marshal(data)
	if err != nil {
		fmt.Printf("%s[ledger] Could not encode the spawn ledger: %v%s\n", colorRed, err, colorReset)
		return
	}
	if err := l.writeFile(l.path(), raw); err != nil {
		fmt.Printf("%s[ledger] Could not write the spawn ledger: %v%s\n", colorRed, err, colorReset)
	}
}

func (l *spawnLedger) findLocked(sessionID, bootID string) (int, *ledgerEntry) {
	for i, e := range l.entries {
		if e.SessionID == sessionID && e.BootID == bootID {
			return i, e
		}
	}
	return -1, nil
}

func (l *spawnLedger) removeAtLocked(i int) {
	l.entries = append(l.entries[:i], l.entries[i+1:]...)
}

// currentLocked returns this boot's entry for sessionID, creating it (and
// evicting the oldest entry when the ledger is full).
func (l *spawnLedger) currentLocked(sessionID string) *ledgerEntry {
	if _, e := l.findLocked(sessionID, l.bootID); e != nil {
		return e
	}
	for len(l.entries) >= spawnLedgerMaxEntries {
		// Only already-reaped evidence may be evicted (oldest first):
		// dropping it only loses a proof. An unresolved generation (live,
		// pending, incomplete, unknown, surviving) is never evicted — it is
		// what keeps a reaped entry of the same id from being certified.
		oldest := -1
		for i, e := range l.entries {
			if e.BootID == l.bootID || e.State != ledgerStateReaped {
				continue
			}
			if oldest < 0 || e.UpdatedAt < l.entries[oldest].UpdatedAt {
				oldest = i
			}
		}
		if oldest < 0 {
			// Full of unresolved entries: refuse to record this session
			// (it can then never be certified) and make every other
			// generation of its id permanently uncertifiable too, so an
			// unrecorded process can never be vouched for through them.
			l.droppedThisBoot = true
			for _, e := range l.entries {
				if e.SessionID == sessionID {
					e.Incomplete = true
					e.UnrecordedGeneration = true
				}
			}
			fmt.Printf("%s[ledger] Spawn ledger full of unresolved sessions — session %s is not recorded and will never be reported reaped%s\n",
				colorYellow, sessionID, colorReset)
			return nil
		}
		l.removeAtLocked(oldest)
	}
	e := &ledgerEntry{SessionID: sessionID, BootID: l.bootID, PIDs: []ledgerProcess{}}
	l.entries = append(l.entries, e)
	return e
}

// touch marks a current-boot entry changed and stamps it with the OS boot it
// runs under: this agent process lives inside one OS boot, so every process
// the entry records was started under it. A failed read keeps the last stamp
// (still this OS boot's); an entry never stamped cannot use the OS-reboot
// proof.
func (l *spawnLedger) touch(e *ledgerEntry) {
	e.UpdatedAt = l.now().UnixMilli()
	if e.BootID != l.bootID {
		return
	}
	if s := l.osBoot(); s.ID != "" {
		e.OSBoot, e.OSUptimeMs = s.ID, s.UptimeMs
	}
}

// osBootStampRefreshInterval is how often the running agent re-stamps its
// open entries (RefreshOSBootStamps).
const osBootStampRefreshInterval = 5 * time.Minute

// RefreshOSBootStamps re-reads the OS boot identity and re-stamps this boot's
// entries. Only the wall-clock kinds change (their since-boot counter
// grows): a recorded counter close to the old boot's whole uptime is what
// lets the next OS boot's agent, starting below it, prove the reboot
// (os_boot.go). Earlier boots' entries are never touched; nothing is written
// when nothing changed.
func (l *spawnLedger) RefreshOSBootStamps() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.loaded || l.disabled {
		return
	}
	s := l.osBoot()
	if s.ID == "" {
		return
	}
	changed := false
	for _, e := range l.entries {
		if e.BootID != l.bootID || (e.OSBoot == s.ID && e.OSUptimeMs == s.UptimeMs) {
			continue
		}
		e.OSBoot, e.OSUptimeMs = s.ID, s.UptimeMs
		changed = true
	}
	if changed {
		l.persistLocked()
	}
}

// startOSBootStampRefresher runs RefreshOSBootStamps every interval until
// stop is closed.
func startOSBootStampRefresher(l *spawnLedger, every time.Duration, stop <-chan struct{}) {
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				l.RefreshOSBootStamps()
			case <-stop:
				return
			}
		}
	}()
}

// OpenLogicalSession records a session that spawns one process per turn.
func (l *spawnLedger) OpenLogicalSession(sessionID string) {
	if sessionID == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loadLocked()
	e := l.currentLocked(sessionID)
	if e == nil {
		l.persistLocked()
		return
	}
	e.Logical = true
	l.reopenLocked(e)
	l.touch(e)
	l.persistLocked()
}

// BeginSpawn is called immediately before a session's process is started.
func (l *spawnLedger) BeginSpawn(sessionID string) {
	if sessionID == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loadLocked()
	e := l.currentLocked(sessionID)
	if e == nil {
		l.persistLocked()
		return
	}
	e.PendingSpawns++
	l.touch(e)
	l.persistLocked()
}

// AbortSpawn undoes BeginSpawn when Start failed.
func (l *spawnLedger) AbortSpawn(sessionID string) {
	if sessionID == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loadLocked()
	i, e := l.findLocked(sessionID, l.bootID)
	if e == nil {
		return
	}
	if e.PendingSpawns > 0 {
		e.PendingSpawns--
	}
	if !e.Logical && e.PendingSpawns == 0 && len(e.PIDs) == 0 {
		l.removeAtLocked(i)
	} else {
		l.touch(e)
	}
	l.persistLocked()
}

// HasLiveSession reports whether this boot's entry for sessionID still
// describes a running session: present and not released.
func (l *spawnLedger) HasLiveSession(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loadLocked()
	_, e := l.findLocked(sessionID, l.bootID)
	return e != nil && !e.Released
}

// TrackProcess records a started process for sessionID (after BeginSpawn)
// and, on Windows, puts it in its kill-on-close Job Object. suspended says the
// process was created suspended (beginSessionSpawn): it is then assigned to
// the job BEFORE it runs, and resumed here whatever else fails.
func (l *spawnLedger) TrackProcess(sessionID string, proc *os.Process, suspended bool) {
	if proc == nil || proc.Pid <= 0 {
		return
	}
	// First, whatever the session id: a suspended process must be resumed.
	// Only a process assigned before it ran is "contained" (no child of it
	// can have been created outside the job).
	job, contained, jobErr := l.attachJob(proc, suspended)
	if jobErr != nil {
		fmt.Printf("%s[ledger] Could not put session %s (PID %d) in a kill-on-close job: %v%s\n",
			colorYellow, sessionID, proc.Pid, jobErr, colorReset)
	}
	if sessionID == "" {
		if job != 0 {
			l.releaseJob(job)
		}
		return
	}
	token, tokenErr := l.startToken(proc.Pid)
	pgid := l.groupOf(proc)

	l.mu.Lock()
	defer l.mu.Unlock()
	l.loadLocked()
	if job != 0 {
		if old, ok := l.jobs[proc.Pid]; ok {
			l.releaseJob(old)
		}
		l.jobs[proc.Pid] = job
		l.jobStarts[proc.Pid] = token
	}
	e := l.currentLocked(sessionID)
	l.reopenLocked(e)
	if e == nil {
		// Unrecorded (ledger full): the job still protects the tree while
		// the agent lives; UntrackProcess releases it.
		l.persistLocked()
		return
	}
	if e.PendingSpawns > 0 {
		e.PendingSpawns--
	}
	switch {
	case tokenErr != nil || token == "":
		e.Incomplete = true
		fmt.Printf("%s[ledger] No start time for session %s PID %d (%v): it will never be reported reaped%s\n",
			colorYellow, sessionID, proc.Pid, tokenErr, colorReset)
		e.unrecorded = append(e.unrecorded, proc.Pid)
	case len(e.PIDs) >= spawnLedgerMaxPIDs:
		e.Incomplete = true
		e.unrecorded = append(e.unrecorded, proc.Pid)
	default:
		e.PIDs = append(e.PIDs, ledgerProcess{PID: proc.Pid, StartTime: token, PGID: pgid, Contained: contained})
	}
	l.touch(e)
	l.persistLocked()
}

// UntrackProcess forgets one process of an open session after it exited (a
// per-turn process). The session's entry stays.
func (l *spawnLedger) UntrackProcess(sessionID string, pid int) {
	if sessionID == "" || pid <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loadLocked()
	i, e := l.findLocked(sessionID, l.bootID)
	if e == nil {
		l.releaseJobLocked(pid)
		return
	}
	e.unrecorded = slices.DeleteFunc(e.unrecorded, func(p int) bool { return p == pid })
	kept := e.PIDs[:0]
	for _, p := range e.PIDs {
		if p.PID != pid {
			kept = append(kept, p)
			continue
		}
		// The turn's leader exited, but a tool it started may still run in
		// its group / job. Keep the record (and the kill-on-close job) until
		// that is proven empty: the next boot then sees a live group (never
		// "reaped"), or the job ends the tool if the agent dies.
		if !l.treeGone(p, l.jobs[pid]) {
			fmt.Printf("%s[ledger] Session %s: PID %d exited but left processes in its group/job; kept for the boot reap%s\n",
				colorYellow, sessionID, pid, colorReset)
			kept = append(kept, p)
			continue
		}
		// The record goes, but whether everything it started is gone
		// cannot always be proven (Unix; an uncontained Windows process).
		// Then the still-open session can never be certified by the
		// absence of this record: it becomes incomplete.
		if l.descendants(p) != processGone {
			e.Incomplete = true
		}
		l.releaseJobLocked(pid)
	}
	e.PIDs = kept
	// A turn that outlived its session's release re-created a bare entry;
	// nothing is left to own once its process is gone.
	if !e.Logical && e.PendingSpawns == 0 && len(e.PIDs) == 0 {
		l.removeAtLocked(i)
	} else {
		l.touch(e)
	}
	l.persistLocked()
}

// TurnTreeAlive reports whether one turn's process tree — the recorded
// process, and what it started in its process group (Unix) / kill-on-close
// Job Object (Windows) — may still be running. It never looks at any other
// process: an unrelated agy (a usage probe) is not this turn's.
//
// UntrackProcess keeps a record only while its tree is not proven empty, so a
// missing record means the tree was proven gone. Without a record (the ledger
// is disabled or full) the group / job is asked directly; a tree that cannot
// be asked about is reported gone rather than blocking the session forever.
func (l *spawnLedger) TurnTreeAlive(sessionID string, pid int) bool {
	if pid <= 0 {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	job := l.jobs[pid]
	if !l.disabled {
		l.loadLocked()
		if _, e := l.findLocked(sessionID, l.bootID); e != nil {
			for _, p := range e.PIDs {
				if p.PID == pid {
					return !l.treeGone(p, job)
				}
			}
		}
		if job == 0 {
			return false
		}
	}
	if runtime.GOOS == "windows" && job == 0 {
		return false
	}
	// agy leads its own process group (Setsid), so its group id is its PID.
	return !l.treeGone(ledgerProcess{PID: pid, PGID: pid}, job)
}

// EndTurnLeftovers ends what one turn's recorded process left in its group /
// job once that process itself is gone (endLeftovers never touches a live
// recorded process). Used while a stopped turn's tree is being waited out.
func (l *spawnLedger) EndTurnLeftovers(sessionID string, pid int) {
	if l.endLeftovers == nil || pid <= 0 {
		return
	}
	l.mu.Lock()
	var target *ledgerProcess
	var job uintptr
	if !l.disabled {
		l.loadLocked()
		if _, e := l.findLocked(sessionID, l.bootID); e != nil {
			for _, p := range e.PIDs {
				if p.PID == pid {
					p := p
					target, job = &p, l.jobs[pid]
				}
			}
		}
	}
	l.mu.Unlock()
	if target != nil {
		l.endLeftovers(*target, job, sessionOwnerValue(l.bootID, sessionID))
	}
}

// ownedSessionProcess is one recorded process of a session that is open in
// this agent boot, with its Job Object (Windows; 0 elsewhere or when the
// assignment failed).
type ownedSessionProcess struct {
	SessionID string
	Process   ledgerProcess
	Job       uintptr
}

// SessionOfProcess names the open session of THIS boot that process pid
// belongs to: one of its parent processes is a recorded session process and
// its owner marker agrees (macOS / Linux), or the session's Job Object holds
// it (Windows) — findOwningSession, process_ownership_*.go. A session that
// was released, an earlier boot's, and a process the agent did not start
// answer false. The app's local endpoint decides who is calling with it
// (session_endpoint.go).
func (l *spawnLedger) SessionOfProcess(pid int) (string, bool) {
	if pid <= 0 {
		return "", false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loadLocked()
	var owned []ownedSessionProcess
	for _, e := range l.entries {
		if e.BootID != l.bootID || e.Released || e.State != ledgerStateLive {
			continue
		}
		for _, p := range e.PIDs {
			owned = append(owned, ownedSessionProcess{SessionID: e.SessionID, Process: p, Job: l.jobs[p.PID]})
		}
	}
	return findOwningSession(pid, owned, l.bootID)
}

func sessionTurnTreeAlive(sessionID string, pid int) bool {
	return globalSpawnLedger.TurnTreeAlive(sessionID, pid)
}

// ReleaseSession removes this boot's entry for a session that ended cleanly
// (the removeSession / removeSessionIfSame points of every manager).
func (l *spawnLedger) ReleaseSession(sessionID string) {
	if sessionID == "" {
		return
	}
	// Ending a session ends everything it started: a CLI's shell commands,
	// tool and MCP servers, a dev server it launched. The END paths stop the
	// CLI's own process (most of them by PID only), so whatever it left in its
	// group / job would otherwise run on, on Windows until the agent exits and
	// on macOS / Linux until the computer restarts.
	l.endLeftoversOf(sessionID)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loadLocked()
	i, e := l.findLocked(sessionID, l.bootID)
	if e == nil {
		return
	}
	// A session ending does not prove its tree ended: a CLI may have left a
	// daemonized child, or a turn a tool. Keep every record whose group
	// (Unix) / job (Windows) is not proven empty — with its kill-on-close job
	// — so the next boot never certifies the session on the record's absence
	// and an agent death still ends what the job holds.
	kept := e.PIDs[:0]
	for _, p := range e.PIDs {
		if l.treeGone(p, l.jobs[p.PID]) {
			l.releaseJobLocked(p.PID)
			continue
		}
		fmt.Printf("%s[ledger] Session %s ended but PID %d's group/job still holds processes; kept for the boot reap%s\n",
			colorYellow, sessionID, p.PID, colorReset)
		kept = append(kept, p)
	}
	if len(kept) == 0 {
		l.removeAtLocked(i)
	} else {
		e.PIDs = kept
		e.Logical = false
		e.PendingSpawns = 0
		e.unrecorded = nil
		e.Released = true
		l.touch(e)
	}
	l.persistLocked()
}

// endLeftoversOf ends, outside the lock, the leftover tree of every recorded
// process of this boot's entry for the session whose group / job still holds
// processes. The bounded wait in endLeftovers must not hold the ledger lock
// every spawn takes; the release that follows re-reads the entry and keeps
// only what is still not gone.
func (l *spawnLedger) endLeftoversOf(sessionID string) {
	if l.endLeftovers == nil {
		return
	}
	type target struct {
		p   ledgerProcess
		job uintptr
	}
	var targets []target
	l.mu.Lock()
	l.loadLocked()
	if _, e := l.findLocked(sessionID, l.bootID); e != nil {
		for _, p := range e.PIDs {
			job := l.jobs[p.PID]
			if l.treeGone(p, job) {
				continue
			}
			targets = append(targets, target{p, job})
		}
	}
	l.mu.Unlock()
	for _, t := range targets {
		if l.endLeftovers(t.p, t.job, sessionOwnerValue(l.bootID, sessionID)) {
			fmt.Printf("%s[ledger] Session %s ended: stopped the processes PID %d left running%s\n",
				colorYellow, sessionID, t.p.PID, colorReset)
		}
	}
}

// reopenLocked marks a retained entry as a live session again.
//
// A REUSED ID IS A LIVE SESSION AGAIN — but only once it PROVES it. Session
// ids are reused within a boot, and the entry may be one ReleaseSession kept
// because the old session left a process behind; `Released` has to come off,
// or the replacement stays out of `loadCounts` for the rest of the boot.
//
// The proof is a tracked process or an opened logical session, NEVER a begun
// spawn. `BeginSpawn` runs before `cmd.Start`, and on a failed start
// `AbortSpawn` keeps the entry — the old PIDs are still in it — decrements
// `PendingSpawns` and restores nothing. Clearing on the intention therefore
// reported a live session that never started, for the whole boot: the same
// over-reporting this field exists to prevent, moved one path along. Hanging
// the clear on the proof makes an aborted spawn a no-op by construction,
// rather than by a matching correction in `AbortSpawn`. (Codex, PR #232.)
//
// The cost is that a reused id is uncounted for its spawn window —
// milliseconds — against over-reporting for the rest of the boot.
func (l *spawnLedger) reopenLocked(e *ledgerEntry) {
	if e != nil {
		e.Released = false
	}
}

func (l *spawnLedger) releaseJobLocked(pid int) {
	if job, ok := l.jobs[pid]; ok {
		l.releaseJob(job)
		delete(l.jobs, pid)
		delete(l.jobStarts, pid)
	}
}

// bootReapClass is the classification of one earlier-boot entry.
type bootReapClass int

const (
	reapClassReaped bootReapClass = iota
	reapClassSurviving
	reapClassUnknown
)

// classifyEarlierEntry looks up ONLY the entry's recorded PIDs, ends any
// still ours, and classifies the session.
func (l *spawnLedger) classifyEarlierEntry(e ledgerEntry) bootReapClass {
	if e.State == ledgerStateReaped {
		return reapClassReaped
	}
	// A pending spawn or an incomplete record may hide a process the ledger
	// never saw: never certifiable. Kept as an unknown tombstone (not
	// dropped) so it also blocks a reaped entry of the same session id in
	// another generation; the age limit removes it eventually.
	if e.PendingSpawns > 0 || e.Incomplete {
		return reapClassUnknown
	}
	surviving, unknown := false, false
	for _, p := range e.PIDs {
		switch l.probe(p) {
		case processGone:
			// The recorded process is gone, but a tool it started may not be:
			// only a group / job that is provably empty counts. Anything else
			// is not ours to kill (it is not a recorded PID) and not proof.
			if l.descendants(p) != processGone {
				unknown = true
			}
			continue
		case processUnknown:
			unknown = true
			continue
		}
		// Still ours: end it (group / tree), then re-check.
		switch l.end(p, bootReapKillWait) {
		case processGone:
			fmt.Printf("%s[boot-reap] Ended PID %d left by session %s (boot %s)%s\n",
				colorYellow, p.PID, e.SessionID, e.BootID, colorReset)
			// Ended, but a descendant that escaped the kill is still not
			// proven gone: the same rule as a process found already gone.
			if l.descendants(p) != processGone {
				unknown = true
			}
		case processUnknown:
			unknown = true
		default:
			surviving = true
			fmt.Printf("%s[boot-reap] PID %d of session %s would not end; will retry next boot%s\n",
				colorRed, p.PID, e.SessionID, colorReset)
		}
	}
	switch {
	case surviving:
		return reapClassSurviving
	case unknown:
		return reapClassUnknown
	default:
		return reapClassReaped
	}
}

// rebootProvesReaped: the entry ran under an OS boot proven different from
// the current one, so the reboot ended every process it had. Nothing is
// looked up. A refused later generation of its id (UnrecordedGeneration) may
// have run under any OS boot, so it keeps the entry out of this proof.
func rebootProvesReaped(e ledgerEntry, current osBootStamp) bool {
	if e.UnrecordedGeneration {
		return false
	}
	return osBootRebootProven(osBootStamp{ID: e.OSBoot, UptimeMs: e.OSUptimeMs}, current)
}

// RunBootReap classifies every earlier boot's session. Call once at boot,
// before the boot-time /online (and before any session can start).
func (l *spawnLedger) RunBootReap() {
	l.mu.Lock()
	if l.reapStarted {
		l.mu.Unlock()
		<-l.reapDone
		return
	}
	l.reapStarted = true
	l.loadLocked()
	if l.disabled {
		l.mu.Unlock()
		close(l.reapDone)
		return
	}
	cutoff := l.now().Add(-spawnLedgerMaxAge).UnixMilli()
	type work struct {
		sessionID, bootID string
		snapshot          ledgerEntry
	}
	var todo []work
	for _, e := range l.entries {
		if e.BootID == l.bootID {
			continue
		}
		snap := *e
		snap.PIDs = append([]ledgerProcess(nil), e.PIDs...)
		todo = append(todo, work{e.SessionID, e.BootID, snap})
	}
	l.mu.Unlock()
	defer close(l.reapDone)

	// The OS boot this agent runs under, read once. Unreadable: no entry is
	// proven reaped by a reboot this boot.
	currentOSBoot := l.osBoot()
	if currentOSBoot.ID == "" {
		fmt.Printf("%s[boot-reap] No OS boot identity readable — no session can be proven reaped by a reboot%s\n",
			colorYellow, colorReset)
	}
	results := make(map[[2]string]bootReapClass, len(todo))
	var rebooted int
	for _, w := range todo {
		key := [2]string{w.sessionID, w.bootID}
		// An OS reboot since the entry's OS boot ended every process it had:
		// reaped, and nothing is probed or ended — a PID the entry recorded
		// can only name another process now.
		if w.snapshot.State != ledgerStateReaped && rebootProvesReaped(w.snapshot, currentOSBoot) {
			fmt.Printf("%s[boot-reap] Session %s (boot %s) ran under an earlier OS boot (%s; now %s) — reaped by the reboot%s\n",
				colorYellow, w.sessionID, w.bootID, w.snapshot.OSBoot, currentOSBoot.ID, colorReset)
			results[key] = reapClassReaped
			rebooted++
			continue
		}
		results[key] = l.classifyEarlierEntry(w.snapshot)
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	kept := l.entries[:0]
	var reaped, surviving int
	for _, e := range l.entries {
		class, ok := results[[2]string{e.SessionID, e.BootID}]
		if !ok {
			kept = append(kept, e)
			continue
		}
		switch class {
		case reapClassReaped:
			e.State = ledgerStateReaped
			e.PIDs = []ledgerProcess{}
			reaped++
		case reapClassSurviving:
			e.State = ledgerStateSurviving
			surviving++
		case reapClassUnknown:
			e.State = ledgerStateUnknown
		}
		// An unresolved entry is retried every boot, but not forever.
		if class != reapClassReaped && e.UpdatedAt > 0 && e.UpdatedAt < cutoff {
			continue
		}
		kept = append(kept, e)
	}
	l.entries = kept
	l.persistLocked()
	fmt.Printf("%s[boot-reap] boot %s (previous %q): %d session(s) reaped (%d by an OS reboot), %d surviving%s\n",
		colorCyan, l.bootID, l.prevBootID, reaped, rebooted, surviving, colorReset)
}

// bootReport is the boot identity and restart report sent on /online.
type bootReport struct {
	BootID            string
	PreviousBootID    string
	SessionsReaped    []string
	SessionsSurviving []string
}

// Report returns the current report. While the boot reap is still running it
// waits for it until ctx ends; a report taken before the reap finished (or
// when it never ran) carries the boot id only, and the next /online carries
// the rest.
func (l *spawnLedger) Report(ctx context.Context) bootReport {
	l.mu.Lock()
	started := l.reapStarted
	l.mu.Unlock()
	finished := false
	if started {
		select {
		case <-l.reapDone:
			finished = true
		case <-ctx.Done():
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	r := bootReport{
		BootID:            l.bootID,
		SessionsReaped:    []string{},
		SessionsSurviving: []string{},
	}
	if !finished {
		return r
	}
	r.PreviousBootID = l.prevBootID
	seenR, seenS := map[string]bool{}, map[string]bool{}
	// unresolved: a session id with ANY entry that is not proven reaped
	// (surviving, unknown, or open in this boot). A reaped entry of the same
	// id then certifies nothing: another generation may still act.
	unresolved := map[string]bool{}
	for _, e := range l.entries {
		if e.BootID == l.bootID || e.State != ledgerStateReaped {
			unresolved[e.SessionID] = true
		}
		if e.BootID == l.bootID {
			continue
		}
		switch e.State {
		case ledgerStateReaped:
			if !seenR[e.SessionID] {
				seenR[e.SessionID] = true
				r.SessionsReaped = append(r.SessionsReaped, e.SessionID)
			}
		case ledgerStateSurviving:
			if !seenS[e.SessionID] {
				seenS[e.SessionID] = true
				r.SessionsSurviving = append(r.SessionsSurviving, e.SessionID)
			}
		}
	}
	filtered := r.SessionsReaped[:0]
	for _, id := range r.SessionsReaped {
		if !unresolved[id] {
			filtered = append(filtered, id)
		}
	}
	r.SessionsReaped = filtered
	sort.Strings(r.SessionsReaped)
	sort.Strings(r.SessionsSurviving)
	return r
}

// loadCounts reports what this agent is running on this computer RIGHT NOW,
// for the load report (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md §6.1:
// "number of AI Expedite CLI processes and active agents").
//
// Only THIS boot's entries count: an earlier boot's entry is evidence about a
// process that is gone or unaccounted for, never a running one. `pids` are the
// processes those sessions still hold, so the caller can total their RSS;
// a logical session between turns legitimately holds none.
//
// A RELEASED ENTRY IS NOT A SESSION, BUT ITS PROCESSES ARE STILL REAL. When a
// session ends having left something in its group / job, ReleaseSession keeps
// the entry for the boot reap — with `State` still `live`, because the reap
// paths need it that way. Counting it as a session told the server a finished
// session was running for the rest of this process's life, and that is exactly
// the Phase 0 number parallelism will later be sized on. Its surviving PIDs do
// still occupy memory on this computer, so they stay in `pids`: the count drops
// the session, never the resources. (Codex, PR #231.)
//
// Read-only — it never loads the file, creates an entry or touches a stamp, so
// a report can never alter the reap evidence it walks past.
func (l *spawnLedger) loadCounts() (sessions int, pids []int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, e := range l.entries {
		if e.BootID != l.bootID {
			continue
		}
		if !e.Released {
			sessions++
		}
		for _, p := range e.PIDs {
			if p.PID > 0 {
				pids = append(pids, p.PID)
			}
		}
	}
	return sessions, pids
}

// sessionTree is the processes one session of this boot holds.
type sessionTree struct {
	SessionID string
	// Released: the session ended and left these processes behind.
	Released bool
	PIDs     []int
	// Known: PIDs is the whole Job Object (Windows) or process group (Unix) of
	// every process of the session. Otherwise something is missing: the children
	// of a process that is listed alone, a tree that could not be proved to be the
	// session's, or a process that the ledger could not record.
	Known bool
	// Proven are those of the PIDs that such a job or group vouches for, whatever
	// Known says of the rest.
	Proven []int
}

// processTree is what is left of one recorded process and what it started.
type processTree struct {
	PIDs []int
	// Known as in sessionTree, for this process.
	Known bool
	// Over: nothing of it is left, and nothing can be again.
	Over bool
}

// sessionTrees lists, for each session of this boot, the processes of its tree
// and not only the recorded ones. It changes no entry, like loadCounts.
//
// The lock is held while Job Objects are read, because their handles are closed
// under it, and never while a process or a process group is.
func (l *spawnLedger) sessionTrees() []sessionTree {
	var trees []sessionTree
	var counts []int
	var unrecorded []bool
	var owned []ownedSessionProcess
	l.mu.Lock()
	for _, e := range l.entries {
		if e.BootID != l.bootID {
			continue
		}
		trees = append(trees, sessionTree{SessionID: e.SessionID, Released: e.Released})
		counts = append(counts, len(e.PIDs))
		unrecorded = append(unrecorded, len(e.unrecorded) > 0)
		for _, p := range e.PIDs {
			o := ownedSessionProcess{SessionID: e.SessionID, Process: p}
			if l.jobStarts[p.PID] == p.StartTime {
				o.Job = l.jobs[p.PID]
			}
			owned = append(owned, o)
		}
	}
	jobs := jobTreeMembers(owned)
	over := l.overTrees
	l.mu.Unlock()

	parts := l.processTrees(owned, jobs, over)
	nowOver := map[ledgerProcess]bool{}
	for i, part := range parts {
		if part.Over {
			nowOver[owned[i].Process] = true
		}
	}
	l.mu.Lock()
	l.overTrees = nowOver
	l.mu.Unlock()

	for i, n := range counts {
		trees[i].PIDs, trees[i].Known = joinTrees(parts[:n])
		trees[i].Known = trees[i].Known && !unrecorded[i]
		trees[i].Proven, _ = joinTrees(slices.DeleteFunc(slices.Clone(parts[:n]), func(part processTree) bool { return !part.Known }))
		parts = parts[n:]
	}
	return trees
}

// treeAlone is the tree of a process whose job or group could not be read: the
// process itself, and nothing when its PID is not provably still its own.
func (l *spawnLedger) treeAlone(p ledgerProcess) processTree {
	if l.probe(p) != processOurs {
		return processTree{}
	}
	return processTree{PIDs: []int{p.PID}}
}

// joinTrees joins the trees of a session's recorded processes. A session with no
// process (between two turns) has nothing that could be known.
func joinTrees(parts []processTree) (pids []int, known bool) {
	seen := map[int]bool{}
	known = len(parts) > 0
	for _, part := range parts {
		known = known && part.Known
		for _, pid := range part.PIDs {
			if pid > 0 && !seen[pid] {
				seen[pid] = true
				pids = append(pids, pid)
			}
		}
	}
	return pids, known
}

// AckReaped drops the reaped entries an accepted /online carried.
func (l *spawnLedger) AckReaped(sessionIDs []string) {
	if len(sessionIDs) == 0 {
		return
	}
	acked := make(map[string]bool, len(sessionIDs))
	for _, id := range sessionIDs {
		acked[id] = true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	kept := l.entries[:0]
	changed := false
	for _, e := range l.entries {
		if e.BootID != l.bootID && e.State == ledgerStateReaped && acked[e.SessionID] {
			changed = true
			continue
		}
		kept = append(kept, e)
	}
	l.entries = kept
	if changed {
		l.persistLocked()
	}
}

// ── Spawn-site helpers ────────────────────────────────────────────────────
//
// Every CLI session spawn path calls, in order:
//
//	beginSessionSpawn(id, cmd, dir) // immediately before cmd.Start(); an
//	                                // error means do not start
//	abortSessionSpawn(id)           // when beginSessionSpawn or Start failed
//	trackSessionProcess(id, cmd)    // IMMEDIATELY after Start succeeded
//
// and releaseLedgerSession(id) where the manager removes the session.
// The same points hold the computer awake while the session runs
// (keep_awake.go): beginSessionSpawn / openLedgerLogicalSession hold,
// releaseLedgerSession releases, and an aborted spawn of a session that never
// started releases too.
//
// They also hold the session's place in the feature-folder fence
// (worktree_busy.go): beginSessionSpawn registers the directory the process
// will run in BEFORE anything else, so a removal of that feature folder
// answers busy `session`, and a start inside a folder a removal holds is
// refused with nothing done. releaseLedgerSession always releases the
// registration; abortSessionSpawn releases it only when the session is not
// running otherwise (a logical session between turns, an earlier process of
// the same id), the condition it already uses for the keep-awake hold.
// trackSessionProcess cannot be that hook: it runs after Start, and returns
// early for a nil cmd. The three logical sessions register their directory
// when they are opened (registerLiveWorkDir in their Start).
//
// beginSessionSpawn prepares cmd for ownership (prepareOwnedStart): on Unix
// its own process group (Setpgid, unless Setsid already makes it a leader);
// on Windows it is created SUSPENDED, so trackSessionProcess can put it in its
// kill-on-close job before it runs and then resume it. A nil cmd (PTY, whose
// pty.Start sets Setsid itself) only records the spawn.

// beginSessionSpawn is called immediately before a session's process starts,
// with the directory that process will run in (cmd.Dir; the PTY path, which
// passes a nil cmd, passes its own). It registers that directory first and
// returns that error with nothing else done: the caller then runs the cleanup
// it runs after a failed Start, and starts nothing.
func beginSessionSpawn(sessionID string, cmd *exec.Cmd, workDir string) error {
	if err := registerLiveWorkDir(sessionID, workDir); err != nil {
		return err
	}
	if cmd != nil {
		stampSessionSpawnOwner(sessionID, cmd)
		prepareOwnedStart(cmd)
	}
	globalSpawnLedger.BeginSpawn(sessionID)
	keepAwakeHold(sessionID)
	return nil
}

// stampSessionSpawnOwner puts this session's owner marker on a CLI about to
// start. Everything it starts inherits the marker, which is how the session's
// leftovers are proven ours before they are ended (session_owner.go). A spawn
// that skips beginSessionSpawn's cmd (the PTY start, whose pty.Start sets the
// process group itself) calls this on its own.
func stampSessionSpawnOwner(sessionID string, cmd *exec.Cmd) {
	stampSessionOwner(cmd, sessionOwnerValue(globalSpawnLedger.bootID, sessionID))
}

// abortSessionSpawn undoes a failed start. The keep-awake hold and the
// feature-folder registration go only when the session is not running
// otherwise (a logical session, an earlier process of the same id).
func abortSessionSpawn(sessionID string) {
	globalSpawnLedger.AbortSpawn(sessionID)
	if !globalSpawnLedger.HasLiveSession(sessionID) {
		keepAwakeRelease(sessionID)
		releaseLiveWorkDir(sessionID)
	}
}

func trackSessionProcess(sessionID string, cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	globalSpawnLedger.TrackProcess(sessionID, cmd.Process, startedSuspended(cmd))
}

func untrackSessionProcess(sessionID string, pid int) {
	globalSpawnLedger.UntrackProcess(sessionID, pid)
}

func openLedgerLogicalSession(sessionID string) {
	globalSpawnLedger.OpenLogicalSession(sessionID)
	keepAwakeHold(sessionID)
}

// releaseLedgerSession is the one point every manager passes when it removes
// a session, so it also tears down the session's relay turn inbox rows
// (relay_turn_inbox.go): a turn for a session that is gone cannot run again.
// And it always releases the session's feature-folder registration
// (worktree_busy.go): one left behind would make its folder busy for ever.
// The originals of files the person sent to the session go too
// (session_attachment_store.go), on a goroutine of their own: a file another
// program holds open never delays the end of a session.
// What the session may have left running is counted a little later.
func releaseLedgerSession(sessionID string) {
	globalSpawnLedger.ReleaseSession(sessionID)
	kickLeftoverSweep()
	releaseRelayTurnInboxSession(sessionID)
	keepAwakeRelease(sessionID)
	releaseLiveWorkDir(sessionID)
	releaseSessionAttachments(sessionID)
}

// releaseRelayTurnInboxSession is a seam so tests can observe teardown.
var releaseRelayTurnInboxSession = func(sessionID string) { globalRelayTurnInbox.ReleaseSession(sessionID) }

// ledgerLockWait bounds how long a starting agent waits for the ledger lock:
// an updating agent's predecessor may still be exiting.
var ledgerLockWait = 15 * time.Second

// acquireLedgerLock takes an exclusive lock on path, retrying up to
// ledgerLockWait, and returns the locked file (nil when not acquired). The
// caller keeps it open for the life of the process; exit releases it.
func acquireLedgerLock(path string) *os.File {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		fmt.Printf("%s[ledger] Cannot create the ledger lock dir: %v%s\n", colorYellow, err, colorReset)
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		fmt.Printf("%s[ledger] Cannot open the ledger lock: %v%s\n", colorYellow, err, colorReset)
		return nil
	}
	deadline := time.Now().Add(ledgerLockWait)
	for {
		ok, err := tryLockFileExclusive(f)
		if ok {
			return f
		}
		if err != nil || time.Now().After(deadline) {
			_ = f.Close()
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
}
