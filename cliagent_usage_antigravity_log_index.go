// cliagent_usage_antigravity_log_index.go — which `agy` logs are runs that
// still owe a utilization reading.
//
// Every `agy` process writes a second-stamped log under
// ~/.gemini/antigravity-cli/log (cli-YYYYMMDD_HHMMSS.log, local time; two runs
// started in the same second share one file, each block opening with
// "Starting language server process with pid N"). When the clocks fall back,
// one wall-clock hour happens twice, so a name stamped in it can mean two
// instants an hour apart; the listing resolves it by the file's mtime (a log
// is created in its name-second and only written after it) and, without that
// evidence, picks the later instant. Late is the safe direction for every
// consumer below: at worst one refresh nobody owed, never a dropped run.
//
// The gather used to treat the
// newest of those logs as a finished run. That made three mistakes:
//
//   - The agent's OWN children (`agy models` for model discovery, the Refresh
//     click's live probe) write logs too, so every model probe looked like a
//     missed run and owed a Code Assist read ("behindBy=1s; refresh owed").
//   - A direct run (the user's own shell) was judged finished after 60 s of log
//     silence, whether or not its process was still alive.
//   - Nothing noticed a direct run until a gather happened to run.
//
// This file keeps an in-memory index instead:
//
//   - Own children register before they start (beginAntigravityOwnChild) and,
//     when they end, claim the new logs whose SOLE PID block is theirs.
//   - A process-wide discovery tick lists the log names every
//     antigravityDiscoveryInterval, classifies new ones, and re-stats a bounded
//     watched set so a run appended to an already-classified file (same-second
//     names) or a PID block written after the first sighting is still found.
//   - A foreign log newer than the cached reading is a CANDIDATE: its PIDs are
//     held by start token until every one has exited, and only then is the run
//     owed a refresh (floor = max(log mtime, exit seen)). While it is live its
//     first-seen instant is a protected floor, so a restart adopts it.
//   - Managed runs (a capture handle knows their agy PID) and own children are
//     never candidates: their own paths settle them.
//
// Nothing here is persisted and nothing is logged beyond integer counters: no
// path, file name, PID, account or log text. Resolving a repeated-hour name
// logs nothing either.
//
// Lock order: the index lock is a leaf with respect to the freshness and
// live-runs locks — nothing holds it while taking either. Floors are armed and
// released after the index lock is dropped.
package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// antigravityWatchedNewest is how many of the newest names every tick
	// re-stats, whatever their classification.
	antigravityWatchedNewest = 32
	// antigravityOwnedCap bounds the owned logs kept watched (about 16 h of
	// `agy models` at its 30 min cadence).
	antigravityOwnedCap = 32
	// antigravityCandidateCap bounds the foreign logs held as candidates, and
	// antigravityNoPIDCap the logs with no PID block yet.
	antigravityCandidateCap = 8
	antigravityNoPIDCap     = 32
	// antigravityGraceCap bounds the collision-grace list (evicted owned and
	// noPID entries still inside their name-second's collision window).
	antigravityGraceCap = 64
	// antigravityProcessOnlyCap bounds the live PIDs of evicted candidates kept
	// armed without a log.
	antigravityProcessOnlyCap = 64
	// antigravityCandidateMaxPIDs is how many foreign PIDs one log may name
	// before the candidate is held as pidOverflow (live until proven otherwise).
	antigravityCandidateMaxPIDs = 4
	// antigravityOwnChildMaxFiles bounds the new files an own child examines
	// when it ends, and antigravityOwnLogMaxBytes the size of one it reads
	// whole.
	antigravityOwnChildMaxFiles = 8
	antigravityOwnLogMaxBytes   = 256 * 1024
	// antigravityLegacyReadReserve is the share of a PID-block search's read
	// cap kept for unstamped (legacy) logs written since the run's floor.
	antigravityLegacyReadReserve = 8
	// antigravityStartupScanCap bounds the names the first pass classifies,
	// and antigravityStartupDSTSlack widens its window: names are local time.
	antigravityStartupScanCap  = 256
	antigravityStartupDSTSlack = time.Hour
	// antigravityNameMtimeSkew is how far a log's mtime may sit before its
	// name-second (filesystem timestamp granularity, clock jitter) and still
	// prove the later of a repeated-hour name's two instants.
	antigravityNameMtimeSkew = 2 * time.Second
	// antigravityCandidateSettle is how long an exited candidate whose exit is
	// not proven (antigravityExitProvenLocked), a noPID log, or a process-only
	// PID with no start token must stay quiet before its run is owed.
	antigravityCandidateSettle = 60 * time.Second
	// antigravityCandidateHoldLimit bounds how long a candidate held only by
	// unreadable or overflowing PIDs may stay armed.
	antigravityCandidateHoldLimit = 6 * time.Hour
	// antigravityKnownPIDCap bounds the own and managed PID rings.
	antigravityKnownPIDCap = 64
)

// Vars rather than consts so tests can pin them.
var (
	// antigravityDiscoveryInterval is the discovery tick.
	antigravityDiscoveryInterval = 60 * time.Second
	// antigravityExitWatchInterval is the fast exit watch's poll, which runs
	// only while a direct run is tracked (antigravityExitWatchWantedLocked).
	antigravityExitWatchInterval = 5 * time.Second
	// antigravityExitStableFor is how long a log whose every PID was already
	// gone at first sight must stay unchanged before its exit counts as proven:
	// long enough that a run still writing its startup lines, or a same-second
	// run appending to the shared file, shows up as a change.
	antigravityExitStableFor = 5 * time.Second
	// antigravityCollisionGrace is how long after its name-second a file can
	// still be appended to by a run started in that same second (or by its own
	// run finishing its startup lines).
	antigravityCollisionGrace = 2 * time.Minute
	// antigravityCandidateProbe decides whether one recorded PID is still the
	// process that wrote the log. An empty token means the process was already
	// gone when first seen.
	antigravityCandidateProbe = func(pid int, token string) processProbeResult {
		if token == "" {
			return processGone
		}
		return probeRecordedProcess(ledgerProcess{PID: pid, StartTime: token})
	}
	// antigravityProcessStartToken reads a live PID's start identity.
	antigravityProcessStartToken = processStartToken
	// antigravityStartTokenErrGone reports whether a start-token read error
	// proves the PID's process gone.
	antigravityStartTokenErrGone = processStartTokenErrGone
	// antigravityProcessScan lists live Antigravity processes under either of
	// the CLI's image names; ok=false means the list could not be read (never
	// "none running").
	antigravityProcessScan = ScanAntigravityProcessesChecked
	// antigravityLogLocation is the zone log names and glog lines are stamped
	// in; nil means time.Local. A test seam.
	antigravityLogLocation *time.Location
)

// antigravityLogZone is the zone `agy` stamps its log names and lines in.
func antigravityLogZone() *time.Location {
	if antigravityLogLocation != nil {
		return antigravityLogLocation
	}
	return time.Local
}

// antigravityLogNamePattern is the second-stamped run-log name.
var antigravityLogNamePattern = regexp.MustCompile(`^cli-(\d{8})_(\d{6})`)

type antigravityLogClass int

const (
	// antigravityLogSettled: nothing is owed for this file (managed, own,
	// older than the reading, or already owed).
	antigravityLogSettled antigravityLogClass = iota
	antigravityLogOwned
	antigravityLogCandidate
	antigravityLogNoPID
)

type antigravityTrackedPID struct {
	pid   int
	token string
	// exitedAt is when a remembered own or managed run ended; zero while it
	// runs, and always zero for a candidate's PID.
	exitedAt time.Time
	// unread marks a candidate PID whose start token could not be read for a
	// reason other than its process being gone (access denied, a transient
	// /proc or sysctl failure): the run may still be going, so it stays live
	// until a re-read proves it gone (antigravityTrackedPIDProbe), its exit is
	// never proven (antigravityExitProvenLocked), and it keeps the settle window.
	unread bool
}

type antigravityLogEntry struct {
	path   string
	base   string
	nameAt time.Time
	class  antigravityLogClass
	size   int64
	mtime  time.Time
	pids   []antigravityTrackedPID
	// pidOverflow: the log named more foreign PIDs than are tracked, so the run
	// is live until the hold limit.
	pidOverflow bool
	firstSeen   time.Time
	exitSeenAt  time.Time
	// floorMs is the protected floor armed for this candidate (0 = none).
	floorMs int64
	// grace: evicted by a cap, still watched until the collision window ends.
	grace bool
	// stableStat is the log's size and mtime as first seen unchanged, at
	// stableAt — the gone-at-first-sight half of a proven exit.
	stableStat antigravityLogStat
	stableAt   time.Time
}

// antigravityProcessOnly is a live PID of an evicted candidate, tracked
// without its log.
type antigravityProcessOnly struct {
	antigravityTrackedPID
	firstSeen  time.Time
	exitSeenAt time.Time
	floorMs    int64
}

// antigravityDetachedRun is a managed agy that outlived its wrapper. Its
// capture settled at wrapper exit, before the run could spend what it spends
// afterwards, so its own PID block is read for exhaustion evidence again when
// the process really exits.
type antigravityDetachedRun struct {
	antigravityTrackedPID
	floor    time.Time
	handedAt time.Time
}

// antigravityDetachedEvidence is a detached managed run found exited by a pass:
// its block is read outside the index lock (antigravityApplyDiscovery).
type antigravityDetachedEvidence struct {
	pid   int
	floor time.Time
}

// antigravitySentinel stands in for live PIDs past the process-only cap: it
// keeps the oldest of their floors armed.
type antigravitySentinel struct {
	firstSeen time.Time
	floorMs   int64
}

type antigravityLogStat struct {
	size  int64
	mtime time.Time
}

var antigravityLogIndex = struct {
	mu     sync.Mutex
	primed bool
	// known is every name listed by the previous pass, per base.
	known map[string]map[string]struct{}
	// entries holds classified files by path.
	entries map[string]*antigravityLogEntry
	// newestStat is the last stat of the newest names that carry no entry.
	newestStat  map[string]antigravityLogStat
	processOnly []*antigravityProcessOnly
	sentinel    *antigravitySentinel
	ownRunning  int
	// ownPIDs and managedPIDs remember recent own and managed agy processes
	// with their start tokens, so a PID the OS later reuses for a user's agy
	// is not mistaken for ours.
	ownPIDs     []antigravityTrackedPID
	managedPIDs []antigravityTrackedPID
	// ownBlocks are own-child blocks appended to logs other runs created
	// (capped at antigravityKnownPIDCap, oldest dropped).
	ownBlocks []antigravityOwnBlock
	// detached are handed-off managed runs whose evidence is read at their own
	// exit (capped at antigravityKnownPIDCap, oldest dropped).
	detached []antigravityDetachedRun
	// pendingOwed is the newest owe-ready floor no reading has covered yet, and
	// pendingOwedProven says its run's exit was PROVEN (antigravityExitProvenLocked)
	// and no debt covers it yet — what keeps the exit watch nudging it.
	pendingOwed       time.Time
	pendingOwedProven bool
}{
	known:      map[string]map[string]struct{}{},
	entries:    map[string]*antigravityLogEntry{},
	newestStat: map[string]antigravityLogStat{},
}

/* ─────────────────────────── lock-order check ─────────────────────────── */

// antigravityLockOrderCheck, set by tests, makes taking the live-runs or the
// freshness lock panic when the SAME goroutine holds the index lock.
var (
	antigravityLockOrderCheck atomic.Bool
	antigravityIndexHolder    atomic.Int64
)

func lockAntigravityLogIndex() {
	antigravityLogIndex.mu.Lock()
	if antigravityLockOrderCheck.Load() {
		antigravityIndexHolder.Store(antigravityGoroutineID())
	}
}

func unlockAntigravityLogIndex() {
	if antigravityLockOrderCheck.Load() {
		antigravityIndexHolder.Store(0)
	}
	antigravityLogIndex.mu.Unlock()
}

// antigravityAssertIndexUnlocked is called before the live-runs and freshness
// locks are taken.
func antigravityAssertIndexUnlocked(lock string) {
	if !antigravityLockOrderCheck.Load() {
		return
	}
	if holder := antigravityIndexHolder.Load(); holder != 0 && holder == antigravityGoroutineID() {
		panic("antigravity lock order: index lock held while taking " + lock)
	}
}

// antigravityGoroutineID is the current goroutine's id. Test-only cost: it is
// read only while antigravityLockOrderCheck is set.
func antigravityGoroutineID() int64 {
	buf := make([]byte, 64)
	buf = buf[:runtime.Stack(buf, false)]
	buf = bytes.TrimPrefix(buf, []byte("goroutine "))
	if i := bytes.IndexByte(buf, ' '); i > 0 {
		id, _ := strconv.ParseInt(string(buf[:i]), 10, 64)
		return id
	}
	return 0
}

/* ─────────────────────────── log reading ─────────────────────────── */

// antigravityLogName is one listed run-log name. at is the instant its stamp
// records (resolved by mtime inside a repeated hour); earliest and latest are
// the earlier and later instants its stamp can mean. latest never decreases in
// name order, so no name listed after another resolves later than that one's
// latest. All three are zero for an unstamped (legacy) name.
type antigravityLogName struct {
	name                 string
	at, earliest, latest time.Time
	stamped              bool
}

// antigravityLogNameCandidates is the earliest and latest instant a run-log
// name's wall clock can mean in antigravityLogZone: equal unless the clocks
// fell back over it. A candidate counts when it reads back as the same wall
// clock, so the answer does not depend on which offset Go picks for an
// ambiguous time (that varies by zone). A wall clock that never existed (a
// spring-forward gap, which a correctly clocked agy cannot write) keeps Go's
// normalisation.
func antigravityLogNameCandidates(name string) (earliest, latest time.Time, stamped bool) {
	m := antigravityLogNamePattern.FindStringSubmatch(name)
	if m == nil {
		return time.Time{}, time.Time{}, false
	}
	stamp := m[1] + m[2]
	wall, err := time.Parse("20060102150405", stamp)
	if err != nil {
		return time.Time{}, time.Time{}, false
	}
	zone := antigravityLogZone()
	t := time.Date(wall.Year(), wall.Month(), wall.Day(), wall.Hour(), wall.Minute(), wall.Second(), 0, zone)
	earliest, latest = t, t
	_, before := t.Add(-12 * time.Hour).Zone()
	_, after := t.Add(12 * time.Hour).Zone()
	d := time.Duration(before-after) * time.Second
	if d < 0 {
		d = -d
	}
	if d == 0 {
		return earliest, latest, true
	}
	for _, c := range []time.Time{t.Add(-d), t.Add(d)} {
		if c.In(zone).Format("20060102150405") != stamp {
			continue
		}
		if c.Before(earliest) {
			earliest = c
		}
		if c.After(latest) {
			latest = c
		}
	}
	return earliest, latest, true
}

// antigravityResolveLogNameTime picks a name's instant from its candidates: the
// later one unless the log's mtime (plus antigravityNameMtimeSkew) is before
// it, and the later one when there is no mtime. A log is created in its
// name-second and only written after it.
func antigravityResolveLogNameTime(earliest, latest, mtime time.Time) time.Time {
	switch {
	case !latest.After(earliest):
		return earliest
	case mtime.IsZero(), !latest.After(mtime.Add(antigravityNameMtimeSkew)):
		return latest
	}
	return earliest
}

// antigravityLogNameTime is the instant a run-log name records, in
// antigravityLogZone, with mtime breaking a repeated-hour tie. Names without
// the stamp (a legacy spelling) fall back to the file's mtime.
func antigravityLogNameTime(name string, mtime time.Time) (time.Time, bool) {
	earliest, latest, stamped := antigravityLogNameCandidates(name)
	if !stamped {
		return mtime.Truncate(time.Second), false
	}
	return antigravityResolveLogNameTime(earliest, latest, mtime), true
}

// antigravityIndexableLog reports whether a directory entry is a run log the
// index tracks. cli.log is a hard link to the newest run log, so indexing it
// would count that run twice.
func antigravityIndexableLog(name string) bool {
	return strings.HasSuffix(name, ".log") && !strings.EqualFold(name, "cli.log")
}

// antigravityListLogNames lists base's run-log names: stamped names newest
// instant first, then the unstamped (legacy) ones. Names only, except that the
// ambiguous (repeated-hour) names among the newest antigravityStartupScanCap
// are stat'ed to resolve them by mtime; one past that cap, or whose stat
// fails, takes its later instant.
func antigravityListLogNames(base string) ([]antigravityLogName, bool) {
	dir := antigravityLogDir(base)
	if dir == "" {
		return nil, false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false
	}
	names := make([]antigravityLogName, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !antigravityIndexableLog(entry.Name()) {
			continue
		}
		n := antigravityLogName{name: entry.Name()}
		n.earliest, n.latest, n.stamped = antigravityLogNameCandidates(n.name)
		// at holds the earliest candidate until it is resolved below.
		n.at = n.earliest
		names = append(names, n)
	}
	// Second-stamped names sort chronologically but for a repeated hour; newest
	// first. They lead every unstamped (legacy) name, which would otherwise
	// sort after `cli-…` and crowd the current run out of any newest-N cap.
	sort.Slice(names, func(i, j int) bool {
		if names[i].stamped != names[j].stamped {
			return names[i].stamped
		}
		return names[i].name > names[j].name
	})
	ambiguous := false
	for i := range names {
		n := &names[i]
		if !n.stamped || !n.at.Before(n.latest) {
			continue
		}
		if i >= antigravityStartupScanCap {
			n.at = n.latest
			continue
		}
		ambiguous = true
		stat, _ := antigravityStatLog(filepath.Join(dir, n.name))
		n.at = antigravityResolveLogNameTime(n.at, n.latest, stat.mtime)
	}
	if ambiguous {
		stamped, _ := antigravitySplitLegacyNames(names[:min(len(names), antigravityStartupScanCap)])
		sort.SliceStable(stamped, func(i, j int) bool { return stamped[i].at.After(stamped[j].at) })
	}
	return names, true
}

// antigravitySplitLegacyNames splits a listing into its stamped names and the
// unstamped (legacy) names that sort after them.
func antigravitySplitLegacyNames(names []antigravityLogName) ([]antigravityLogName, []string) {
	stampedEnd := len(names)
	for stampedEnd > 0 && !names[stampedEnd-1].stamped {
		stampedEnd--
	}
	legacy := make([]string, 0, len(names)-stampedEnd)
	for _, n := range names[stampedEnd:] {
		legacy = append(legacy, n.name)
	}
	return names[:stampedEnd], legacy
}

func antigravityStatLog(path string) (antigravityLogStat, bool) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return antigravityLogStat{}, false
	}
	return antigravityLogStat{size: info.Size(), mtime: info.ModTime()}, true
}

// antigravityReadLog reads a log for PID blocks: whole up to
// antigravityOwnLogMaxBytes, head and tail beyond that.
func antigravityReadLog(path string) ([]byte, bool) {
	body, err := readBoundedHeadTail(path, antigravityOwnLogMaxBytes/2)
	return body, err == nil
}

// antigravityLogPIDs lists the PIDs whose blocks a log holds, in file order,
// each once.
func antigravityLogPIDs(body []byte) []int {
	var pids []int
	seen := map[int]bool{}
	for _, m := range antigravityLanguageServerPIDPattern.FindAllSubmatch(body, -1) {
		pid, err := strconv.Atoi(string(m[1]))
		if err != nil || pid <= 0 || seen[pid] {
			continue
		}
		seen[pid] = true
		pids = append(pids, pid)
	}
	return pids
}

// antigravityPIDBlockIn returns the block the run with pid wrote: from its
// startup line to the next run's startup line, or the end of the file.
func antigravityPIDBlockIn(body []byte, pid int) ([]byte, bool) {
	block, _, found := antigravityPIDBlockInBounded(body, pid)
	return block, found
}

// antigravityPIDBlockInBounded is antigravityPIDBlockIn that also reports
// whether a later run's startup line already closes the block (ended), so a
// caller following the file knows the bytes after it are not pid's.
func antigravityPIDBlockInBounded(body []byte, pid int) ([]byte, bool, bool) {
	want := strconv.Itoa(pid)
	starts := antigravityLanguageServerPIDPattern.FindAllSubmatchIndex(body, -1)
	for i, loc := range starts {
		if string(body[loc[2]:loc[3]]) != want {
			continue
		}
		end, ended := len(body), false
		if i+1 < len(starts) {
			end, ended = starts[i+1][0], true
		}
		return body[loc[0]:end], ended, true
	}
	return nil, false, false
}

// antigravityPIDBlock returns pid's block from the logs under base whose
// name-second is not before sinceFloor (less the DST slack). It generalises
// antigravityHTTPPortInPIDBlock: two runs that share a second-stamped file are
// kept apart by their blocks.
//
// A run's block is in the log named for the second it started, just after its
// floor, so the logs nearest the floor are read first: names at or after the
// floor oldest first, then the DST-slack hour newest first, then legacy names.
// A detached agy read again at its own exit is found even when more than the
// read cap of newer logs were created while it ran.
//
// Legacy names carry no stamp, so they are ranked by mtime: only those written
// since the slack cutoff, nearest the floor first. Up to
// antigravityLegacyReadReserve of the read cap is kept for them, so a run in a
// legacy log is still read when the stamped names at or after its floor alone
// would fill the cap.
func antigravityPIDBlock(base string, pid int, sinceFloor time.Time) ([]byte, bool) {
	_, block, _, ok := antigravityPIDBlockFile(base, pid, sinceFloor)
	return block, ok
}

// antigravityPIDBlockFile is antigravityPIDBlock that also names the log the
// block is in, so a caller can follow what the run writes next
// (antigravity_turn_monitor.go), and reports whether a later run's block
// already follows it in that file (ended): nothing appended after an ended
// block is the run's.
func antigravityPIDBlockFile(base string, pid int, sinceFloor time.Time) (string, []byte, bool, bool) {
	if pid <= 0 {
		return "", nil, false, false
	}
	names, ok := antigravityListLogNames(base)
	if !ok {
		return "", nil, false, false
	}
	dir := antigravityLogDir(base)
	floorSecond := sinceFloor.Truncate(time.Second)
	since := sinceFloor.Add(-antigravityStartupDSTSlack).Truncate(time.Second)
	// Unstamped (legacy) names sort after every stamped one. Split them off
	// first: the stamped-time cutoff below must not end the walk before it
	// reaches them.
	stampedNames, legacyNames := antigravitySplitLegacyNames(names)
	// Read once per run, so the legacy mtimes are stat'ed fresh: a run that
	// appended to an older legacy log inside the memo's TTL is still found.
	legacy := antigravityLegacyLogsSince(dir, legacyNames, since, true)
	var afterFloor []antigravityLogName
	var slack []string
	for _, n := range stampedNames {
		// No name listed after this one resolves later than its latest, so
		// latest may end the walk. The resolved instant may not: past the
		// stat'ed prefix the order is by name, which a repeated hour breaks.
		if n.latest.Before(since) {
			break
		}
		// An mtime proves only the earlier start (a log is not written before
		// it exists); a late mtime cannot rule that start out, since a run may
		// keep writing past the fall-back. So a repeated-hour name ranks at the
		// earliest start it may have had that is not before the floor: a
		// first-occurrence run written into the second occurrence still leads
		// the logs started after it.
		at := n.at
		if n.earliest.Before(at) && !n.earliest.Before(floorSecond) {
			at = n.earliest
		}
		switch {
		case at.Before(since):
		case at.Before(floorSecond):
			slack = append(slack, n.name)
		default:
			afterFloor = append(afterFloor, antigravityLogName{name: n.name, at: at})
		}
	}
	slices.Reverse(afterFloor)
	sort.SliceStable(afterFloor, func(i, j int) bool { return afterFloor[i].at.Before(afterFloor[j].at) })
	stamped := make([]string, 0, len(afterFloor)+len(slack))
	for _, n := range afterFloor {
		stamped = append(stamped, n.name)
	}
	stamped = append(stamped, slack...)
	if limit := antigravityWatchedNewest - min(len(legacy), antigravityLegacyReadReserve); len(stamped) > limit {
		stamped = stamped[:limit]
	}
	ordered := append(stamped, legacy...)
	for examined, name := range ordered {
		if examined >= antigravityWatchedNewest {
			break
		}
		path := filepath.Join(dir, name)
		body, ok := antigravityReadLog(path)
		if !ok {
			continue
		}
		if block, ended, found := antigravityPIDBlockInBounded(body, pid); found {
			return path, block, ended, true
		}
	}
	return "", nil, false, false
}

// antigravityLegacyLogsSince keeps the unstamped names written at or after
// since, oldest mtime first: a run's legacy log was last written no earlier
// than the run started.
//
// Legacy names carry no stamp, so ranking them needs every one's mtime. A
// handful is stat'ed on each call; past antigravityLegacyReadReserve the
// mtimes are memoised per directory for antigravityLegacyStatTTL (and while
// the legacy name set is unchanged), so a device retaining many legacy logs
// pays at most one full legacy stat pass per TTL however often capture
// probes list its logs. fresh skips the memo (and refreshes it): appending to
// an existing legacy log changes no name, so only a stat sees it. PID-block
// reads pass it — they run once per run, and a stale mtime there would lose
// the run's evidence.
func antigravityLegacyLogsSince(dir string, names []string, since time.Time, fresh bool) []string {
	var out []string
	for _, l := range antigravityLegacyLogMtimes(dir, names, fresh) {
		if !l.mtime.Before(since) {
			out = append(out, l.name)
		}
	}
	return out
}

// antigravityLegacyLog is one unstamped log and its last-seen mtime.
type antigravityLegacyLog struct {
	name  string
	mtime time.Time
}

// antigravityLegacyStatTTL bounds how long a directory's memoised legacy
// mtimes are reused. A var so tests can pin it.
var antigravityLegacyStatTTL = antigravityCandidateSettle

var antigravityLegacyStatMemo = struct {
	sync.Mutex
	byDir map[string]antigravityLegacyStatEntry
}{byDir: map[string]antigravityLegacyStatEntry{}}

type antigravityLegacyStatEntry struct {
	at    time.Time
	names []string
	logs  []antigravityLegacyLog
}

// antigravityLegacyLogMtimes stats names (all unstamped) and returns the
// readable ones oldest mtime first, memoised as antigravityLegacyLogsSince
// describes.
func antigravityLegacyLogMtimes(dir string, names []string, fresh bool) []antigravityLegacyLog {
	memoise := len(names) > antigravityLegacyReadReserve
	if memoise && !fresh {
		antigravityLegacyStatMemo.Lock()
		entry, ok := antigravityLegacyStatMemo.byDir[dir]
		antigravityLegacyStatMemo.Unlock()
		if ok && time.Since(entry.at) < antigravityLegacyStatTTL && slices.Equal(entry.names, names) {
			return entry.logs
		}
	}
	logs := make([]antigravityLegacyLog, 0, len(names))
	for _, name := range names {
		if stat, ok := antigravityStatLog(filepath.Join(dir, name)); ok {
			logs = append(logs, antigravityLegacyLog{name: name, mtime: stat.mtime})
		}
	}
	sort.SliceStable(logs, func(i, j int) bool { return logs[i].mtime.Before(logs[j].mtime) })
	if memoise {
		antigravityLegacyStatMemo.Lock()
		antigravityLegacyStatMemo.byDir[dir] = antigravityLegacyStatEntry{
			at: time.Now(), names: slices.Clone(names), logs: logs,
		}
		antigravityLegacyStatMemo.Unlock()
	}
	return logs
}

/* ─────────────────────────── own children ─────────────────────────── */

// antigravityOwnChild is one `agy` process the agent itself starts (model
// discovery, the Refresh click's live probe). Its logs are never runs to
// refresh for.
type antigravityOwnChild struct {
	bases   []string
	started time.Time
	before  map[string]struct{}
	// appendable holds the pre-start size of each existing log named for the
	// second the child began in: agy names a log for the second its first run
	// started, so the child may append its block to one of these instead of
	// creating a new name.
	appendable map[string]int64
	pid        atomic.Int64
	once       sync.Once
}

// antigravityOwnBlock is an own child's PID block that done() found appended
// to a log another run had already created. The block is ours whatever the
// PID's start token reads later.
type antigravityOwnBlock struct {
	path string
	pid  int
}

// beginAntigravityOwnChild records the log names present before an own child
// starts and counts it as running. The caller registers `defer child.done()`
// immediately, so a start failure, an early return or a panic releases it.
func beginAntigravityOwnChild(home string) *antigravityOwnChild {
	child := &antigravityOwnChild{
		bases: antigravityQuotaBases(home), started: time.Now(), before: map[string]struct{}{}, appendable: map[string]int64{},
	}
	second := child.started.Truncate(time.Second)
	for _, base := range child.bases {
		names, _ := antigravityListLogNames(base)
		for _, n := range names {
			path := filepath.Join(antigravityLogDir(base), n.name)
			child.before[path] = struct{}{}
			if n.stamped && !n.at.Before(second) && len(child.appendable) < antigravityOwnChildMaxFiles {
				if stat, ok := antigravityStatLog(path); ok {
					child.appendable[path] = stat.size
				}
			}
		}
	}
	lockAntigravityLogIndex()
	antigravityLogIndex.ownRunning++
	unlockAntigravityLogIndex()
	return child
}

// setPID records the started child's PID. Runs after Start.
func (c *antigravityOwnChild) setPID(pid int) {
	if c == nil || pid <= 0 {
		return
	}
	c.pid.Store(int64(pid))
	known := antigravityRememberedPID(pid)
	lockAntigravityLogIndex()
	antigravityLogIndex.ownPIDs = antigravityPushPID(antigravityLogIndex.ownPIDs, known)
	unlockAntigravityLogIndex()
}

// accountFingerprint is the login the child's own log says it used, "" when it
// does not say. The login is kept in the OS keyring, which only another process
// can read.
func (c *antigravityOwnChild) accountFingerprint() string {
	for _, base := range c.bases {
		if block, found := antigravityPIDBlock(base, int(c.pid.Load()), c.started); found {
			email, _ := antigravityBlockEvidence(block, c.started)
			return fingerprintAccount("antigravity", email)
		}
	}
	return ""
}

// done releases the running count and claims the child's logs: up to
// antigravityOwnChildMaxFiles new files, each read whole, owned only when its
// SOLE PID block is the child's and it did not change while being read. A
// same-second log that existed before the child started is never owned
// whole; when the child's block is in the bytes appended since, that block is
// remembered as ours, so a child that exits inside the name's second (its
// start token then unreadable) is not read as a foreign run. Idempotent.
func (c *antigravityOwnChild) done() {
	if c == nil {
		return
	}
	c.once.Do(func() {
		type claim struct {
			path, base string
			stat       antigravityLogStat
		}
		var claims []claim
		if pid := int(c.pid.Load()); pid > 0 {
			examined := 0
			for _, base := range c.bases {
				names, _ := antigravityListLogNames(base)
				for _, n := range names {
					path := filepath.Join(antigravityLogDir(base), n.name)
					if _, existed := c.before[path]; existed {
						continue
					}
					if examined >= antigravityOwnChildMaxFiles {
						break
					}
					examined++
					before, ok := antigravityStatLog(path)
					if !ok || before.size > antigravityOwnLogMaxBytes {
						continue
					}
					body, ok := antigravityReadLog(path)
					if !ok {
						continue
					}
					if pids := antigravityLogPIDs(body); len(pids) != 1 || pids[0] != pid {
						continue
					}
					if after, ok := antigravityStatLog(path); !ok || after != before {
						continue
					}
					claims = append(claims, claim{path: path, base: base, stat: before})
				}
			}
		}
		var appended []string
		if pid := int(c.pid.Load()); pid > 0 {
			for path, preSize := range c.appendable {
				stat, ok := antigravityStatLog(path)
				if !ok || stat.size <= preSize || stat.size > antigravityOwnLogMaxBytes {
					continue
				}
				body, ok := antigravityReadLog(path)
				if !ok || int64(len(body)) < preSize {
					continue
				}
				if _, found := antigravityPIDBlockIn(body[preSize:], pid); found {
					appended = append(appended, path)
				}
			}
		}

		var released []int64
		lockAntigravityLogIndex()
		antigravityLogIndex.ownRunning--
		if antigravityLogIndex.ownRunning < 0 {
			antigravityLogIndex.ownRunning = 0
		}
		antigravityMarkPIDExited(antigravityLogIndex.ownPIDs, int(c.pid.Load()), time.Now())
		for _, path := range appended {
			blocks := append(antigravityLogIndex.ownBlocks, antigravityOwnBlock{path: path, pid: int(c.pid.Load())})
			if len(blocks) > antigravityKnownPIDCap {
				blocks = blocks[len(blocks)-antigravityKnownPIDCap:]
			}
			antigravityLogIndex.ownBlocks = blocks
			// A pass that classified the file while the child's PID read as
			// foreign reclassifies it on its next stat.
			if entry := antigravityLogIndex.entries[path]; entry != nil && entry.class != antigravityLogOwned {
				entry.size = -1
			}
		}
		for _, cl := range claims {
			entry := antigravityLogIndex.entries[cl.path]
			if entry == nil {
				nameAt, _ := antigravityLogNameTime(filepath.Base(cl.path), cl.stat.mtime)
				entry = &antigravityLogEntry{path: cl.path, base: cl.base, nameAt: nameAt, firstSeen: cl.stat.mtime}
				antigravityLogIndex.entries[cl.path] = entry
			}
			if entry.floorMs != 0 {
				released = append(released, entry.floorMs)
				entry.floorMs = 0
			}
			entry.class, entry.size, entry.mtime = antigravityLogOwned, cl.stat.size, cl.stat.mtime
			entry.pids, entry.pidOverflow, entry.exitSeenAt, entry.grace = nil, false, time.Time{}, false
			if names := antigravityLogIndex.known[cl.base]; names != nil {
				names[filepath.Base(cl.path)] = struct{}{}
			}
		}
		unlockAntigravityLogIndex()
		for _, floorMs := range released {
			releaseAntigravityCandidateFloor(floorMs)
		}
	})
}

// antigravityOwnChildRunning reports whether an own child is running now.
func antigravityOwnChildRunning() bool {
	lockAntigravityLogIndex()
	defer unlockAntigravityLogIndex()
	return antigravityLogIndex.ownRunning > 0
}

// noteAntigravityManagedPID records the agy PID of a managed run, so its log is
// never mistaken for a direct run.
func noteAntigravityManagedPID(pid int) {
	if pid <= 0 {
		return
	}
	known := antigravityRememberedPID(pid)
	lockAntigravityLogIndex()
	antigravityLogIndex.managedPIDs = antigravityPushPID(antigravityLogIndex.managedPIDs, known)
	unlockAntigravityLogIndex()
}

// noteAntigravityManagedPIDExited records that a managed run has ended, so a
// later process the OS gives the same PID is not mistaken for it.
func noteAntigravityManagedPIDExited(pid int) {
	if pid <= 0 {
		return
	}
	lockAntigravityLogIndex()
	antigravityMarkPIDExited(antigravityLogIndex.managedPIDs, pid, time.Now())
	unlockAntigravityLogIndex()
}

// handOffAntigravityDetachedManagedPID hands a managed agy that outlived the
// command that launched it — `Start-Process agy`, `agy … &` — to discovery.
// Settling it with its wrapper would stamp a live process as exited and keep
// its log classified as managed, so the usage it spends after the wrapper
// returns would never be owed. Instead it leaves the managed ring and is
// tracked process-only, with a candidate floor armed at now: owed once it
// exits, exactly like a direct run. Reports false — the caller then marks the
// PID exited as before — unless the live process is provably the remembered
// one (equal, readable start tokens); a PID that is gone or unreadable is the
// ordinary synchronous case. A handed-off run is still a managed run for
// evidence: floor is its capture floor, and its PID block is read again when
// discovery sees it exit, so a RESOURCE_EXHAUSTED it hits after the wrapper
// returned still reaches the evidence list. Never called with the index lock
// held.
func handOffAntigravityDetachedManagedPID(pid int, floor, now time.Time) bool {
	if pid <= 0 {
		return false
	}
	token := antigravityCurrentStartToken(pid)
	if token == "" {
		return false
	}
	var res antigravityDiscoveryResult
	handed := false
	lockAntigravityLogIndex()
	idx := &antigravityLogIndex
	for i, known := range idx.managedPIDs {
		if known.pid == pid && known.exitedAt.IsZero() && known.token == token {
			idx.managedPIDs = append(idx.managedPIDs[:i], idx.managedPIDs[i+1:]...)
			handed = true
			break
		}
	}
	if handed && !antigravityIndexTracksPIDLocked(pid) {
		entry := &antigravityLogEntry{firstSeen: now, pids: []antigravityTrackedPID{{pid: pid, token: token}}}
		antigravityTrackProcessOnlyLocked(entry, &res)
	}
	if handed {
		kept := idx.detached[:0]
		for _, d := range idx.detached {
			if d.pid != pid {
				kept = append(kept, d)
			}
		}
		idx.detached = append(kept, antigravityDetachedRun{
			antigravityTrackedPID: antigravityTrackedPID{pid: pid, token: token}, floor: floor, handedAt: now,
		})
		if len(idx.detached) > antigravityKnownPIDCap {
			idx.detached = idx.detached[len(idx.detached)-antigravityKnownPIDCap:]
		}
	}
	unlockAntigravityLogIndex()
	for _, floorMs := range res.arm {
		armAntigravityCandidateFloor(floorMs)
	}
	for _, floorMs := range res.release {
		releaseAntigravityCandidateFloor(floorMs)
	}
	if handed {
		wakeAntigravityExitWatch()
	}
	return handed
}

// antigravityMarkPIDExited stamps the remembered entry for pid with its exit
// time. The first stamp wins. Caller holds the index lock.
func antigravityMarkPIDExited(ring []antigravityTrackedPID, pid int, at time.Time) {
	if pid <= 0 {
		return
	}
	for i := range ring {
		if ring[i].pid == pid && ring[i].exitedAt.IsZero() {
			ring[i].exitedAt = at
		}
	}
}

// antigravityRememberedPID pairs a just-started PID with its start token ("" when
// it cannot be read). Called before the index lock is taken.
func antigravityRememberedPID(pid int) antigravityTrackedPID {
	return antigravityTrackedPID{pid: pid, token: antigravityCurrentStartToken(pid)}
}

// antigravityCurrentStartToken is the start token of the process holding pid
// now, or "" when it cannot be read (gone, or no access).
func antigravityCurrentStartToken(pid int) string {
	token, err := antigravityProcessStartToken(pid)
	if err != nil {
		return ""
	}
	return token
}

// antigravityTrackedPIDProbe probes one tracked candidate PID. An unread PID
// has no start token to compare, so it is re-read on every probe: a process
// provably gone is gone, and anything else (still unreadable, or some process
// holding the PID) is unknown. That holds the run live until the hold limit
// rather than letting the settle window owe a run that may still be going.
func antigravityTrackedPIDProbe(p antigravityTrackedPID) processProbeResult {
	if p.unread {
		if _, err := antigravityProcessStartToken(p.pid); err != nil && antigravityStartTokenErrGone(err) {
			return processGone
		}
		return processUnknown
	}
	return antigravityCandidateProbe(p.pid, p.token)
}

// antigravityCandidatePID reads a candidate PID at first sight: its start token
// when live, an empty token when its process is provably gone, and an empty
// token marked unread when the read failed for any other reason.
func antigravityCandidatePID(pid int) antigravityTrackedPID {
	token, err := antigravityProcessStartToken(pid)
	if err != nil {
		return antigravityTrackedPID{pid: pid, unread: !antigravityStartTokenErrGone(err)}
	}
	return antigravityTrackedPID{pid: pid, token: token}
}

// antigravityPushPID remembers p, replacing an older entry for the same PID
// (the OS reused it for another own or managed run).
func antigravityPushPID(ring []antigravityTrackedPID, p antigravityTrackedPID) []antigravityTrackedPID {
	for i, known := range ring {
		if known.pid == p.pid {
			ring = append(ring[:i], ring[i+1:]...)
			break
		}
	}
	ring = append(ring, p)
	if len(ring) > antigravityKnownPIDCap {
		ring = ring[len(ring)-antigravityKnownPIDCap:]
	}
	return ring
}

// antigravityPIDIn reports whether pid is the remembered process. token is the
// start token of the process holding pid now ("" = unknown), and at is when
// the run being matched had started by: its log's name-second, or now for a
// live process (zero = unknown). Two known tokens that differ mean the OS
// reused the PID for another process, which is not ours. When a token is
// unknown — typically because the process has already exited — the PID still
// matches only if that run had started STRICTLY BEFORE the second in which the
// remembered one ended: a run that started after our process exited cannot be
// it, and a log name carries only its second, so a run that started later
// inside that same second is indistinguishable from ours by time alone. The
// ambiguous second is therefore read as foreign, which costs one refresh
// nobody owed; reading it as ours would swallow a user's run silently, which
// is the failure this index exists to prevent.
func antigravityPIDIn(ring []antigravityTrackedPID, pid int, token string, at time.Time) bool {
	for _, known := range ring {
		if known.pid != pid {
			continue
		}
		if known.token != "" && token != "" {
			return known.token == token
		}
		return known.exitedAt.IsZero() || at.IsZero() ||
			at.Before(known.exitedAt.Truncate(time.Second))
	}
	return false
}

// antigravityOwnBlockLocked reports whether done() claimed pid's block in the
// log at path.
func antigravityOwnBlockLocked(path string, pid int) bool {
	for _, b := range antigravityLogIndex.ownBlocks {
		if b.pid == pid && b.path == path {
			return true
		}
	}
	return false
}

// antigravityPIDRememberedLocked reports whether any remembered own or managed
// entry carries pid, whatever its start token.
func antigravityPIDRememberedLocked(pid int) bool {
	idx := &antigravityLogIndex
	for _, ring := range [][]antigravityTrackedPID{idx.ownPIDs, idx.managedPIDs} {
		for _, known := range ring {
			if known.pid == pid {
				return true
			}
		}
	}
	return false
}

// antigravityOwnOrManagedNowLocked reports whether the live process holding pid
// is a remembered own or managed run. Its start token is read only when the
// PID is remembered at all.
func antigravityOwnOrManagedNowLocked(pid int, now time.Time) bool {
	if !antigravityPIDRememberedLocked(pid) {
		return false
	}
	idx := &antigravityLogIndex
	token := antigravityCurrentStartToken(pid)
	return antigravityPIDIn(idx.ownPIDs, pid, token, now) || antigravityPIDIn(idx.managedPIDs, pid, token, now)
}

/* ─────────────────────────── process start hook ─────────────────────────── */

type antigravityProcessStartHookKey struct{}

// withProcessStartHook attaches fn to ctx; a runner that supports it calls fn
// with the child's PID right after Start.
func withProcessStartHook(ctx context.Context, fn func(pid int)) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, antigravityProcessStartHookKey{}, fn)
}

// processStartHookFrom returns the hook attached to ctx, or a no-op.
func processStartHookFrom(ctx context.Context) func(pid int) {
	if ctx != nil {
		if fn, ok := ctx.Value(antigravityProcessStartHookKey{}).(func(pid int)); ok && fn != nil {
			return fn
		}
	}
	return func(int) {}
}

/* ─────────────────────────── discovery pass ─────────────────────────── */

// antigravityDiscoveryResult is what a pass decided, applied after the index
// lock is released.
type antigravityDiscoveryResult struct {
	arm     []int64
	release []int64
	// owed is the newest owe-ready floor no reading covers yet (zero = none),
	// and owedProven whether its run's exit was proven.
	owed       time.Time
	owedProven bool
	// heldOwed counts candidates owed at the hold limit this pass.
	heldOwed int
	// needScan: the sentinel is armed and may be released by a checked scan.
	needScan bool
	// evidence lists detached managed runs that exited this pass.
	evidence []antigravityDetachedEvidence
}

// antigravityDiscoveryPass runs one pass over bases. observedMs is the cached
// reading's instant (read by the caller BEFORE the index lock: the cache lock
// is never taken under it).
func antigravityDiscoveryPass(bases []string, now time.Time, observedMs int64) antigravityDiscoveryResult {
	idx := &antigravityLogIndex
	var res antigravityDiscoveryResult

	// Listing and stat'ing happen before the lock: names only, then the few
	// files the pass needs.
	listings := map[string][]antigravityLogName{}
	for _, base := range bases {
		if names, ok := antigravityListLogNames(base); ok {
			listings[base] = names
		}
	}

	lockAntigravityLogIndex()
	defer unlockAntigravityLogIndex()

	observed := time.UnixMilli(observedMs)
	var fresh []*antigravityLogEntry
	type newestName struct {
		path, base string
		nameAt     time.Time
		// orderAt ranks the name among the newest: its stamp, or the zero time
		// for an unstamped (legacy) name, so such names never crowd out the
		// stamped ones every current agy writes.
		orderAt time.Time
	}
	var newest []newestName
	for _, base := range bases {
		names, listed := listings[base]
		if !listed {
			continue
		}
		dir := antigravityLogDir(base)
		prev := idx.known[base]
		current := make(map[string]struct{}, len(names))
		startupTaken := 0
		for _, n := range names {
			name := n.name
			current[name] = struct{}{}
			path := filepath.Join(dir, name)
			// The listing resolved the stamp; an unstamped name is dated now.
			nameAt, orderAt := n.at, n.at
			if !n.stamped {
				nameAt, orderAt = now.Truncate(time.Second), time.Time{}
			}
			newest = append(newest, newestName{path: path, base: base, nameAt: nameAt, orderAt: orderAt})
			isNew := false
			if !idx.primed {
				// Startup scan: names at or after the cached reading, less the
				// DST slack, capped at the newest few hundred.
				if startupTaken < antigravityStartupScanCap &&
					(observedMs == 0 || !nameAt.Before(observed.Add(-antigravityStartupDSTSlack))) {
					isNew = true
					startupTaken++
				}
			} else if _, seen := prev[name]; !seen {
				isNew = true
			}
			if !isNew {
				continue
			}
			if _, tracked := idx.entries[path]; tracked {
				continue
			}
			fresh = append(fresh, &antigravityLogEntry{path: path, base: base, nameAt: nameAt, firstSeen: now})
		}
		idx.known[base] = current
	}
	idx.primed = true

	for _, entry := range fresh {
		stat, ok := antigravityStatLog(entry.path)
		if !ok {
			continue
		}
		idx.entries[entry.path] = entry
		antigravityClassifyLogLocked(entry, stat, now, observedMs, &res)
	}

	// Watched set: the newest names, then every owned / candidate / noPID /
	// grace entry. A size or mtime change reclassifies the file.
	sort.SliceStable(newest, func(i, j int) bool { return newest[i].orderAt.After(newest[j].orderAt) })
	if len(newest) > antigravityWatchedNewest {
		newest = newest[:antigravityWatchedNewest]
	}
	watchedNewest := map[string]bool{}
	for _, n := range newest {
		watchedNewest[n.path] = true
		stat, ok := antigravityStatLog(n.path)
		if !ok {
			continue
		}
		if entry := idx.entries[n.path]; entry != nil {
			if stat != (antigravityLogStat{size: entry.size, mtime: entry.mtime}) {
				antigravityClassifyLogLocked(entry, stat, now, observedMs, &res)
			}
			continue
		}
		prevStat, seen := idx.newestStat[n.path]
		idx.newestStat[n.path] = stat
		if seen && prevStat != stat {
			entry := &antigravityLogEntry{path: n.path, base: n.base, nameAt: n.nameAt, firstSeen: now}
			idx.entries[n.path] = entry
			delete(idx.newestStat, n.path)
			antigravityClassifyLogLocked(entry, stat, now, observedMs, &res)
		}
	}
	for path := range idx.newestStat {
		if !watchedNewest[path] {
			delete(idx.newestStat, path)
		}
	}
	for path, entry := range idx.entries {
		if watchedNewest[path] || entry.class == antigravityLogSettled {
			continue
		}
		stat, ok := antigravityStatLog(path)
		if !ok {
			// Gone from disk: nothing more can be learned from it.
			antigravityDropEntryLocked(entry, now, observedMs, &res)
			continue
		}
		if stat != (antigravityLogStat{size: entry.size, mtime: entry.mtime}) {
			antigravityClassifyLogLocked(entry, stat, now, observedMs, &res)
		}
	}

	antigravityEvaluateLocked(now, observedMs, &res)
	antigravityEvaluateDetachedLocked(now, &res)
	antigravityEnforceCapsLocked(now, observedMs, &res)
	// Settled entries outside the newest names are forgotten; their names stay
	// in known, so they are never classified again.
	for path, entry := range idx.entries {
		if entry.class == antigravityLogSettled && !watchedNewest[path] {
			delete(idx.entries, path)
		}
	}

	antigravityPublishOwedLocked(observedMs, &res)
	res.needScan = idx.sentinel != nil
	return res
}

// antigravityPublishOwedLocked drops a pending floor a reading has covered and
// hands what is left to the pass's result.
func antigravityPublishOwedLocked(observedMs int64, res *antigravityDiscoveryResult) {
	idx := &antigravityLogIndex
	if !idx.pendingOwed.IsZero() && observedMs >= idx.pendingOwed.UnixMilli() {
		idx.pendingOwed, idx.pendingOwedProven = time.Time{}, false
	}
	res.owed, res.owedProven = idx.pendingOwed, idx.pendingOwedProven
}

// antigravityEvaluateDetachedLocked moves every detached managed run that has
// exited to res.evidence, and forgets one still unresolved at the hold limit.
// One liveness probe per entry, at most antigravityKnownPIDCap.
func antigravityEvaluateDetachedLocked(now time.Time, res *antigravityDiscoveryResult) {
	idx := &antigravityLogIndex
	kept := idx.detached[:0]
	for _, d := range idx.detached {
		switch {
		case antigravityCandidateProbe(d.pid, d.token) == processGone:
			res.evidence = append(res.evidence, antigravityDetachedEvidence{pid: d.pid, floor: d.floor})
		case now.Sub(d.handedAt) >= antigravityCandidateHoldLimit:
		default:
			kept = append(kept, d)
		}
	}
	idx.detached = kept
}

// antigravityClassifyLogLocked (re)reads one log and classifies it.
func antigravityClassifyLogLocked(entry *antigravityLogEntry, stat antigravityLogStat, now time.Time, observedMs int64, res *antigravityDiscoveryResult) {
	idx := &antigravityLogIndex
	wasOwned := entry.class == antigravityLogOwned
	entry.size, entry.mtime = stat.size, stat.mtime
	// Re-resolve a repeated-hour name with the mtime just stat'ed, so a first
	// sighting with a stale mtime never pins its earlier instant for good.
	if at, stamped := antigravityLogNameTime(filepath.Base(entry.path), stat.mtime); stamped {
		entry.nameAt = at
	}
	body, ok := antigravityReadLog(entry.path)
	if !ok {
		return
	}
	pids := antigravityLogPIDs(body)
	startedBy := antigravityLogStartedBy(entry)
	var foreign []antigravityTrackedPID
	overflow := false
	allOwn := true
	for _, pid := range pids {
		// The start token tells a remembered own or managed process from a
		// user's run the OS gave the same PID.
		known := antigravityTrackedFind(entry.pids, pid)
		token, looked := "", false
		var read antigravityTrackedPID
		switch {
		case known != nil:
			token = known.token
		case antigravityPIDRememberedLocked(pid):
			read, looked = antigravityCandidatePID(pid), true
			token = read.token
		}
		if antigravityPIDIn(idx.ownPIDs, pid, token, startedBy) || antigravityOwnBlockLocked(entry.path, pid) {
			continue
		}
		allOwn = false
		if antigravityPIDIn(idx.managedPIDs, pid, token, startedBy) {
			continue
		}
		if known != nil {
			foreign = append(foreign, *known)
			continue
		}
		if len(foreign) >= antigravityCandidateMaxPIDs {
			overflow = true
			continue
		}
		if !looked {
			read = antigravityCandidatePID(pid)
		}
		foreign = append(foreign, read)
	}
	switch {
	case len(pids) == 0:
		if entry.class == antigravityLogOwned || entry.class == antigravityLogCandidate {
			// A file only ever gains blocks; nothing to reclassify.
			return
		}
		if !entry.mtime.After(time.UnixMilli(observedMs)) && observedMs > 0 {
			entry.class = antigravityLogSettled
			return
		}
		entry.class = antigravityLogNoPID
	case allOwn:
		// Only our own children's blocks: owned (a file done() has not claimed
		// yet, or one it claimed that another own child appended to).
		if entry.class != antigravityLogOwned {
			antigravityReleaseEntryFloorLocked(entry, res)
		}
		entry.class = antigravityLogOwned
	case len(foreign) == 0 && !overflow:
		// Managed runs (and own children): their own settles cover them.
		antigravityReleaseEntryFloorLocked(entry, res)
		entry.class = antigravityLogSettled
	default:
		if wasOwned || entry.class != antigravityLogCandidate {
			entry.exitSeenAt = time.Time{}
		}
		entry.pids, entry.pidOverflow = foreign, entry.pidOverflow || overflow
		entry.class = antigravityLogCandidate
		entry.grace = false
	}
}

func antigravityTrackedFind(pids []antigravityTrackedPID, pid int) *antigravityTrackedPID {
	for i := range pids {
		if pids[i].pid == pid {
			return &pids[i]
		}
	}
	return nil
}

// antigravityEvaluateLocked decides, for every candidate, noPID log and
// process-only PID, whether it is live, released or owed.
func antigravityEvaluateLocked(now time.Time, observedMs int64, res *antigravityDiscoveryResult) {
	idx := &antigravityLogIndex
	for _, entry := range idx.entries {
		switch entry.class {
		case antigravityLogCandidate:
			antigravityEvaluateCandidateLocked(entry, now, observedMs, res)
		case antigravityLogNoPID:
			if observedMs > 0 && observedMs >= entry.mtime.UnixMilli() {
				entry.class = antigravityLogSettled
				continue
			}
			if now.Sub(entry.mtime) >= antigravityCandidateSettle && !entry.grace {
				antigravityOweLocked(entry.mtime)
				entry.class = antigravityLogSettled
			}
		}
	}

	antigravityEvaluateProcessOnlyLocked(now, observedMs, res)

	if s := idx.sentinel; s != nil && now.Sub(s.firstSeen) >= antigravityCandidateHoldLimit {
		antigravityOweLocked(now)
		res.heldOwed++
		res.release = append(res.release, s.floorMs)
		idx.sentinel = nil
	}
}

// antigravityEvaluateProcessOnlyLocked decides, for every process-only PID,
// whether it is live, released or owed. A PID tracked by its start token that
// is now gone is a proven exit and owed at once; one with no token waits the
// settle window.
func antigravityEvaluateProcessOnlyLocked(now time.Time, observedMs int64, res *antigravityDiscoveryResult) {
	idx := &antigravityLogIndex
	kept := idx.processOnly[:0]
	for _, p := range idx.processOnly {
		switch antigravityTrackedPIDProbe(p.antigravityTrackedPID) {
		case processGone:
			if p.exitSeenAt.IsZero() {
				p.exitSeenAt = now
			}
		default:
			p.exitSeenAt = time.Time{}
		}
		switch {
		case !p.exitSeenAt.IsZero() && observedMs >= p.exitSeenAt.UnixMilli():
			res.release = append(res.release, p.floorMs)
		case !p.exitSeenAt.IsZero() && p.token != "":
			antigravityOweFloorLocked(p.exitSeenAt, true)
			res.release = append(res.release, p.floorMs)
		case !p.exitSeenAt.IsZero() && now.Sub(p.exitSeenAt) >= antigravityCandidateSettle:
			antigravityOweLocked(p.exitSeenAt)
			res.release = append(res.release, p.floorMs)
		case p.exitSeenAt.IsZero() && now.Sub(p.firstSeen) >= antigravityCandidateHoldLimit:
			antigravityOweLocked(now)
			res.heldOwed++
			res.release = append(res.release, p.floorMs)
		default:
			kept = append(kept, p)
		}
	}
	idx.processOnly = kept

	if s := idx.sentinel; s != nil && now.Sub(s.firstSeen) >= antigravityCandidateHoldLimit {
		antigravityOweLocked(now)
		res.heldOwed++
		res.release = append(res.release, s.floorMs)
		idx.sentinel = nil
	}
}

func antigravityEvaluateCandidateLocked(entry *antigravityLogEntry, now time.Time, observedMs int64, res *antigravityDiscoveryResult) {
	idx := &antigravityLogIndex
	// A PID resolved as managed after the log was first seen leaves the
	// candidate: that run's own settle covers it.
	startedBy := antigravityLogStartedBy(entry)
	kept := entry.pids[:0]
	for _, p := range entry.pids {
		if !antigravityPIDIn(idx.managedPIDs, p.pid, p.token, startedBy) && !antigravityPIDIn(idx.ownPIDs, p.pid, p.token, startedBy) {
			kept = append(kept, p)
		}
	}
	entry.pids = kept
	if len(entry.pids) == 0 && !entry.pidOverflow {
		antigravityReleaseEntryFloorLocked(entry, res)
		entry.class = antigravityLogSettled
		return
	}

	live, ours := entry.pidOverflow, false
	for _, p := range entry.pids {
		switch antigravityTrackedPIDProbe(p) {
		case processOurs:
			live, ours = true, true
		case processUnknown:
			live = true
		}
	}
	if live {
		entry.exitSeenAt = time.Time{}
		if entry.floorMs == 0 {
			entry.floorMs = entry.firstSeen.UnixMilli()
			res.arm = append(res.arm, entry.floorMs)
		}
		if !ours && now.Sub(entry.firstSeen) >= antigravityCandidateHoldLimit {
			// Held only by PIDs that cannot be read (or more than are
			// tracked) for the whole hold limit: owe it rather than hold forever.
			antigravityOweLocked(now)
			res.heldOwed++
			antigravityReleaseEntryFloorLocked(entry, res)
			entry.class = antigravityLogSettled
		}
		return
	}
	if entry.exitSeenAt.IsZero() {
		entry.exitSeenAt = now
	}
	if observedMs > 0 && observedMs >= entry.exitSeenAt.UnixMilli() {
		// A reading landed after the run was seen gone: it holds the usage.
		antigravityReleaseEntryFloorLocked(entry, res)
		entry.class = antigravityLogSettled
		return
	}
	if !entry.mtime.After(time.UnixMilli(observedMs)) && observedMs > 0 && entry.floorMs == 0 {
		// Exited, and never live while watched, before the reading was
		// taken: that reading already covers it.
		entry.class = antigravityLogSettled
		return
	}
	floor := entry.mtime
	if entry.exitSeenAt.After(floor) {
		floor = entry.exitSeenAt
	}
	switch {
	case antigravityExitProvenLocked(entry, now):
		// Every process of the run is provably gone: owed now, not a settle
		// window later, and nudged without the nudge's own settle guard.
		antigravityOweFloorLocked(floor, true)
	case now.Sub(entry.exitSeenAt) >= antigravityCandidateSettle:
		// A log that kept changing after its run was gone: the old bound.
		antigravityOweLocked(floor)
	default:
		return
	}
	antigravityReleaseEntryFloorLocked(entry, res)
	entry.class = antigravityLogSettled
}

// antigravityExitProvenLocked reports whether an exited candidate's run is
// PROVEN over (every tracked PID already probed gone by the caller):
//
//   - every PID was seen live and recorded with its start token, and that
//     process is gone now; or
//   - some PID was already gone when first seen (no token: a short `agy -p`
//     smoke that started and ended between passes), and the log's size and
//     mtime have stayed unchanged across two observations at least
//     antigravityExitStableFor apart — so a run still writing its startup
//     lines, or a same-second append to the shared file, is not owed early. A
//     log last written a whole settle window ago (a run that ended while the
//     agent was down) needs no second look.
//
// pidOverflow is never proof, and neither is a PID whose start token could not
// be read for a reason other than its process being gone (unread): that run
// keeps the settle window.
func antigravityExitProvenLocked(entry *antigravityLogEntry, now time.Time) bool {
	if entry.pidOverflow || len(entry.pids) == 0 {
		return false
	}
	goneAtFirstSight := false
	for _, p := range entry.pids {
		if p.unread {
			// Unreadable is not gone: the run may still be going.
			return false
		}
		if p.token == "" {
			goneAtFirstSight = true
		}
	}
	if !goneAtFirstSight || now.Sub(entry.mtime) >= antigravityCandidateSettle {
		return true
	}
	stat := antigravityLogStat{size: entry.size, mtime: entry.mtime}
	if entry.stableAt.IsZero() || entry.stableStat != stat || now.Before(entry.stableAt) {
		entry.stableStat, entry.stableAt = stat, now
		return false
	}
	return now.Sub(entry.stableAt) >= antigravityExitStableFor
}

// antigravityOweLocked records an owe-ready floor nothing proved.
func antigravityOweLocked(floor time.Time) {
	antigravityOweFloorLocked(floor, false)
}

// antigravityOweFloorLocked records an owe-ready floor; proven marks a run whose
// exit was proven (antigravityExitProvenLocked). The newest floor wins, with
// its own proof.
func antigravityOweFloorLocked(floor time.Time, proven bool) {
	idx := &antigravityLogIndex
	switch {
	case floor.After(idx.pendingOwed):
		idx.pendingOwed, idx.pendingOwedProven = floor, proven
	case floor.Equal(idx.pendingOwed) && proven:
		idx.pendingOwedProven = true
	}
}

func antigravityReleaseEntryFloorLocked(entry *antigravityLogEntry, res *antigravityDiscoveryResult) {
	if entry.floorMs != 0 {
		res.release = append(res.release, entry.floorMs)
		entry.floorMs = 0
	}
}

// antigravityDropEntryLocked forgets an entry. A noPID log is never dropped
// silently: one newer than the reading is owed on the way out, and a live
// candidate moves to process-only tracking.
func antigravityDropEntryLocked(entry *antigravityLogEntry, now time.Time, observedMs int64, res *antigravityDiscoveryResult) {
	idx := &antigravityLogIndex
	switch entry.class {
	case antigravityLogNoPID:
		if observedMs == 0 || entry.mtime.UnixMilli() > observedMs {
			antigravityOweLocked(entry.mtime)
		}
	case antigravityLogCandidate:
		if entry.exitSeenAt.IsZero() {
			antigravityTrackProcessOnlyLocked(entry, res)
		} else {
			floor := entry.mtime
			if entry.exitSeenAt.After(floor) {
				floor = entry.exitSeenAt
			}
			antigravityOweLocked(floor)
			antigravityReleaseEntryFloorLocked(entry, res)
		}
	}
	delete(idx.entries, entry.path)
}

// antigravityTrackProcessOnlyLocked moves an evicted live candidate's PIDs to
// process-only tracking; its floor moves with the first, and past the cap the
// sentinel keeps the oldest floor armed.
func antigravityTrackProcessOnlyLocked(entry *antigravityLogEntry, res *antigravityDiscoveryResult) {
	idx := &antigravityLogIndex
	floorMs := entry.floorMs
	entry.floorMs = 0
	if floorMs == 0 {
		floorMs = entry.firstSeen.UnixMilli()
		res.arm = append(res.arm, floorMs)
	}
	pids := entry.pids
	if len(pids) == 0 {
		// pidOverflow with nothing trackable: the sentinel holds it.
		pids = []antigravityTrackedPID{{}}
	}
	for i, p := range pids {
		ownFloor := int64(0)
		if i == 0 {
			ownFloor = floorMs
		}
		if p.pid > 0 && len(idx.processOnly) < antigravityProcessOnlyCap {
			idx.processOnly = append(idx.processOnly, &antigravityProcessOnly{
				antigravityTrackedPID: p, firstSeen: entry.firstSeen, floorMs: ownFloor,
			})
			continue
		}
		antigravitySentinelLocked(entry.firstSeen, ownFloor, res)
	}
}

func antigravitySentinelLocked(firstSeen time.Time, floorMs int64, res *antigravityDiscoveryResult) {
	idx := &antigravityLogIndex
	if idx.sentinel == nil {
		idx.sentinel = &antigravitySentinel{firstSeen: firstSeen, floorMs: floorMs}
		return
	}
	s := idx.sentinel
	if firstSeen.Before(s.firstSeen) {
		s.firstSeen = firstSeen
	}
	switch {
	case floorMs == 0:
	case s.floorMs == 0 || floorMs < s.floorMs:
		if s.floorMs != 0 {
			res.release = append(res.release, s.floorMs)
		}
		s.floorMs = floorMs
	default:
		res.release = append(res.release, floorMs)
	}
}

// antigravityEnforceCapsLocked applies the owned / noPID / candidate caps
// (oldest evicted) and ages the collision-grace list.
func antigravityEnforceCapsLocked(now time.Time, observedMs int64, res *antigravityDiscoveryResult) {
	idx := &antigravityLogIndex
	byClass := func(class antigravityLogClass, grace bool) []*antigravityLogEntry {
		var out []*antigravityLogEntry
		for _, entry := range idx.entries {
			if entry.class == class && entry.grace == grace {
				out = append(out, entry)
			}
		}
		sort.Slice(out, func(i, j int) bool {
			if !out[i].nameAt.Equal(out[j].nameAt) {
				return out[i].nameAt.After(out[j].nameAt)
			}
			return out[i].path > out[j].path
		})
		return out
	}
	for _, class := range []antigravityLogClass{antigravityLogOwned, antigravityLogNoPID} {
		limit := antigravityOwnedCap
		if class == antigravityLogNoPID {
			limit = antigravityNoPIDCap
		}
		if list := byClass(class, false); len(list) > limit {
			for _, entry := range list[limit:] {
				entry.grace = true
			}
		}
	}
	if list := byClass(antigravityLogCandidate, false); len(list) > antigravityCandidateCap {
		for _, entry := range list[antigravityCandidateCap:] {
			antigravityDropEntryLocked(entry, now, observedMs, res)
		}
	}

	var grace []*antigravityLogEntry
	for _, entry := range idx.entries {
		if entry.grace {
			grace = append(grace, entry)
		}
	}
	sort.Slice(grace, func(i, j int) bool { return grace[i].nameAt.After(grace[j].nameAt) })
	for i, entry := range grace {
		expired := now.Sub(entry.nameAt) > antigravityCollisionGrace
		if expired || i >= antigravityGraceCap {
			antigravityDropEntryLocked(entry, now, observedMs, res)
		}
	}
}

/* ─────────────────────────── floors ─────────────────────────── */

var (
	// antigravityCandidateFloors counts, by floor, the direct-run candidates
	// armed and not yet released. Guarded by antigravityLiveRunsMu.
	antigravityCandidateFloors = map[int64]int{}
)

// armAntigravityCandidateFloor protects a live direct run's first-seen floor
// the way armAntigravityUsageRunFloor protects a managed run's: registered
// under the live-runs lock, persisted as RunFloorMs on a counted goroutine.
// Never called with the index lock held.
func armAntigravityCandidateFloor(floorMs int64) {
	if floorMs <= 0 {
		return
	}
	antigravityAssertIndexUnlocked("live-runs")
	antigravityLiveRunsMu.Lock()
	antigravityCandidateFloors[floorMs]++
	antigravityLiveRunsMu.Unlock()
	antigravityFreshnessInFlight.Add(1)
	go func() {
		defer antigravityFreshnessInFlight.Add(-1)
		updateAntigravityUsageFreshness(func(state *antigravityUsageFreshness) {
			antigravityRebaseFutureFreshness(state, antigravityUsageFreshnessNow())
			if floorMs > state.RunFloorMs {
				state.RunFloorMs = floorMs
			}
		})
	}()
}

// releaseAntigravityCandidateFloor drops one candidate floor. A persisted
// RunFloorMs that only this candidate still named is rolled back to the oldest
// protected floor once a reading covers it, so a restart does not adopt a run
// that was already refreshed.
func releaseAntigravityCandidateFloor(floorMs int64) {
	if floorMs <= 0 {
		return
	}
	antigravityAssertIndexUnlocked("live-runs")
	antigravityLiveRunsMu.Lock()
	if n := antigravityCandidateFloors[floorMs]; n > 1 {
		antigravityCandidateFloors[floorMs] = n - 1
	} else {
		delete(antigravityCandidateFloors, floorMs)
	}
	antigravityLiveRunsMu.Unlock()
	observedMs := cachedAntigravityObservedMs()
	updateAntigravityUsageFreshness(func(state *antigravityUsageFreshness) {
		if state.RunFloorMs != 0 && state.RunFloorMs <= floorMs && observedMs >= state.RunFloorMs &&
			state.RefreshOwedAtMs == 0 {
			state.RunFloorMs = antigravityOldestProtectedFloorMs()
		}
	})
}

// antigravityOldestProtectedFloorMs is the oldest floor still protected: a
// managed run this process armed, or a live direct-run candidate. 0 when none.
// Takes the live-runs lock only; called under the freshness lock exactly where
// antigravityOldestLiveRunFloorMs was.
func antigravityOldestProtectedFloorMs() int64 {
	antigravityAssertIndexUnlocked("live-runs")
	antigravityLiveRunsMu.Lock()
	defer antigravityLiveRunsMu.Unlock()
	oldest := int64(0)
	for _, floors := range []map[int64]int{antigravityLiveRuns, antigravityCandidateFloors} {
		for floorMs := range floors {
			if oldest == 0 || floorMs < oldest {
				oldest = floorMs
			}
		}
	}
	return oldest
}

/* ─────────────────────────── tick ─────────────────────────── */

var antigravityDiscovery struct {
	mu   sync.Mutex
	stop chan struct{}
	done chan struct{}
}

// startAntigravityDiscovery starts the process-wide discovery tick. StartAgent
// calls it; a second call is a no-op.
func startAntigravityDiscovery() {
	d := &antigravityDiscovery
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stop != nil {
		return
	}
	stop, done := make(chan struct{}), make(chan struct{})
	d.stop, d.done = stop, done
	interval, watchInterval := antigravityDiscoveryInterval, antigravityExitWatchInterval
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		// The fast exit watch lives on the tick's goroutine, so it starts and
		// stops with it and never runs concurrently with a pass of its own
		// tick. Its ticker exists only while a direct run is tracked.
		var watch *time.Ticker
		var watchC <-chan time.Time
		defer func() {
			if watch != nil {
				watch.Stop()
			}
			antigravityExitWatchActive.Store(false)
		}()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				antigravityDiscoveryTick()
			case <-antigravityExitWatchWake:
			case <-watchC:
				antigravityExitWatchPoll()
			}
			switch wanted := antigravityExitWatchWanted(); {
			case wanted && watch == nil:
				watch = time.NewTicker(watchInterval)
				watchC = watch.C
			case !wanted && watch != nil:
				watch.Stop()
				watch, watchC = nil, nil
			}
			antigravityExitWatchActive.Store(watch != nil)
		}
	}()
}

/* ─────────────────────────── fast exit watch ─────────────────────────── */

// The fast exit watch closes the gap between a direct run's exit and its debt.
// The tick lists the log directory once a minute; the watch, every
// antigravityExitWatchInterval and only while a candidate, a process-only PID or
// an unpaid proven floor is tracked, probes the tracked PIDs by start token and
// stats each tracked candidate file — never a directory listing, never the
// sentinel's process scan. Its cost is bounded by the existing caps
// (antigravityCandidateCap × antigravityCandidateMaxPIDs probes plus
// antigravityCandidateCap stats, and antigravityProcessOnlyCap probes).
var (
	// antigravityExitWatchWake asks the tick's goroutine to re-decide whether
	// the watch should run, after a pass outside it (a gather, the startup
	// scan, a detached hand-off) changed what is tracked.
	antigravityExitWatchWake = make(chan struct{}, 1)
	// antigravityExitWatchActive reports whether the watch's ticker exists.
	antigravityExitWatchActive atomic.Bool
)

func wakeAntigravityExitWatch() {
	select {
	case antigravityExitWatchWake <- struct{}{}:
	default:
	}
}

// antigravityExitWatchWanted reports whether anything is tracked that the
// watch can move: a candidate (live, or exited and awaiting its stability
// check), a process-only PID, or a proven floor no debt covers yet.
func antigravityExitWatchWanted() bool {
	lockAntigravityLogIndex()
	defer unlockAntigravityLogIndex()
	idx := &antigravityLogIndex
	if len(idx.processOnly) > 0 || idx.pendingOwedProven {
		return true
	}
	for _, entry := range idx.entries {
		if entry.class == antigravityLogCandidate {
			return true
		}
	}
	return false
}

// antigravityExitWatchPoll is one watch poll: the tracked-only pass, then — when
// it owed a run — one full discovery pass, and a nudge for an unpaid proven
// floor. A nudge refused by the cooldown, the read spacing or a running own
// child stamps nothing, so the next poll (seconds later) retries it; once a
// debt covers the floor the watch stops tracking it and the debt's own retry
// schedule owns it.
func antigravityExitWatchPoll() {
	if IsShutdownInProgress() {
		return
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return
	}
	now := antigravityUsageFreshnessNow()
	observedMs := cachedAntigravityObservedMs()
	res, newlyOwed := antigravityExitWatchPass(now, observedMs)
	antigravityApplyDiscovery(res, now)
	owed := antigravityOwedFloor{At: res.owed, Proven: res.owedProven}
	if newlyOwed {
		owed = antigravityDiscover(antigravityQuotaBases(home), now)
	}
	antigravityNudgeProvenFloor(now, observedMs, owed)
}

// antigravityExitWatchPass re-evaluates only what is tracked: each candidate's
// file is stat'ed (and re-read only when it changed while no tracked PID is
// live — a live run's growing log is the tick's business), then candidates and
// process-only PIDs are evaluated exactly as a pass would. newlyOwed says the
// pending floor moved.
func antigravityExitWatchPass(now time.Time, observedMs int64) (antigravityDiscoveryResult, bool) {
	var res antigravityDiscoveryResult
	lockAntigravityLogIndex()
	defer unlockAntigravityLogIndex()
	idx := &antigravityLogIndex
	before := idx.pendingOwed
	for _, entry := range idx.entries {
		if entry.class != antigravityLogCandidate {
			continue
		}
		stat, ok := antigravityStatLog(entry.path)
		if !ok || stat == (antigravityLogStat{size: entry.size, mtime: entry.mtime}) {
			continue
		}
		if !antigravityCandidateLiveLocked(entry) {
			antigravityClassifyLogLocked(entry, stat, now, observedMs, &res)
		}
	}
	for _, entry := range idx.entries {
		if entry.class == antigravityLogCandidate {
			antigravityEvaluateCandidateLocked(entry, now, observedMs, &res)
		}
	}
	antigravityEvaluateProcessOnlyLocked(now, observedMs, &res)
	antigravityPublishOwedLocked(observedMs, &res)
	return res, idx.pendingOwed.After(before)
}

// antigravityCandidateLiveLocked reports whether any tracked process of the
// candidate is still running (or cannot be read, or is past the tracked set).
func antigravityCandidateLiveLocked(entry *antigravityLogEntry) bool {
	if entry.pidOverflow {
		return true
	}
	for _, p := range entry.pids {
		if antigravityTrackedPIDProbe(p) != processGone {
			return true
		}
	}
	return false
}

// antigravityNudgeProvenFloor nudges an unpaid proven floor, and stops tracking
// it once a debt covers it.
func antigravityNudgeProvenFloor(now time.Time, observedMs int64, owed antigravityOwedFloor) {
	if !owed.Proven || owed.At.IsZero() {
		return
	}
	if !antigravityDebtCoversFloor(owed.At) {
		nudgeAntigravityUsageRefreshFloor(now, observedMs, owed)
		if !antigravityDebtCoversFloor(owed.At) {
			return
		}
	}
	lockAntigravityLogIndex()
	if idx := &antigravityLogIndex; !idx.pendingOwed.After(owed.At) {
		idx.pendingOwedProven = false
	}
	unlockAntigravityLogIndex()
}

// antigravityDebtCoversFloor reports whether a pending debt already asks for a
// reading at or after floor. Never called with the index lock held.
func antigravityDebtCoversFloor(floor time.Time) bool {
	state := readAntigravityUsageFreshness()
	return state.RefreshOwedAtMs != 0 && state.RefreshOwedFloorMs >= floor.UnixMilli()
}

// stopAntigravityDiscovery stops the tick and waits for a pass in flight.
func stopAntigravityDiscovery() {
	if done := signalAntigravityDiscoveryStop(); done != nil {
		<-done
	}
}

// stopAntigravityDiscoveryWithin stops the tick and waits at most d for a pass
// in flight — a Windows sentinel scan can sit in its 20 s command timeout. It
// reports false when the pass is still running; that pass returns on its own
// and shutdown does not wait for it.
func stopAntigravityDiscoveryWithin(d time.Duration) bool {
	done := signalAntigravityDiscoveryStop()
	if done == nil {
		return true
	}
	timer := time.NewTimer(max(d, 0))
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// signalAntigravityDiscoveryStop closes the tick's stop channel and returns its
// done channel (nil when the tick is not running).
func signalAntigravityDiscoveryStop() chan struct{} {
	d := &antigravityDiscovery
	d.mu.Lock()
	stop, done := d.stop, d.done
	d.stop, d.done = nil, nil
	d.mu.Unlock()
	if stop == nil {
		return nil
	}
	close(stop)
	return done
}

// antigravityDiscoveryRunning reports whether the tick is running.
func antigravityDiscoveryRunning() bool {
	d := &antigravityDiscovery
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stop != nil
}

// antigravityDiscoveryTick is one tick: a pass while `agy` is installed, then
// the nudge for anything owed.
func antigravityDiscoveryTick() {
	if IsShutdownInProgress() || antigravityExecutablePath() == "" {
		return
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return
	}
	now := antigravityUsageFreshnessNow()
	owed := antigravityDiscover(antigravityQuotaBases(home), now)
	if owed.At.IsZero() || antigravityOwnChildRunning() {
		return
	}
	nudgeAntigravityUsageRefreshFloor(now, cachedAntigravityObservedMs(), owed)
}

// antigravityOwedFloor is the newest owe-ready floor no reading covers yet
// (At zero: none), and whether its run's exit was proven — which lets the nudge
// owe it without the minute's settle guard.
type antigravityOwedFloor struct {
	At     time.Time
	Proven bool
	// Aged marks a floor no run raised: the reading of a gated build simply
	// got too old (antigravityAgedReadingFloor). It owes one ordinary debt,
	// but it never replaces a terminal one — only a newer RUN may do that.
	Aged bool
	// Outdated marks an Aged floor raised because the replayed reading was
	// written under an older antigravityQuotaSchemaVersion
	// (antigravityOutdatedSchemaFloor). It changes only the log wording.
	Outdated bool
}

// antigravityDiscover runs one pass and applies its floors; returns the newest
// owe-ready floor no reading covers yet.
func antigravityDiscover(bases []string, now time.Time) antigravityOwedFloor {
	res := antigravityDiscoveryPass(bases, now, cachedAntigravityObservedMs())
	antigravityApplyDiscovery(res, now)
	return antigravityOwedFloor{At: res.owed, Proven: res.owedProven}
}

func antigravityApplyDiscovery(res antigravityDiscoveryResult, now time.Time) {
	defer wakeAntigravityExitWatch()
	// Before any nudge the caller sends, so the read that pays a detached run's
	// debt already sees its evidence.
	for _, e := range res.evidence {
		recordAntigravityRunEvidence(e.floor, e.pid, now)
	}
	for _, floorMs := range res.arm {
		armAntigravityCandidateFloor(floorMs)
	}
	for _, floorMs := range res.release {
		releaseAntigravityCandidateFloor(floorMs)
	}
	if res.heldOwed > 0 {
		fmt.Printf("%s[antigravity-discovery] candidates owed at the hold limit: count=%d%s\n",
			colorYellow, res.heldOwed, colorReset)
	}
	if res.needScan {
		antigravityCheckSentinel(now)
	}
}

// antigravityCheckSentinel releases the sentinel on a checked scan that finds
// no unmanaged `agy` the index is not already tracking.
func antigravityCheckSentinel(now time.Time) {
	procs, ok := antigravityProcessScan()
	if !ok {
		return
	}
	var release int64
	lockAntigravityLogIndex()
	idx := &antigravityLogIndex
	if idx.sentinel != nil {
		untracked := false
		for _, p := range procs {
			if !isAntigravityProcessName(p.Name) ||
				antigravityOwnOrManagedNowLocked(p.PID, now) ||
				globalProcessRegistry.IsRegistered(p.PID) || globalProcessRegistry.IsRegistered(p.ParentPID) {
				continue
			}
			tracked := false
			for _, po := range idx.processOnly {
				if po.pid == p.PID {
					tracked = true
					break
				}
			}
			if !tracked {
				untracked = true
				break
			}
		}
		if !untracked {
			antigravityOweLocked(now)
			release = idx.sentinel.floorMs
			idx.sentinel = nil
		}
	}
	unlockAntigravityLogIndex()
	releaseAntigravityCandidateFloor(release)
}

// antigravityStartupScan runs the first pass (the startup scan) and adds live
// unmanaged `agy` processes the listing cannot tie to a log. Its floors are
// NOT applied: the caller adopts the previous process's floor first, then
// applies them, so a candidate armed now cannot mask the floor a crashed or
// updated process left behind.
func antigravityStartupScan(now time.Time) (antigravityDiscoveryResult, bool) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return antigravityDiscoveryResult{}, false
	}
	lockAntigravityLogIndex()
	primed := antigravityLogIndex.primed
	unlockAntigravityLogIndex()
	if primed {
		return antigravityDiscoveryResult{}, false
	}
	res := antigravityDiscoveryPass(antigravityQuotaBases(home), now, cachedAntigravityObservedMs())
	if procs, ok := antigravityProcessScan(); ok {
		lockAntigravityLogIndex()
		for _, p := range procs {
			if !isAntigravityProcessName(p.Name) ||
				antigravityOwnOrManagedNowLocked(p.PID, now) ||
				globalProcessRegistry.IsRegistered(p.PID) || globalProcessRegistry.IsRegistered(p.ParentPID) {
				continue
			}
			if antigravityIndexTracksPIDLocked(p.PID) {
				continue
			}
			token, err := antigravityProcessStartToken(p.PID)
			if err != nil {
				continue
			}
			entry := &antigravityLogEntry{firstSeen: now, pids: []antigravityTrackedPID{{pid: p.PID, token: token}}}
			antigravityTrackProcessOnlyLocked(entry, &res)
		}
		unlockAntigravityLogIndex()
	}
	return res, true
}

// antigravityIndexTracksPIDLocked reports whether something already watches
// pid for its exit: a live candidate's PID, or a process-only entry. A settled,
// owned or noPID entry can still list the PID from an earlier classification,
// but nothing evaluates it, so it does not count.
func antigravityIndexTracksPIDLocked(pid int) bool {
	idx := &antigravityLogIndex
	for _, entry := range idx.entries {
		if entry.class == antigravityLogCandidate && antigravityTrackedFind(entry.pids, pid) != nil {
			return true
		}
	}
	for _, po := range idx.processOnly {
		if po.pid == pid {
			return true
		}
	}
	return false
}

// antigravityNewestOwedLog is the gather's view: the newest owe-ready floor
// under bases (zero when none). It runs a pass, so a gather sees what the tick
// would, but never nudges — the gather does that itself — and never runs the
// sentinel's process scan (a PowerShell child of about a second): that would
// spend the gather budget every provider shares. The tick owns that scan.
func antigravityNewestOwedFloor(bases []string, now time.Time) antigravityOwedFloor {
	res := antigravityDiscoveryPass(bases, now, cachedAntigravityObservedMs())
	res.needScan = false
	antigravityApplyDiscovery(res, now)
	return antigravityOwedFloor{At: res.owed, Proven: res.owedProven}
}

// antigravityNewestOwedLog is antigravityNewestOwedFloor's instant alone.
func antigravityNewestOwedLog(bases []string, now time.Time) time.Time {
	return antigravityNewestOwedFloor(bases, now).At
}

// resetAntigravityLogIndex clears the index. Tests only.
func resetAntigravityLogIndex() {
	lockAntigravityLogIndex()
	idx := &antigravityLogIndex
	idx.primed = false
	idx.known = map[string]map[string]struct{}{}
	idx.entries = map[string]*antigravityLogEntry{}
	idx.newestStat = map[string]antigravityLogStat{}
	idx.processOnly, idx.sentinel = nil, nil
	idx.ownRunning, idx.ownPIDs, idx.managedPIDs, idx.detached = 0, nil, nil, nil
	idx.ownBlocks = nil
	idx.pendingOwed, idx.pendingOwedProven = time.Time{}, false
	unlockAntigravityLogIndex()
	antigravityLiveRunsMu.Lock()
	antigravityCandidateFloors = map[int64]int{}
	antigravityLiveRunsMu.Unlock()
}

// antigravityCandidatePaths lists the paths of base's current candidates, so a
// bounded log listing still sees a long direct session whose log has fallen
// out of the newest names.
func antigravityCandidatePaths(base string) []string {
	lockAntigravityLogIndex()
	defer unlockAntigravityLogIndex()
	var paths []string
	for path, entry := range antigravityLogIndex.entries {
		if entry.base == base && entry.class == antigravityLogCandidate {
			paths = append(paths, path)
		}
	}
	sort.Strings(paths)
	return paths
}

/* ─────────────────────────── block evidence ─────────────────────────── */

var (
	// antigravityAuthenticatedPattern is the login line each run writes.
	antigravityAuthenticatedPattern = regexp.MustCompile(`authenticated successfully as ([^\s"'<>]+@[^\s"'<>]+)`)
	// antigravityExhaustedPattern is a quota refusal with its reset, e.g.
	// "RESOURCE_EXHAUSTED (code 429): ... Resets in 1h39m21s."
	antigravityExhaustedPattern = regexp.MustCompile(`RESOURCE_EXHAUSTED[^\n]*?Resets in ((?:\d+h)?(?:\d+m)?(?:\d+(?:\.\d+)?s)?)`)
	// antigravityGlogPrefix is the glog header a line may carry
	// ("I0929 20:43:56.123456 ..."), local time, no year.
	antigravityGlogPrefix = regexp.MustCompile(`^[IWEF](\d{2})(\d{2}) (\d{2}):(\d{2}):(\d{2})`)
)

// antigravityBlockEvidence extracts, from ONE run's block, the account it
// authenticated as and the instants its quota refusals said the quota resets.
// A reset is anchored to its line's own glog time when the line carries one,
// else to at. Nothing here is logged or kept beyond the caller.
func antigravityBlockEvidence(block []byte, at time.Time) (email string, resets []time.Time) {
	if m := antigravityAuthenticatedPattern.FindSubmatch(block); m != nil {
		email = strings.TrimRight(string(m[1]), ".,;:)]")
	}
	for _, line := range bytes.Split(block, []byte("\n")) {
		m := antigravityExhaustedPattern.FindSubmatch(line)
		if m == nil || len(m[1]) == 0 {
			continue
		}
		d, err := time.ParseDuration(string(m[1]))
		if err != nil || d <= 0 {
			continue
		}
		resets = append(resets, antigravityLineTime(line, at).Add(d))
	}
	return email, resets
}

// antigravityLineTime is a glog line's local time, or at when it has none. A
// repeated-hour line keeps Go's offset choice: unlike a log name, a line has
// no mtime to break the tie.
func antigravityLineTime(line []byte, at time.Time) time.Time {
	m := antigravityGlogPrefix.FindSubmatch(bytes.TrimSpace(line))
	if m == nil {
		return at
	}
	parts := make([]int, 5)
	for i := range parts {
		parts[i], _ = strconv.Atoi(string(m[i+1]))
	}
	zone := antigravityLogZone()
	local := at.In(zone)
	t := time.Date(local.Year(), time.Month(parts[0]), parts[1], parts[2], parts[3], parts[4], 0, zone)
	if t.After(at.Add(24 * time.Hour)) {
		// A December line read in January.
		t = t.AddDate(-1, 0, 0)
	}
	return t
}

// antigravityLogStartedBy is when every run in the log had started by: its
// name-second as resolved by the file's mtime, which a same-second second run
// shares. Zero for an unstamped name, whose runs' start is unknown.
func antigravityLogStartedBy(entry *antigravityLogEntry) time.Time {
	if !antigravityLogNamePattern.MatchString(filepath.Base(entry.path)) {
		return time.Time{}
	}
	return entry.nameAt
}
