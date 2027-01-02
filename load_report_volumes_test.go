// Reading the volumes' free space (load_report_volumes.go).
package main

import (
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shirou/gopsutil/v4/disk"
)

func partitionsOf(mounts ...string) []disk.PartitionStat {
	parts := make([]disk.PartitionStat, len(mounts))
	for i, m := range mounts {
		parts[i] = disk.PartitionStat{Mountpoint: m, Device: "dev:" + m}
	}
	return parts
}

func mountsOf(volumes []loadVolume) []string {
	mounts := make([]string, len(volumes))
	for i, v := range volumes {
		mounts[i] = v.Mount
	}
	return mounts
}

func fixedUsage(string) (*disk.UsageStat, error) {
	return &disk.UsageStat{Total: 50 << 30, Free: 20 << 30}, nil
}

func newTestVolumeSampler(parts func() ([]disk.PartitionStat, error), usage func(string) (*disk.UsageStat, error)) *volumeSampler {
	s := newVolumeSampler()
	s.partitions, s.usage = parts, usage
	s.folders = func() []string { return nil }
	return s
}

func TestVolumeSampleReportsEveryReadableVolumeInOrder(t *testing.T) {
	s := newTestVolumeSampler(
		func() ([]disk.PartitionStat, error) {
			return partitionsOf("/", "/dev", "/tiny", "/gone", "/data", "/"), nil
		},
		func(path string) (*disk.UsageStat, error) {
			switch path {
			case "/":
				// Finishing last must not move it from its place.
				time.Sleep(20 * time.Millisecond)
				return &disk.UsageStat{Total: 50 << 30, Free: 10<<30 + 5}, nil
			case "/dev":
				return &disk.UsageStat{}, nil
			case "/tiny":
				return &disk.UsageStat{Total: 200 << 10}, nil
			case "/gone":
				return nil, errors.New("not mounted")
			}
			return &disk.UsageStat{Total: 2 << 40, Free: 0}, nil
		})

	got := s.sample(time.Unix(1790000000, 0))
	want := []loadVolume{
		{Mount: "/", Drive: "dev:/", TotalMB: 51200, FreeMB: 10240},
		{Mount: "/data", Drive: "dev:/data", TotalMB: 2097152, FreeMB: 0},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("volumes = %+v, want %+v", got, want)
	}
}

func TestVolumeSampleLeavesOutAMountThatDoesNotAnswer(t *testing.T) {
	release := make(chan struct{})
	var mu sync.Mutex
	probes := map[string]int{}
	s := newTestVolumeSampler(
		func() ([]disk.PartitionStat, error) { return partitionsOf("C:", "N:", "D:"), nil },
		func(path string) (*disk.UsageStat, error) {
			mu.Lock()
			probes[path]++
			mu.Unlock()
			if path == "N:" {
				<-release
			}
			return fixedUsage(path)
		})
	probesOf := func(mount string) int {
		mu.Lock()
		defer mu.Unlock()
		return probes[mount]
	}
	now := time.Unix(1790000000, 0)

	started := time.Now()
	got := mountsOf(s.sample(now))
	took := time.Since(started)
	if !reflect.DeepEqual(got, []string{"C:", "D:"}) {
		t.Fatalf("volumes = %v, want the two that answered", got)
	}
	if took < loadVolumeProbeTimeout || took > loadVolumeProbeTimeout+5*time.Second {
		t.Fatalf("the sample took %v, want about %v", took, loadVolumeProbeTimeout)
	}

	// The old probe is still out, so this sample has nothing to wait for.
	started = time.Now()
	if got := mountsOf(s.sample(now.Add(loadSampleInterval))); !reflect.DeepEqual(got, []string{"C:", "D:"}) {
		t.Fatalf("volumes = %v, want the two that answered", got)
	}
	if took := time.Since(started); took >= loadVolumeProbeTimeout {
		t.Fatalf("the second sample waited %v for a probe it did not start", took)
	}
	if probesOf("N:") != 1 || probesOf("C:") != 2 {
		t.Fatalf("N: was probed %d times and C: %d, want 1 and 2", probesOf("N:"), probesOf("C:"))
	}

	close(release)
	if !waitUntil(time.Now().Add(10*time.Second), func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.probing) == 0
	}) {
		t.Fatal("the old probe is still recorded after it returned")
	}
	if got := mountsOf(s.sample(now.Add(2 * loadSampleInterval))); !reflect.DeepEqual(got, []string{"C:", "N:", "D:"}) {
		t.Fatalf("volumes = %v, want the mount back once it answers", got)
	}
}

func TestVolumeSampleListsTheMountsOncePerFiveMinutes(t *testing.T) {
	var lists atomic.Int64
	s := newTestVolumeSampler(func() ([]disk.PartitionStat, error) {
		if lists.Add(1) == 1 {
			return partitionsOf("/"), nil
		}
		return partitionsOf("/", "/usb"), nil
	}, fixedUsage)
	start := time.Unix(1790000000, 0)

	for at := time.Duration(0); at < loadPartitionsTTL; at += loadSampleInterval {
		if got := mountsOf(s.sample(start.Add(at))); !reflect.DeepEqual(got, []string{"/"}) {
			t.Fatalf("volumes = %v at %v", got, at)
		}
	}
	if got := lists.Load(); got != 1 {
		t.Fatalf("the mounts were listed %d times in five minutes, want 1", got)
	}

	// The refresh runs beside the sample and is used once it returns.
	if !waitUntil(time.Now().Add(10*time.Second), func() bool { return len(s.sample(start.Add(loadPartitionsTTL))) == 2 }) {
		t.Fatal("the new mount was not picked up")
	}
	if got := lists.Load(); got != 2 {
		t.Fatalf("the mounts were listed %d times, want 2", got)
	}
}

func TestVolumeSampleSurvivesAListingThatHangs(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	var lists atomic.Int64
	s := newTestVolumeSampler(func() ([]disk.PartitionStat, error) {
		if lists.Add(1) > 1 {
			<-release
		}
		return partitionsOf("/"), nil
	}, fixedUsage)
	start := time.Unix(1790000000, 0)
	s.sample(start)

	for i := range 3 {
		began := time.Now()
		got := mountsOf(s.sample(start.Add(time.Duration(i+1) * loadPartitionsTTL)))
		if !reflect.DeepEqual(got, []string{"/"}) {
			t.Fatalf("volumes = %v, want the last list's", got)
		}
		if took := time.Since(began); took >= loadVolumeProbeTimeout {
			t.Fatalf("the sample waited %v for the listing", took)
		}
	}
	if !waitUntil(time.Now().Add(10*time.Second), func() bool { return lists.Load() == 2 }) {
		t.Fatalf("the mounts were listed %d times, want 2", lists.Load())
	}
}

// The very first listing has no list to fall back on, so it is waited for, but
// not longer than a probe is.
func TestVolumeSampleGivesUpOnAFirstListingThatHangs(t *testing.T) {
	release := make(chan struct{})
	s := newTestVolumeSampler(func() ([]disk.PartitionStat, error) {
		<-release
		return partitionsOf("/"), nil
	}, fixedUsage)
	s.limit = 20 * time.Millisecond
	now := time.Unix(1790000000, 0)
	if got := s.sample(now); len(got) != 0 {
		t.Fatalf("volumes = %v before the list arrived", got)
	}
	close(release)
	s.limit = 10 * time.Second
	if got := mountsOf(s.sample(now.Add(loadSampleInterval))); !reflect.DeepEqual(got, []string{"/"}) {
		t.Fatalf("volumes = %v once the list arrived", got)
	}
}
