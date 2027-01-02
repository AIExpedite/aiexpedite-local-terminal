// File: load_report_volume_order.go
// -----------------------------------------------------------------------------
// The order of the volumes in the load report's extension. The report holds 16
// volumes, and a computer can have more: each snap of an Ubuntu computer is a
// mounted image of its own. The server judges the free space of a folder by the
// volume that holds it, so the volumes with work on them come first.
// -----------------------------------------------------------------------------

package main

import (
	"cmp"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/shirou/gopsutil/v4/disk"
)

// The places of a volume in the report, first to last.
const (
	volumeOfTheWork = iota
	volumeWritable
	volumeReadOnly
	volumeReadOnlyImage
)

// readOnlyImageTypes are the file systems of mounted images, as the systems name
// them, in lower case.
var readOnlyImageTypes = []string{"squashfs", "erofs", "iso9660", "cd9660", "cdfs", "udf"}

// orderVolumes puts the volumes that hold folders first, then those that can be
// written to, then the read-only ones, images last. Equal ones keep their order.
func orderVolumes(mounts []disk.PartitionStat, folders []string) []disk.PartitionStat {
	work := map[string]bool{}
	for _, folder := range folders {
		if mount, ok := mountHolding(mounts, folder); ok {
			work[mount] = true
		}
	}
	place := func(p disk.PartitionStat) int {
		switch {
		case work[p.Mountpoint]:
			return volumeOfTheWork
		case !slices.Contains(p.Opts, "ro"):
			return volumeWritable
		case isReadOnlyImage(p):
			return volumeReadOnlyImage
		}
		return volumeReadOnly
	}
	ordered := slices.Clone(mounts)
	slices.SortStableFunc(ordered, func(a, b disk.PartitionStat) int { return cmp.Compare(place(a), place(b)) })
	return ordered
}

// isReadOnlyImage judges a volume that is mounted read-only. macOS mounts a disk
// image with the file system that is in it, under /Volumes.
func isReadOnlyImage(p disk.PartitionStat) bool {
	return slices.Contains(readOnlyImageTypes, strings.ToLower(p.Fstype)) ||
		runtime.GOOS == "darwin" && strings.HasPrefix(p.Mountpoint, "/Volumes/")
}

// mountHolding is the mount point a folder is under, the longest one.
func mountHolding(mounts []disk.PartitionStat, folder string) (string, bool) {
	best, found := "", false
	if folder == "" {
		return best, false
	}
	for _, p := range mounts {
		base := p.Mountpoint
		if strings.HasSuffix(base, ":") { // Windows lists "C:", which is not its root
			base += string(os.PathSeparator)
		}
		if isPathWithin(base, folder) && (!found || len(p.Mountpoint) > len(best)) {
			best, found = p.Mountpoint, true
		}
	}
	return best, found
}

// lastWorktreeRoot is the root of the last worktree the server asked for: the
// Default working directory, which only the server knows.
var lastWorktreeRoot atomic.Pointer[string]

// workFolders are the folders whose volumes matter to the server: the root of the
// last worktree, the newest root one was removed under (which outlives a restart),
// and the folder commands run in.
func workFolders() []string {
	var folders []string
	if root := lastWorktreeRoot.Load(); root != nil {
		folders = append(folders, *root)
	}
	if roots := trashRootsWith(""); len(roots) > 0 {
		folders = append(folders, roots[len(roots)-1])
	}
	globalLoadReporter.mu.Lock()
	cfg := globalLoadReporter.cfg
	globalLoadReporter.mu.Unlock()
	if cfg != nil {
		folders = append(folders, cfg.WorkingDirectory)
	}
	return folders
}
