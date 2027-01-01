package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shirou/gopsutil/v4/disk"
)

// realWorktreeRootFreeMB is the seam's own reading, before init replaces it.
var realWorktreeRootFreeMB = worktreeRootFreeMB

// The suite creates hundreds of worktrees, and none of them may depend on how
// full the computer running it is. A test of the floor pins its own figure.
func init() {
	worktreeRootFreeMB = func(string) (int64, bool) { return 1 << 20, true }
}

// pinWorktreeRootFreeMB makes the disk reading answer (free, known) for one
// test and returns the roots it was asked about, so a test can prove a path
// never read the disk at all.
func pinWorktreeRootFreeMB(t *testing.T, free int64, known bool) *[]string {
	t.Helper()
	prev := worktreeRootFreeMB
	asked := new([]string)
	worktreeRootFreeMB = func(root string) (int64, bool) {
		*asked = append(*asked, root)
		return free, known
	}
	t.Cleanup(func() { worktreeRootFreeMB = prev })
	return asked
}

// captureLocalLog points agent.log at a file of this test and returns a reader
// of what has been written to it.
func captureLocalLog(t *testing.T) func() string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "logs", logFileName)
	rw, err := newRotatingWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	prev := teeFile.Swap(rw)
	t.Cleanup(func() {
		teeFile.Store(prev)
		_ = rw.f.Close()
	})
	return func() string {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
}

// ─── the ensure ──────────────────────────────────────────────────────────────

func TestEnsureRefusesANewWorktreeBelowTheDiskFloor(t *testing.T) {
	fx := newWorktreeFixture(t)
	asked := pinWorktreeRootFreeMB(t, 4000, true)

	req := fx.ensureReq("feature/full-disk")
	res, err := ensureWorktree(context.Background(), req)
	if rule := worktreePolicyRuleOf(err); rule != ruleDiskLow {
		t.Fatalf("rule = %q, want %q (err: %v)", rule, ruleDiskLow, err)
	}
	if res.Created || res.Registered {
		t.Fatalf("res = %+v, want nothing created", res)
	}
	if len(*asked) != 1 || (*asked)[0] != fx.Root {
		t.Fatalf("asked about %q, want the root %q once", *asked, fx.Root)
	}
	// The refusal travels to the server: it names the figures, never a path.
	assertNoLocalPaths(t, "the disk_low refusal", err.Error(), fx.Base, fx.Root, fx.MainRepo)
	assertNothingCreatedAt(t, fx, req.Path, req.Branch)
}

func TestEnsureCreatesAboveTheDiskFloor(t *testing.T) {
	for _, free := range []int64{worktreeCreateMinFreeMB, 6000} {
		fx := newWorktreeFixture(t)
		pinWorktreeRootFreeMB(t, free, true)
		res, err := ensureWorktree(context.Background(), fx.ensureReq("feature/room"))
		if err != nil {
			t.Fatalf("%d MB: ensure: %v", free, err)
		}
		if !res.Created || !res.Registered {
			t.Fatalf("%d MB: res = %+v, want the worktree created", free, res)
		}
	}
}

// Unknown never refuses. The reason the floor did not hold goes to the local
// log only, never into the ensure's notes.
func TestEnsureCreatesWhenTheFreeSpaceIsNotKnown(t *testing.T) {
	fx := newWorktreeFixture(t)
	pinWorktreeRootFreeMB(t, 0, false)
	readLog := captureLocalLog(t)

	res, err := ensureWorktree(context.Background(), fx.ensureReq("feature/unknown-disk"))
	if err != nil {
		t.Fatalf("ensure refused on an unknown reading: %v", err)
	}
	if !res.Created {
		t.Fatalf("res = %+v, want the worktree created", res)
	}
	if len(res.Notes) != 0 {
		t.Fatalf("notes = %q, want none about the disk", res.Notes)
	}
	if got := strings.Count(readLog(), "free space"); got != 1 {
		t.Fatalf("local log = %q, want exactly one line about the free space", readLog())
	}
}

// Only a creation is gated. On a nearly full disk an existing worktree is still
// reused, listed and removed, and none of those reads the disk.
func TestEnsureReusesListsAndRemovesAnExistingWorktreeBelowTheDiskFloor(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	req := fx.ensureReq("feature/existing")
	created, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}

	asked := pinWorktreeRootFreeMB(t, 1000, true)
	reused, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatalf("an existing worktree was refused below the disk floor: %v", err)
	}
	if reused.Created || !reused.Registered || reused.Head != created.Head {
		t.Fatalf("reused = %+v, want the existing worktree at %s", reused, created.Head)
	}
	listed, err := listWorktrees(ctx, worktreeListRequest{Root: fx.Root, MainRepos: []string{fx.MainRepo}})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(listed.Worktrees) != 1 {
		t.Fatalf("listed = %+v, want the one worktree", listed.Worktrees)
	}
	removed, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("remove: %v", err)
	}
	if !removed.Removed {
		t.Fatalf("removed = %+v, want the worktree removed on a nearly full disk", removed)
	}
	if len(*asked) != 0 {
		t.Fatalf("reuse, listing and removal read the free space of %q; only a creation may", *asked)
	}
}

// A registered worktree whose folder is gone is recreated, which is a creation.
// It is refused before the stale admin record is cleared.
func TestEnsureRefusesRecreatingBelowTheDiskFloorBeforeTheStaleRecordIsCleared(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	req := fx.ensureReq("feature/gone")
	created, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	adminBefore, err := findAdminDirForPath(fx.MainRepo, created.Path)
	if err != nil || adminBefore == "" {
		t.Fatalf("precondition: no admin record for %s (%v)", created.Path, err)
	}
	// Deleted by hand, NOT with `git worktree remove`, so the admin record
	// stays. The fixture's worktree holds no link.
	if err := os.RemoveAll(created.Path); err != nil {
		t.Fatal(err)
	}

	pinWorktreeRootFreeMB(t, 1000, true)
	_, err = ensureWorktree(ctx, req)
	if rule := worktreePolicyRuleOf(err); rule != ruleDiskLow {
		t.Fatalf("rule = %q, want %q (err: %v)", rule, ruleDiskLow, err)
	}
	if _, serr := os.Lstat(created.Path); !os.IsNotExist(serr) {
		t.Fatalf("the worktree folder is back below the disk floor (%v)", serr)
	}
	if adminAfter, err := findAdminDirForPath(fx.MainRepo, created.Path); err != nil || adminAfter != adminBefore {
		t.Fatalf("the stale admin record was touched: %q before, %q after (%v)", adminBefore, adminAfter, err)
	}
}

func TestEnsureCompanionBelowTheDiskFloorReportsTheRuleAsItsReason(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	req := fx.ensureReq("feature/with-companion")
	if _, err := ensureWorktree(ctx, req); err != nil {
		t.Fatalf("ensure: %v", err)
	}

	pinWorktreeRootFreeMB(t, 1000, true)
	// Another feature's folder, so a refusal that came after the folder was
	// made would leave it behind.
	companionPath := filepath.Join("aixwt", "another-feature-0123456789ab", "lib"+wtTestRepoDiscriminator)
	req.Companions = []worktreeCompanionSpec{{
		MainRepo: fx.MainRepo, Path: companionPath, DefaultBranch: fx.Default, Remote: "origin",
	}}
	res, err := ensureWorktree(ctx, req)
	if err != nil {
		t.Fatalf("the ensure of an existing worktree failed on its companion: %v", err)
	}
	if len(res.Companions) != 1 {
		t.Fatalf("companions = %+v, want one", res.Companions)
	}
	got := res.Companions[0]
	if got.Reason != "disk_low" || got.Created || got.Error == "" {
		t.Fatalf("companion = %+v, want refused with reason disk_low", got)
	}
	assertNoLocalPaths(t, "the companion's refusal", got.Error, fx.Base, fx.Root, fx.MainRepo)
	assertNothingCreatedAt(t, fx, companionPath, "")
}

// The fetch of a creation writes objects and FETCH_HEAD into the main checkout,
// often on the same disk, so a refusal comes before it. A reuse still fetches.
func TestTheDiskFloorRefusesACreationBeforeItsFetch(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	fetched := func(repo string) bool {
		_, err := os.Lstat(filepath.Join(repo, ".git", "FETCH_HEAD"))
		return err == nil
	}
	req := fx.fetchingReq("feature/fetching")

	pinWorktreeRootFreeMB(t, 1000, true)
	if _, err := ensureWorktree(ctx, req); worktreePolicyRuleOf(err) != ruleDiskLow {
		t.Fatalf("err = %v, want disk_low", err)
	}
	if fetched(fx.MainRepo) {
		t.Fatal("the main checkout was fetched below the disk floor")
	}

	pinWorktreeRootFreeMB(t, 6000, true)
	if _, err := ensureWorktree(ctx, req); err != nil {
		t.Fatalf("ensure: %v", err)
	}

	// A companion is fetched in its own main checkout.
	lib := filepath.Join(fx.Root, "lib")
	wtMustGit(t, fx.Root, "clone", fx.Remote, lib)
	req.Companions = []worktreeCompanionSpec{{
		MainRepo: lib, Path: filepath.Join(filepath.Dir(req.Path), "lib"+wtTestRepoDiscriminator),
		DefaultBranch: fx.Default, Remote: "origin",
	}}
	for _, step := range []struct {
		free        int64
		wantFetched bool
	}{{1000, false}, {6000, true}, {1000, true}} {
		_ = os.Remove(filepath.Join(lib, ".git", "FETCH_HEAD"))
		pinWorktreeRootFreeMB(t, step.free, true)
		res, err := ensureWorktree(ctx, req)
		if err != nil || len(res.Companions) != 1 {
			t.Fatalf("%d MB: res = %+v, err = %v", step.free, res, err)
		}
		if !res.Fetched {
			t.Fatalf("%d MB: the reused worktree's repository was not fetched", step.free)
		}
		if got := fetched(lib); got != step.wantFetched {
			t.Fatalf("%d MB: companion fetched = %v, want %v (%+v)", step.free, got, step.wantFetched, res.Companions[0])
		}
	}
}

// ─── the reading ─────────────────────────────────────────────────────────────

func TestReadFreeMB(t *testing.T) {
	const mib = 1 << 20
	answers := func(u *disk.UsageStat, err error) func(string) (*disk.UsageStat, error) {
		return func(string) (*disk.UsageStat, error) { return u, err }
	}
	for _, tc := range []struct {
		name  string
		usage func(string) (*disk.UsageStat, error)
		free  int64
		known bool
	}{
		{"whole MiB, rounded down", answers(&disk.UsageStat{Total: 9000 * mib, Free: 5120*mib - 1}, nil), 5119, true},
		{"a full volume is known", answers(&disk.UsageStat{Total: 9000 * mib, Free: 0}, nil), 0, true},
		{"an error", answers(nil, errors.New("no such volume")), 0, false},
		{"a figure beside an error", answers(&disk.UsageStat{Total: mib}, errors.New("partial")), 0, false},
		{"no answer and no error", answers(nil, nil), 0, false},
		{"a volume with no total", answers(&disk.UsageStat{}, nil), 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			free, known := readFreeMB("root", tc.usage, time.Minute)
			if free != tc.free || known != tc.known {
				t.Fatalf("readFreeMB = %d, %v; want %d, %v", free, known, tc.free, tc.known)
			}
		})
	}

	t.Run("a reading that never returns", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		hangs := func(string) (*disk.UsageStat, error) {
			<-release
			return &disk.UsageStat{Total: mib}, nil
		}
		if free, known := readFreeMB("root", hangs, 20*time.Millisecond); known {
			t.Fatalf("readFreeMB = %d, known; want not known once the limit passes", free)
		}
	})
}

// The seam as production has it reads the volume that holds the root, and says
// not known for one that does not exist.
func TestWorktreeRootFreeMBReadsTheVolume(t *testing.T) {
	root := t.TempDir()
	want, err := disk.Usage(root)
	if err != nil {
		t.Skipf("this computer cannot read %s: %v", root, err)
	}
	got, known := realWorktreeRootFreeMB(root)
	if !known {
		t.Fatal("the free space of an existing directory is not known")
	}
	if got < 0 || got > int64(want.Total>>20) {
		t.Fatalf("free = %d MB on a volume of %d MB", got, want.Total>>20)
	}
	if free, known := realWorktreeRootFreeMB(filepath.Join(root, "missing")); known {
		t.Fatalf("a missing root reads as %d MB free, want not known", free)
	}
}

// ─── contract pins ───────────────────────────────────────────────────────────

// The literals ARE the assertion. 5120 is shared-constants
// DISK_WATERMARK_DEFAULTS.noNewRunsBelowMB. terminal-service reads the rule
// word from the parentheses of the refusal's text, and `diskFloor` is
// DEVICE_WORKTREE_FEATURES.DISK_FLOOR, read as a literal true.
func TestWorktreeDiskFloorContract(t *testing.T) {
	if worktreeCreateMinFreeMB != 5120 {
		t.Fatalf("worktreeCreateMinFreeMB = %d, want 5120", worktreeCreateMinFreeMB)
	}
	pinWorktreeRootFreeMB(t, 4000, true)
	err := checkWorktreeCreateDiskFloor("root")
	if err == nil || err.Error() != "path policy refused (disk_low): 4000 MB free; creating a worktree needs at least 5120 MB" {
		t.Fatalf("refusal = %v", err)
	}
	block := worktreeBlockOf(t, newMachineCapabilities())
	if flag, present := block["diskFloor"]; !present || flag != true {
		t.Fatalf("worktree block = %v, want diskFloor: true", block)
	}
}
