// File: load_report_volumes.go
// -----------------------------------------------------------------------------
// The free space of each of this computer's volumes, for the load report's
// extension (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md §9.5). Every
// volume is read; load_report_volume_order.go says which ones are sent first.
//
// A dead network mount can block both calls this makes, for ever: the list
// (GetVolumeInformationW on Windows, getfsstat on macOS) and the reading of one
// volume. A blocked system call cannot be cancelled, so each runs on its own
// goroutine, is waited for at most loadVolumeProbeTimeout, and is never started
// again while an earlier one has not returned.
// -----------------------------------------------------------------------------

package main

import (
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/disk"
)

const (
	// loadPartitionsTTL is how long a list of mounts is used. Listing is the
	// expensive half; reading one volume's free space is not.
	loadPartitionsTTL = 5 * time.Minute
	// loadVolumeProbeTimeout bounds a sample's wait for all its volumes together.
	loadVolumeProbeTimeout = 2 * time.Second
)

// loadVolume is one volume as the extension carries it, sizes in MiB.
type loadVolume struct {
	Mount   string `json:"mount"`
	Drive   string `json:"drive"`
	TotalMB int64  `json:"totalMB"`
	FreeMB  int64  `json:"freeMB"`
}

type volumeSampler struct {
	partitions func() ([]disk.PartitionStat, error)
	usage      func(path string) (*disk.UsageStat, error)
	limit      time.Duration
	// folders are the ones whose volumes come first.
	folders func() []string

	mu       sync.Mutex
	mounts   []disk.PartitionStat
	listedAt time.Time
	// listing is closed when the listing in progress returns; nil when none is.
	listing chan struct{}
	// probing holds the mounts whose last reading has not returned.
	probing map[string]bool
}

func newVolumeSampler() *volumeSampler {
	return &volumeSampler{
		partitions: func() ([]disk.PartitionStat, error) { return disk.Partitions(false) },
		usage:      disk.Usage,
		limit:      loadVolumeProbeTimeout,
		folders:    workFolders,
		probing:    map[string]bool{},
	}
}

// sample reads every listed volume, in the order of orderVolumes. A volume that
// cannot be read, or has not answered in time, is left out.
func (s *volumeSampler) sample(now time.Time) []loadVolume {
	mounts := orderVolumes(s.currentMounts(now), s.folders())
	type reading struct {
		index  int
		volume loadVolume
		ok     bool
	}
	readings := make(chan reading, len(mounts))
	started := 0
	for i, p := range mounts {
		if !s.beginProbe(p.Mountpoint) {
			continue
		}
		started++
		go func() {
			volume, ok := s.read(p)
			s.endProbe(p.Mountpoint)
			readings <- reading{i, volume, ok}
		}()
	}

	answered := make([]reading, len(mounts))
	timer := time.NewTimer(s.limit)
	defer timer.Stop()
collect:
	for range started {
		select {
		case r := <-readings:
			answered[r.index] = r
		case <-timer.C:
			break collect
		}
	}
	var volumes []loadVolume
	for _, r := range answered {
		if r.ok {
			volumes = append(volumes, r.volume)
		}
	}
	return volumes
}

// currentMounts answers the cached list, refreshing it when it is old. Only the
// first listing is waited for: a later one replaces the list in use when it
// returns.
func (s *volumeSampler) currentMounts(now time.Time) []disk.PartitionStat {
	s.mu.Lock()
	if s.listing == nil && (s.listedAt.IsZero() || now.Sub(s.listedAt) >= loadPartitionsTTL) {
		s.listedAt = now
		s.listing = make(chan struct{})
		go s.list(s.listing)
	}
	mounts, listing := s.mounts, s.listing
	s.mu.Unlock()
	if mounts != nil || listing == nil {
		return mounts
	}

	timer := time.NewTimer(s.limit)
	defer timer.Stop()
	select {
	case <-listing:
	case <-timer.C:
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mounts
}

func (s *volumeSampler) list(done chan struct{}) {
	parts, err := s.partitions()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		s.mounts = distinctMounts(parts)
	}
	s.listing = nil
	close(done)
}

// distinctMounts keeps one entry per mount point: Linux lists one again for
// each filesystem mounted over it, and only one of them can be read.
func distinctMounts(parts []disk.PartitionStat) []disk.PartitionStat {
	seen := make(map[string]bool, len(parts))
	mounts := make([]disk.PartitionStat, 0, len(parts))
	for _, p := range parts {
		if !seen[p.Mountpoint] {
			seen[p.Mountpoint] = true
			mounts = append(mounts, p)
		}
	}
	return mounts
}

func (s *volumeSampler) beginProbe(mount string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.probing[mount] {
		return false
	}
	s.probing[mount] = true
	return true
}

func (s *volumeSampler) endProbe(mount string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.probing, mount)
}

// read answers false for a volume with no total, as diskEntriesFromPartitions
// does, and for one under 1 MiB (macOS devfs), which has no size in this unit.
func (s *volumeSampler) read(p disk.PartitionStat) (loadVolume, bool) {
	u, err := s.usage(p.Mountpoint)
	if err != nil || u == nil || u.Total < bytesPerMB {
		return loadVolume{}, false
	}
	return loadVolume{
		Mount:   p.Mountpoint,
		Drive:   p.Device,
		TotalMB: int64(u.Total / bytesPerMB),
		FreeMB:  int64(u.Free / bytesPerMB),
	}, true
}
