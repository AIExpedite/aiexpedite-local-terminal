// Which volumes the report holds when there are more than fit
// (load_report_volume_order.go).
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/shirou/gopsutil/v4/disk"
)

func mounted(mount, fstype string, opts ...string) disk.PartitionStat {
	return disk.PartitionStat{Mountpoint: mount, Device: "dev:" + mount, Fstype: fstype, Opts: opts}
}

// snaps are the mounted images of an Ubuntu computer.
func snaps(n int) []disk.PartitionStat {
	parts := make([]disk.PartitionStat, n)
	for i := range parts {
		parts[i] = mounted(fmt.Sprintf("/snap/app%02d/1", i), "squashfs", "ro", "nodev")
	}
	return parts
}

// reported is the extension of a computer with these volumes.
func reported(t *testing.T, parts []disk.PartitionStat, folders ...string) loadReportExt {
	t.Helper()
	s := newTestVolumeSampler(func() ([]disk.PartitionStat, error) { return parts, nil }, fixedUsage)
	s.folders = func() []string { return folders }
	return readExt(t, buildLoadReportExt(s.sample(time.Unix(1790000000, 0)), nil, nil))
}

func TestTheReportHoldsTheVolumesThatCanBeWrittenTo(t *testing.T) {
	parts := append([]disk.PartitionStat{mounted("/", "ext4", "rw")}, snaps(17)...)
	parts = append(parts, mounted("/boot/efi", "vfat", "rw"), mounted("/data", "ext4", "rw"))

	ext := reported(t, parts)
	got := mountsOf(ext.Volumes)
	want := []string{"/", "/boot/efi", "/data", "/snap/app00/1", "/snap/app01/1"}
	if len(got) != 16 || ext.VolumesOmitted != 4 || !slices.Equal(got[:5], want) {
		t.Errorf("volumes = %v and %d omitted, want 16 that begin with %v, and 4", got, ext.VolumesOmitted, want)
	}
}

// Twenty volumes that can all be written to: only the folder tells them apart.
func TestTheVolumeOfTheWorkingDirectoryIsAlwaysReported(t *testing.T) {
	var parts []disk.PartitionStat
	for i := range 19 {
		parts = append(parts, mounted(fmt.Sprintf("/mnt/disk%02d", i), "ext4", "rw"))
	}
	parts = append(parts, mounted("/data", "ext4", "rw"))
	ext := reported(t, parts, "", "/elsewhere/x", "/database/x", "/data/work")
	got := mountsOf(ext.Volumes)
	if len(got) != 16 || ext.VolumesOmitted != 4 || got[0] != "/data" || got[1] != "/mnt/disk00" || got[15] != "/mnt/disk14" {
		t.Errorf("volumes = %v and %d omitted, want /data and then the first 15 others, and 4", got, ext.VolumesOmitted)
	}
}

func TestOrderVolumes(t *testing.T) {
	cases := []struct {
		name    string
		parts   []disk.PartitionStat
		folders []string
		want    []string
	}{
		{"images after other read-only volumes",
			[]disk.PartitionStat{mounted("/cd", "iso9660", "ro"), mounted("/archive", "ext4", "ro"), mounted("/", "ext4", "rw"), mounted("/home", "ext4", "rw")},
			nil, []string{"/", "/home", "/archive", "/cd"}},
		// An image type that is mounted for writing (a UDF stick) is a volume like any other.
		{"an image type that can be written to",
			[]disk.PartitionStat{mounted("/old", "ext4", "ro"), mounted("/stick", "udf", "rw")},
			nil, []string{"/stick", "/old"}},
		{"the longest mount point holds the folder",
			[]disk.PartitionStat{mounted("/", "ext4", "rw"), mounted("/a", "ext4", "rw"), mounted("/a/b", "ext4", "ro"), mounted("/a/bc", "ext4", "rw")},
			[]string{"/a/b/c"}, []string{"/a/b", "/", "/a", "/a/bc"}},
		{"nothing to choose", []disk.PartitionStat{mounted("/b", "ext4"), mounted("/a", "ext4")}, []string{"relative"}, []string{"/b", "/a"}},
	}
	if runtime.GOOS == "windows" {
		cases = append(cases, struct {
			name    string
			parts   []disk.PartitionStat
			folders []string
			want    []string
		}{"a Windows drive",
			[]disk.PartitionStat{mounted("C:", "NTFS", "rw"), mounted("D:", "CDFS", "ro"), mounted("E:", "NTFS", "rw")},
			[]string{`e:\work`}, []string{"E:", "C:", "D:"}})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := slices.Clone(c.parts)
			ordered := orderVolumes(c.parts, c.folders)
			var got []string
			for _, p := range ordered {
				got = append(got, p.Mountpoint)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("order = %v, want %v", got, c.want)
			}
			if !reflect.DeepEqual(c.parts, before) {
				t.Error("the list in use was changed")
			}
		})
	}
}

// The root of the last worktree the server asked for, the newest root one was
// removed under, and the folder of commands.
func TestWorkFolders(t *testing.T) {
	isolateTrashRoots(t)
	prevRoot := lastWorktreeRoot.Load()
	globalLoadReporter.mu.Lock()
	prevCfg := globalLoadReporter.cfg
	globalLoadReporter.cfg = nil
	globalLoadReporter.mu.Unlock()
	t.Cleanup(func() {
		lastWorktreeRoot.Store(prevRoot)
		globalLoadReporter.mu.Lock()
		globalLoadReporter.cfg = prevCfg
		globalLoadReporter.mu.Unlock()
	})
	lastWorktreeRoot.Store(nil)
	if got := workFolders(); len(got) != 0 {
		t.Fatalf("folders = %v before anything is known, want none", got)
	}

	older, newer := tempRootDir(t), tempRootDir(t)
	rememberTrashRoot(older)
	rememberTrashRoot(newer)
	home := tempRootDir(t)
	globalLoadReporter.mu.Lock()
	globalLoadReporter.cfg = &Config{WorkingDirectory: home}
	globalLoadReporter.mu.Unlock()
	if got, want := workFolders(), []string{newer, home}; !slices.Equal(got, want) {
		t.Errorf("folders = %v, want %v", got, want)
	}

	// An ensure says where the worktrees are, whatever becomes of it.
	root := tempRootDir(t)
	if err := os.MkdirAll(filepath.Join(root, "aixwt"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := ensureWorktree(t.Context(), worktreeEnsureRequest{Root: root, Path: "aixwt/" + wtTestFeatureFolder + "/" + wtTestRepoFolder, MainRepo: filepath.Join(root, "gone"), Branch: "b"})
	if err == nil {
		t.Fatal("premise: an ensure without a repository was not refused")
	}
	if got := workFolders(); len(got) != 3 || got[0] != root {
		t.Errorf("folders = %v, want %s first", got, root)
	}
}
