// File: load_report_ext.go
// -----------------------------------------------------------------------------
// The load report's signed extension: the computer's volumes, what each
// coding-agent session uses, and how many processes finished sessions left
// running (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md
// §6.1, §9.5). It travels as JSON text inside a v3 report, which signs a digest
// of exactly that text, so neither side needs a canonical form for it.
//
// What leaves the computer is figures, mount points and session ids. Process
// names, PIDs and command lines stay here.
// -----------------------------------------------------------------------------

package main

import (
	"cmp"
	"encoding/json"
	"slices"
)

// Mirrors of shared-constants LOAD_REPORT_EXT_LIMITS. Fixed bounds.
const (
	loadReportExtVersion     = 1
	loadReportExtMaxBytes    = 8192
	loadReportExtMaxVolumes  = 16
	loadReportExtMaxSessions = 16
	loadSessionPidCap        = 256
)

// A move this large since the last report is worth a new one.
const (
	loadVolumeChangeMinMB    = 1024
	loadVolumeChangeDivisor  = 100 // 1% of the volume
	loadSessionPeakMinRiseMB = 64
	loadSessionPeakDivisor   = 20 // 5% of the peak
)

// loadSession is one session's process tree as the extension carries it. Read
// below Procs means some of the tree could not be measured.
type loadSession struct {
	ID    string `json:"id"`
	RssMB int64  `json:"rssMB"`
	// PeakMB is loadMetricUnreadable until a whole tree was measured once.
	PeakMB int64 `json:"peakMB"`
	Procs  int64 `json:"procs"`
	Read   int64 `json:"read"`
}

// loadOrphans is what the last finished leftover sweep counted
// (leftover_sweep.go).
type loadOrphans struct {
	// Mode is the one that sweep ran in.
	Mode string `json:"mode"`
	Seen int64  `json:"seen"`
	// WouldEnd counts the candidates of a dry run. In enforce they are InUse.
	WouldEnd int64 `json:"wouldEnd"`
	// Ended is always 0: the sweep ends nothing.
	Ended int64 `json:"ended"`
	InUse int64 `json:"inUse"`
}

type loadReportExt struct {
	V               int64         `json:"v"`
	Volumes         []loadVolume  `json:"volumes"`
	VolumesOmitted  int           `json:"volumesOmitted"`
	Sessions        []loadSession `json:"sessions"`
	SessionsOmitted int           `json:"sessionsOmitted"`
	// Orphans is absent until a sweep finished. A change in it is not worth a
	// report of its own.
	Orphans *loadOrphans `json:"orphans,omitempty"`
}

// Probe seams. Vars so tests never read the real machine.
var (
	loadProbeVolumes      = newVolumeSampler().sample
	loadProbeSessionTrees = func() []sessionTree { return globalSpawnLedger.sessionTrees() }
	loadProbeOrphans      = func() *loadOrphans { return globalLeftoverSweep.lastCounts() }
)

// measureSessions reads each open session's memory and keeps its running peak.
// A session that ended takes its peak with it, and one that only left processes
// behind is not a session any more. Only tick calls it.
func (r *loadReporter) measureSessions() []loadSession {
	peaks := make(map[string]int64, len(r.peaks))
	var sessions []loadSession
	for _, tree := range loadProbeSessionTrees() {
		if tree.Released {
			continue
		}
		rss, read := measureRSS(tree.PIDs, loadSessionPidCap)
		session := loadSession{
			ID:     tree.SessionID,
			RssMB:  int64(rss / bytesPerMB),
			PeakMB: loadMetricUnreadable,
			Procs:  int64(len(tree.PIDs)),
			Read:   int64(read),
		}
		if peak, ok := r.peaks[tree.SessionID]; ok {
			session.PeakMB = peak
		}
		// An empty tree (its process just exited) is not a measurement of zero.
		if tree.Known && session.Procs > 0 && session.Read == session.Procs {
			session.PeakMB = max(session.PeakMB, session.RssMB)
		}
		if session.PeakMB != loadMetricUnreadable {
			peaks[tree.SessionID] = session.PeakMB
		}
		sessions = append(sessions, session)
	}
	r.peaks = peaks
	return sessions
}

// measureRSS adds up the resident memory of at most limit of the processes, and
// says how many it could read.
func measureRSS(pids []int, limit int) (rss uint64, read int) {
	for _, pid := range pids[:min(len(pids), limit)] {
		if bytes, ok := loadProbeProcessRSS(pid); ok {
			rss += bytes
			read++
		}
	}
	return rss, read
}

// buildLoadReportExt renders the extension, the largest sessions first, within
// the entry and byte bounds. What does not fit is counted, sessions dropped
// before volumes.
func buildLoadReportExt(volumes []loadVolume, sessions []loadSession, orphans *loadOrphans) string {
	sessions = slices.Clone(sessions)
	slices.SortStableFunc(sessions, func(a, b loadSession) int { return cmp.Compare(b.RssMB, a.RssMB) })
	keepVolumes := min(len(volumes), loadReportExtMaxVolumes)
	keepSessions := min(len(sessions), loadReportExtMaxSessions)
	for {
		raw, err := json.Marshal(loadReportExt{
			V: loadReportExtVersion,
			// Appended to an empty slice: a nil one would render as null.
			Volumes:         append([]loadVolume{}, volumes[:keepVolumes]...),
			VolumesOmitted:  len(volumes) - keepVolumes,
			Sessions:        append([]loadSession{}, sessions[:keepSessions]...),
			SessionsOmitted: len(sessions) - keepSessions,
			Orphans:         orphans,
		})
		if err != nil {
			return ""
		}
		switch {
		case len(raw) <= loadReportExtMaxBytes:
			return string(raw)
		case keepSessions > 0:
			keepSessions--
		case keepVolumes > 0:
			keepVolumes--
		default:
			return ""
		}
	}
}

// extMaterialChange reports whether the volumes or sessions of two reports
// differ enough for a new one. It compares everything measured, not what fitted
// in the extension, so sessions trading places at the bound are no change.
func extMaterialChange(prev, next deviceLoadReport) bool {
	return volumesMoved(prev.volumes, next.volumes) || sessionsMoved(prev.sessions, next.sessions)
}

func volumesMoved(prev, next []loadVolume) bool {
	if len(prev) != len(next) {
		return true
	}
	before := make(map[string]loadVolume, len(prev))
	for _, v := range prev {
		before[v.Mount] = v
	}
	for _, v := range next {
		old, ok := before[v.Mount]
		if !ok || absInt64(v.FreeMB-old.FreeMB) >= max(loadVolumeChangeMinMB, v.TotalMB/loadVolumeChangeDivisor) {
			return true
		}
	}
	return false
}

func sessionsMoved(prev, next []loadSession) bool {
	if len(prev) != len(next) {
		return true
	}
	before := make(map[string]loadSession, len(prev))
	for _, s := range prev {
		before[s.ID] = s
	}
	for _, s := range next {
		old, ok := before[s.ID]
		if !ok || s.PeakMB-old.PeakMB >= max(loadSessionPeakMinRiseMB, old.PeakMB/loadSessionPeakDivisor) {
			return true
		}
	}
	return false
}
