// What the load report's extension holds, and when it is worth a report
// (load_report_ext.go, spawnLedger.sessionTrees).
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
)

func readExt(t *testing.T, raw string) loadReportExt {
	t.Helper()
	var ext loadReportExt
	if err := json.Unmarshal([]byte(raw), &ext); err != nil {
		t.Fatalf("decode %q: %v", raw, err)
	}
	return ext
}

func someSessions(n int) []loadSession {
	sessions := make([]loadSession, n)
	for i := range sessions {
		rss := int64((i*7)%n) * 10
		sessions[i] = loadSession{ID: fmt.Sprintf("session-%03d", i), RssMB: rss, PeakMB: rss, Procs: 3, Read: 3}
	}
	return sessions
}

func someVolumes(n int, mountPrefix string) []loadVolume {
	volumes := make([]loadVolume, n)
	for i := range volumes {
		volumes[i] = loadVolume{Mount: fmt.Sprintf("%s%02d", mountPrefix, i), Drive: "/dev/x", TotalMB: 2048, FreeMB: 1024}
	}
	return volumes
}

// The shared vectors hold the same shape, so the device writes exactly what the
// server's tests read.
func TestBuildLoadReportExtMatchesTheSharedVector(t *testing.T) {
	var want string
	for _, vector := range readLoadReportContract(t).Vectors {
		if vector.Name == "v3-volumes-and-sessions" {
			want = vector.Report.Ext
		}
	}
	ext := readExt(t, want)
	if got := buildLoadReportExt(ext.Volumes, ext.Sessions, ext.Orphans); got != want {
		t.Fatalf("ext:\n got %s\nwant %s", got, want)
	}
}

func TestBuildLoadReportExtKeepsTheLargestSessionsAndTheFirstVolumes(t *testing.T) {
	sessions := someSessions(40)
	first := sessions[0]
	raw := buildLoadReportExt(someVolumes(30, "/mnt/"), sessions, nil)
	if len(raw) > loadReportExtMaxBytes {
		t.Fatalf("%d bytes, over the limit", len(raw))
	}
	ext := readExt(t, raw)

	if len(ext.Sessions) != 16 || ext.SessionsOmitted != 24 {
		t.Fatalf("sessions = %d and %d omitted, want 16 and 24", len(ext.Sessions), ext.SessionsOmitted)
	}
	for i, s := range ext.Sessions {
		if want := int64(39-i) * 10; s.RssMB != want {
			t.Fatalf("session %d uses %dMB, want %dMB (largest first)", i, s.RssMB, want)
		}
	}
	if sessions[0] != first {
		t.Fatal("building the extension reordered the caller's sessions")
	}
	if len(ext.Volumes) != 16 || ext.VolumesOmitted != 14 {
		t.Fatalf("volumes = %d and %d omitted, want 16 and 14", len(ext.Volumes), ext.VolumesOmitted)
	}
	if ext.Volumes[0].Mount != "/mnt/00" || ext.Volumes[15].Mount != "/mnt/15" {
		t.Fatalf("volumes %q..%q, want the first 16 in order", ext.Volumes[0].Mount, ext.Volumes[15].Mount)
	}
}

func TestBuildLoadReportExtFitsTheByteLimit(t *testing.T) {
	// Sessions are dropped first, and here that is enough.
	raw := buildLoadReportExt(someVolumes(14, "/"+strings.Repeat("m", 480)), someSessions(16), nil)
	ext := readExt(t, raw)
	if len(raw) > loadReportExtMaxBytes {
		t.Fatalf("%d bytes, over the limit", len(raw))
	}
	if len(ext.Volumes) != 14 || ext.VolumesOmitted != 0 {
		t.Fatalf("volumes = %d and %d omitted, want all 14", len(ext.Volumes), ext.VolumesOmitted)
	}
	if len(ext.Sessions) == 0 || len(ext.Sessions) == 16 || len(ext.Sessions)+ext.SessionsOmitted != 16 {
		t.Fatalf("sessions = %d and %d omitted, want some of 16", len(ext.Sessions), ext.SessionsOmitted)
	}

	// Here it is not, so volumes go as well.
	raw = buildLoadReportExt(someVolumes(16, "/"+strings.Repeat("m", 1000)), someSessions(3), &loadOrphans{Mode: leftoverModeDryRun})
	ext = readExt(t, raw)
	if len(raw) > loadReportExtMaxBytes {
		t.Fatalf("%d bytes, over the limit", len(raw))
	}
	if len(ext.Sessions) != 0 || ext.SessionsOmitted != 3 {
		t.Fatalf("sessions = %d and %d omitted, want none of 3", len(ext.Sessions), ext.SessionsOmitted)
	}
	if len(ext.Volumes) == 0 || len(ext.Volumes)+ext.VolumesOmitted != 16 {
		t.Fatalf("volumes = %d and %d omitted, want some of 16", len(ext.Volumes), ext.VolumesOmitted)
	}
	if ext.Orphans == nil {
		t.Fatal("the leftover counts were dropped to make room")
	}
}

func TestBuildLoadReportExtRendersEmptyLists(t *testing.T) {
	want := `{"v":1,"volumes":[],"volumesOmitted":0,"sessions":[],"sessionsOmitted":0}`
	if got := buildLoadReportExt(nil, nil, nil); got != want {
		t.Fatalf("ext = %s, want %s", got, want)
	}
}

// Contract pin: the keys are the ones shared-constants normalizeLoadReportExt
// reads, and it keeps the counts only when every one is a number.
func TestBuildLoadReportExtCarriesTheLeftoverCounts(t *testing.T) {
	want := `{"v":1,"volumes":[],"volumesOmitted":0,"sessions":[],"sessionsOmitted":0,` +
		`"orphans":{"mode":"dryrun","seen":3,"wouldEnd":1,"ended":0,"inUse":2}}`
	got := buildLoadReportExt(nil, nil, &loadOrphans{Mode: leftoverModeDryRun, Seen: 3, WouldEnd: 1, InUse: 2})
	if got != want {
		t.Fatalf("ext = %s, want %s", got, want)
	}
}

func TestMeasureSessionsKeepsThePeakOfWholeSamples(t *testing.T) {
	rss := map[int]uint64{}
	withLoadProbes(t, nil, nil, 0, false, 0, nil, rss)
	reporter := &loadReporter{}
	measure := func(trees ...sessionTree) []loadSession {
		loadProbeSessionTrees = func() []sessionTree { return trees }
		return reporter.measureSessions()
	}
	tree := sessionTree{SessionID: "s", PIDs: []int{1, 2}, Known: true}
	expect := func(step string, got []loadSession, want loadSession) {
		t.Helper()
		if len(got) != 1 || got[0] != want {
			t.Fatalf("%s: %+v, want %+v", step, got, want)
		}
	}

	expect("its process exited before it was read", measure(sessionTree{SessionID: "s", Known: true}), loadSession{ID: "s", PeakMB: -1})
	rss[1] = 500 * bytesPerMB
	expect("one process unread", measure(tree), loadSession{ID: "s", RssMB: 500, PeakMB: -1, Procs: 2, Read: 1})
	unknown := tree
	unknown.Known = false
	rss[2] = 100 * bytesPerMB
	expect("children unknown", measure(unknown), loadSession{ID: "s", RssMB: 600, PeakMB: -1, Procs: 2, Read: 2})
	expect("whole", measure(tree), loadSession{ID: "s", RssMB: 600, PeakMB: 600, Procs: 2, Read: 2})
	rss[1] = 200 * bytesPerMB
	expect("lower", measure(tree), loadSession{ID: "s", RssMB: 300, PeakMB: 600, Procs: 2, Read: 2})
	rss[1] = 900 * bytesPerMB
	expect("higher but not known", measure(unknown), loadSession{ID: "s", RssMB: 1000, PeakMB: 600, Procs: 2, Read: 2})
	expect("higher", measure(tree), loadSession{ID: "s", RssMB: 1000, PeakMB: 1000, Procs: 2, Read: 2})

	ended := tree
	ended.Released = true
	if got := measure(ended); len(got) != 0 {
		t.Fatalf("a session that ended is still reported: %+v", got)
	}
	if len(reporter.peaks) != 0 {
		t.Fatalf("peaks = %v after the session ended", reporter.peaks)
	}
	expect("the id used again", measure(unknown), loadSession{ID: "s", RssMB: 1000, PeakMB: -1, Procs: 2, Read: 2})
}

func TestMeasureSessionsCapsTheRSSWalk(t *testing.T) {
	tree := sessionTree{SessionID: "s", Known: true}
	rss := map[int]uint64{}
	for pid := 1; pid <= loadSessionPidCap+5; pid++ {
		tree.PIDs = append(tree.PIDs, pid)
		rss[pid] = bytesPerMB
	}
	withLoadProbes(t, nil, nil, 0, false, 0, nil, rss)
	withExtProbes(t, nil, []sessionTree{tree})

	got := (&loadReporter{}).measureSessions()
	want := loadSession{ID: "s", RssMB: loadSessionPidCap, PeakMB: -1, Procs: loadSessionPidCap + 5, Read: loadSessionPidCap}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("sessions = %+v, want %+v", got, want)
	}
}

func TestMaterialChangeOfTheExtension(t *testing.T) {
	const gb = 1024
	volume := func(mount string, totalMB, freeMB int64) loadVolume {
		return loadVolume{Mount: mount, TotalMB: totalMB, FreeMB: freeMB}
	}
	session := func(id string, peakMB int64) loadSession { return loadSession{ID: id, PeakMB: peakMB} }
	report := func(volumes []loadVolume, sessions []loadSession) deviceLoadReport {
		return deviceLoadReport{Timestamp: 1, SignedVersion: loadReportSignedVersionExt, volumes: volumes, sessions: sessions}
	}
	small := volume("/", 50*gb, 30*gb)
	large := volume("/data", 2048*gb, 1000*gb)
	for _, c := range []struct {
		name       string
		prev, next deviceLoadReport
		want       bool
	}{
		{"nothing moved", report([]loadVolume{small}, []loadSession{session("a", 500)}), report([]loadVolume{small}, []loadSession{session("a", 500)}), false},
		{"500 MB of 50 GB", report([]loadVolume{small}, nil), report([]loadVolume{volume("/", 50*gb, 30*gb-500)}, nil), false},
		{"1 GB of 50 GB used", report([]loadVolume{small}, nil), report([]loadVolume{volume("/", 50*gb, 29*gb)}, nil), true},
		{"1 GB of 50 GB freed", report([]loadVolume{small}, nil), report([]loadVolume{volume("/", 50*gb, 31*gb)}, nil), true},
		{"20 GB of 2 TB", report([]loadVolume{large}, nil), report([]loadVolume{volume("/data", 2048*gb, 980*gb)}, nil), false},
		{"21 GB of 2 TB", report([]loadVolume{large}, nil), report([]loadVolume{volume("/data", 2048*gb, 979*gb)}, nil), true},
		{"a volume appears", report([]loadVolume{small}, nil), report([]loadVolume{small, large}, nil), true},
		{"a volume disappears", report([]loadVolume{small, large}, nil), report([]loadVolume{small}, nil), true},
		{"a volume replaces another", report([]loadVolume{small}, nil), report([]loadVolume{large}, nil), true},
		{"volumes listed in another order", report([]loadVolume{small, large}, nil), report([]loadVolume{large, small}, nil), false},
		{"a session replaces another", report(nil, []loadSession{session("a", 500)}), report(nil, []loadSession{session("b", 500)}), true},
		{"a session ends", report(nil, []loadSession{session("a", 500)}), report(nil, nil), true},
		{"a peak rises 63 MB", report(nil, []loadSession{session("a", 500)}), report(nil, []loadSession{session("a", 563)}), false},
		{"a peak rises 64 MB", report(nil, []loadSession{session("a", 500)}), report(nil, []loadSession{session("a", 564)}), true},
		{"a peak of 4 GB rises 100 MB", report(nil, []loadSession{session("a", 4096)}), report(nil, []loadSession{session("a", 4196)}), false},
		{"a peak of 4 GB rises 5%", report(nil, []loadSession{session("a", 4096)}), report(nil, []loadSession{session("a", 4300)}), true},
		{"a first peak", report(nil, []loadSession{session("a", -1)}), report(nil, []loadSession{session("a", 300)}), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := materialChange(c.prev, c.next, loadReportChangePercent); got != c.want {
				t.Fatalf("materialChange = %v, want %v", got, c.want)
			}
		})
	}
}

// treeLedger is a ledger whose sessions have no Job Object and no group, which
// reads the same on every OS.
func treeLedger(t *testing.T) *spawnLedger {
	t.Helper()
	l := newTestLedger(t, t.TempDir(), "boot-now")
	l.treeGone = func(ledgerProcess, uintptr) bool { return false }
	l.probe = func(ledgerProcess) processProbeResult { return processOurs }
	return l
}

func TestSessionTreesListThisBootsSessionsReleasedOnesFlagged(t *testing.T) {
	l := treeLedger(t)
	l.entries = []*ledgerEntry{{SessionID: "earlier", BootID: "boot-before", PIDs: []ledgerProcess{{PID: 99}}}}
	l.TrackProcess("open", proc(11), false)
	l.TrackProcess("open", proc(12), false)
	l.TrackProcess("ended", proc(13), false)
	l.ReleaseSession("ended")
	l.OpenLogicalSession("between-turns")

	want := []sessionTree{
		{SessionID: "open", PIDs: []int{11, 12}},
		{SessionID: "ended", Released: true, PIDs: []int{13}},
		{SessionID: "between-turns"},
	}
	trees := l.sessionTrees()
	if !reflect.DeepEqual(trees, want) {
		t.Fatalf("trees = %+v, want %+v", trees, want)
	}

	withLoadProbes(t, nil, nil, 0, false, 0, nil, nil)
	withExtProbes(t, nil, trees)
	for _, s := range (&loadReporter{}).measureSessions() {
		if s.ID == "ended" {
			t.Fatal("the extension carries a session that ended")
		}
	}
}

// Without a job or a group only the recorded process can be counted, and only
// while the PID is still its own.
func TestSessionTreesLeaveOutAPIDThatIsNoLongerTheRecordedProcess(t *testing.T) {
	l := treeLedger(t)
	l.TrackProcess("open", proc(11), false)
	l.TrackProcess("open", proc(12), false)
	l.TrackProcess("open", proc(13), false)
	l.probe = func(p ledgerProcess) processProbeResult {
		return map[int]processProbeResult{11: processOurs, 12: processGone, 13: processUnknown}[p.PID]
	}
	want := []sessionTree{{SessionID: "open", PIDs: []int{11}}}
	if trees := l.sessionTrees(); !reflect.DeepEqual(trees, want) {
		t.Fatalf("trees = %+v, want %+v", trees, want)
	}
}

// A process that the ledger could not record is missing from its session's tree
// until it ends.
func TestSessionTreesAreNotKnownWhileAProcessIsUnrecorded(t *testing.T) {
	for name, refuse := range map[string]func(l *spawnLedger){
		"its start time was not read": func(l *spawnLedger) {
			l.startToken = func(int) (string, error) { return "", errors.New("unread") }
		},
		"the session has too many": func(l *spawnLedger) {
			l.mu.Lock()
			defer l.mu.Unlock()
			for e := l.entries[0]; len(e.PIDs) < spawnLedgerMaxPIDs; {
				e.PIDs = append(e.PIDs, e.PIDs[0])
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newRealLedger(t, filepath.Join(t.TempDir(), spawnLedgerFileName), "boot-now")
			first, _ := startLedgerChild(t, "grok-smoke-hang")
			second, _ := startLedgerChild(t, "grok-smoke-hang")
			expect := func(step string, known bool) {
				t.Helper()
				tree := l.sessionTrees()[0]
				if tree.Known != known || !slices.Contains(tree.PIDs, first.Process.Pid) || slices.Contains(tree.PIDs, second.Process.Pid) {
					t.Fatalf("%s: tree = %+v, want %d without %d, known %v", step, tree, first.Process.Pid, second.Process.Pid, known)
				}
			}
			l.TrackProcess("s", first.Process, false)
			expect("recorded", true)
			refuse(l)
			l.TrackProcess("s", second.Process, false)
			expect("the second runs", false)
			_ = second.Process.Kill()
			l.UntrackProcess("s", second.Process.Pid)
			expect("the second ended", true)
		})
	}
}

func TestJoinTreesIsKnownOnlyWhenEveryTreeIs(t *testing.T) {
	whole := processTree{PIDs: []int{1, 5, 6}, Known: true}
	over := processTree{Known: true, Over: true}
	for _, c := range []struct {
		name  string
		parts []processTree
		pids  []int
		known bool
	}{
		{"two known, each process once", []processTree{whole, {PIDs: []int{2, 6}, Known: true}}, []int{1, 5, 6, 2}, true},
		{"one alone", []processTree{whole, {PIDs: []int{2}}}, []int{1, 5, 6, 2}, false},
		{"one unproved", []processTree{{}, whole}, []int{1, 5, 6}, false},
		{"one over", []processTree{over, whole}, []int{1, 5, 6}, true},
		{"no process", nil, nil, false},
	} {
		if pids, known := joinTrees(c.parts); known != c.known || !reflect.DeepEqual(pids, c.pids) {
			t.Errorf("%s: %v known %v, want %v known %v", c.name, pids, known, c.pids, c.known)
		}
	}
}

// For -race: the reporter reads the trees while sessions start and end.
func TestSessionTreesWhileSessionsComeAndGo(t *testing.T) {
	l := newTestLedger(t, t.TempDir(), "boot-now")
	l.writeFile = func(string, []byte) error { return nil }
	l.probe = func(ledgerProcess) processProbeResult { return processOurs }
	var wg sync.WaitGroup
	for s := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := fmt.Sprintf("s-%d", s)
			for i := range 200 {
				l.TrackProcess(id, proc(1_000_000+s*1000+i), false)
				l.ReleaseSession(id)
			}
		}()
	}
	for range 200 {
		l.sessionTrees()
	}
	wg.Wait()
	if trees := l.sessionTrees(); len(trees) != 0 {
		t.Fatalf("trees = %+v after every session ended", trees)
	}
}
