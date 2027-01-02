//go:build linux || darwin

package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

// The rename to trash and the reaper on Linux and macOS (worktree_trash.go,
// worktree_trash_other.go): a rename succeeds while a process is inside the
// folder, so the busy check's process scan runs before it, and the reaper scans
// again before each delete.

func TestIsRenameBusyErrorReadsEBUSY(t *testing.T) {
	if !isRenameBusyError(&os.LinkError{Op: "rename", Old: "/a", New: "/b", Err: syscall.EBUSY}) {
		t.Error("isRenameBusyError(EBUSY) = false, want true")
	}
	for _, errno := range []syscall.Errno{syscall.ENOENT, syscall.EXDEV, syscall.ENOTEMPTY, syscall.EACCES} {
		if isRenameBusyError(&os.LinkError{Op: "rename", Old: "/a", New: "/b", Err: errno}) {
			t.Errorf("isRenameBusyError(%v) = true, want false", errno)
		}
	}
}

// A rename refused with EBUSY every time: busy `rename_denied` after three
// tries, nothing changed.
func TestRemoveWorktreeAnswersEBUSYAsRenameDenied(t *testing.T) {
	fx, created := busyFixture(t, "feature/ebusy")
	pauses := stubTrashRenamePause(t)
	tries := 0
	stubTrashRename(t, func(from, to string) error {
		tries++
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: syscall.EBUSY}
	})
	res, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoveBusy(t, res, worktreeBusyRenameDenied)
	if tries != trashRenameTries || *pauses != trashRenameTries-1 {
		t.Fatalf("%d tries and %d pauses, want %d tries", tries, *pauses, trashRenameTries)
	}
	assertStillRegistered(t, fx, created.Path)
	if _, serr := os.Lstat(trashDirOf(fx.Root)); !errors.Is(serr, fs.ErrNotExist) {
		t.Fatalf("a refused rename left its trash folder: %v", serr)
	}
}

// A worktree whose `.git` is a symlink to a file holding its `gitdir:` (git
// follows one, and so does the removal's registration proof): the removal
// unlinks the link itself before the record goes, never the file it points
// at, and the entry is then the reaper's to delete. (Windows grants no file
// symlink without a privilege; there TestPointerSweepUnlinksALinkAtGit covers
// a junction at `.git`.)
func TestRemoveWorktreeUnlinksAGitPointerThatIsASymlink(t *testing.T) {
	fx, created := busyFixture(t, "feature/symlinked-pointer")
	ptr := filepath.Join(created.Path, ".git")
	raw, err := os.ReadFile(ptr)
	if err != nil {
		t.Fatal(err)
	}
	elsewhere := filepath.Join(fx.Base, "pointer-file")
	if err := os.WriteFile(elsewhere, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(ptr); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, ptr); err != nil {
		t.Fatal(err)
	}
	if _, err := wtAdminDir(context.Background(), fx.MainRepo, created.Path); err != nil {
		t.Fatalf("premise: the registration proof should accept a symlinked pointer: %v", err)
	}
	var entry string
	onTrashRename(t, func(e string) { entry = e })
	pointerGoneFirst := false
	prevHook := worktreeRemoveBeforeRecordRemoval
	worktreeRemoveBeforeRecordRemoval = func(string) {
		_, err := os.Lstat(filepath.Join(entry, ".git"))
		pointerGoneFirst = errors.Is(err, fs.ErrNotExist)
	}
	t.Cleanup(func() { worktreeRemoveBeforeRecordRemoval = prevHook })

	res, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertRemoved(t, res, created.Path)
	if !res.AdminDirRemoved || res.TrashPointerLeft || !pointerGoneFirst {
		t.Fatalf("res = %+v, pointer gone before the record: %v; want the link unlinked first", res, pointerGoneFirst)
	}
	if _, err := os.Stat(elsewhere); err != nil {
		t.Fatalf("the file the link pointed at was removed: %v", err)
	}
	if stats := reapWorktreeTrash(fx.Root); stats.Reaped != 1 {
		t.Fatalf("reap = %+v, want the entry reaped", stats)
	}
}

// A real `sleep 30` whose current directory is in a trash entry the app
// crashed in the middle of (renamed, pointer still there): the reap unlinks
// the pointer and leaves the entry; once the child has exited, the next reap
// deletes it.
func TestReapSkipsAnEntryAProcessIsInsideUntilItExits(t *testing.T) {
	fx, _ := busyFixture(t, "feature/sleep-in-trash")
	entry := handRenameIntoTrash(t, fx, fx.wtPath("demo"))
	child := startChildIn(t, exec.Command("sleep", "30"), entry)

	stats := reapWorktreeTrash(fx.Root)
	if stats.Reaped != 0 || stats.Skipped != 1 || stats.PointersLeft != 0 {
		t.Fatalf("reap = %+v, want the entry skipped and its pointer unlinked", stats)
	}
	if _, err := os.Lstat(filepath.Join(entry, ".git")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the skipped entry kept its git pointer: %v", err)
	}
	if _, err := os.Stat(filepath.Join(entry, "README.md")); err != nil {
		t.Fatalf("the reap deleted from an entry a process is inside: %v", err)
	}

	_ = child.Process.Kill()
	_ = child.Wait()
	stats = reapWorktreeTrash(fx.Root)
	if stats.Reaped != 1 {
		t.Fatalf("reap after the child exited = %+v, want the entry reaped", stats)
	}
	if _, err := os.Lstat(entry); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the entry survived once nothing was inside it: %v", err)
	}
}

// The root reaches its trash through a symlink (a home folder on another
// volume; on macOS, /var is /private/var). A process reports its current
// directory resolved, so the reap scans each entry in both forms: a real
// `sleep 30` inside the entry still keeps it, and once it exits the entry
// goes.
func TestReapSkipsAnEntryAProcessIsInsideThroughALinkedRoot(t *testing.T) {
	base := tempRootDir(t)
	realRoot := filepath.Join(base, "real-root")
	linkedRoot := filepath.Join(base, "linked-root")
	name := "aabbccddeeff-7b3c91-link00003"
	wtWrite(t, filepath.Join(trashDirOf(realRoot), name, "a.txt"), "x\n")
	if err := os.Symlink(realRoot, linkedRoot); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(linkedRoot) })
	entry := filepath.Join(trashDirOf(linkedRoot), name)
	child := startChildIn(t, exec.Command("sleep", "30"), entry)

	stats := reapWorktreeTrash(linkedRoot)
	if stats.Reaped != 0 || stats.Skipped != 1 {
		t.Fatalf("reap = %+v, want the entry a process is inside skipped", stats)
	}
	if _, err := os.Stat(filepath.Join(trashDirOf(realRoot), name, "a.txt")); err != nil {
		t.Fatalf("the reap deleted from an entry a process is inside: %v", err)
	}

	_ = child.Process.Kill()
	_ = child.Wait()
	if stats := reapWorktreeTrash(linkedRoot); stats.Reaped != 1 {
		t.Fatalf("reap after the child exited = %+v, want the entry reaped", stats)
	}
}

// removeOneWithin never changes the mode of what a link points at. os.Chmod follows
// a symlink on Linux and macOS (Go has no lchmod), so the read-only retry,
// which only Windows needs, would make the TARGET of a link it cannot unlink
// 0666: here a sibling checkout, reached from a read-only folder inside a
// trash entry (an in-repo module cache or a vendored tree is 0555).
func TestRemoveOneNeverChangesTheModeOfWhatALinkPointsAt(t *testing.T) {
	root := tempRootDir(t)
	target := filepath.Join(root, "sibling-checkout")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o755); err != nil {
		t.Fatal(err)
	}
	readOnly := filepath.Join(trashDirOf(root), "aabbccddeeff-7b3c91-chmod0001", "vendor")
	if err := os.MkdirAll(readOnly, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(readOnly, "pkg")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(readOnly, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(readOnly, 0o755) })

	_ = removeOneWithin(readOnly, link) // refused unless the test runs as root; either way:
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o755 {
		t.Fatalf("the link's target is now %o, want 0755 untouched", got)
	}
	if _, err := os.Stat(filepath.Join(root, "sibling-checkout")); err != nil {
		t.Fatalf("the link's target is gone: %v", err)
	}
}

// A trash entry holding a folder its owner cannot write (an in-repo Go module
// cache is 0555, its files 0444): on Linux and macOS no child of such a folder
// can be unlinked until the folder can be written, so the reap makes it
// owner-writable, through no link, and deletes the entry. A link inside it is
// unlinked, and what it points at keeps its mode. (A test run as root passes
// either way: root ignores the folder's mode.)
func TestReapDeletesAnEntryHoldingAReadOnlyFolder(t *testing.T) {
	root := tempRootDir(t)
	target := filepath.Join(root, "sibling-checkout")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o755); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(trashDirOf(root), "aabbccddeeff-7b3c91-ronly0001")
	cache := filepath.Join(entry, "gomodcache")
	module := filepath.Join(cache, "example.com", "mod@v1.0.0")
	wtWrite(t, filepath.Join(module, "go.mod"), "module example.com/mod\n")
	if err := os.Symlink(target, filepath.Join(module, "pkg")); err != nil {
		t.Fatal(err)
	}
	for _, f := range []struct {
		path string
		mode os.FileMode
	}{{filepath.Join(module, "go.mod"), 0o444}, {module, 0o555}, {filepath.Dir(module), 0o555}, {cache, 0o555}} {
		if err := os.Chmod(f.path, f.mode); err != nil {
			t.Fatal(err)
		}
	}
	// If the reap leaves it, tempRootDir's cleanup must still be able to remove it.
	t.Cleanup(func() {
		for _, d := range []string{cache, filepath.Dir(module), module} {
			_ = os.Chmod(d, 0o755)
		}
	})

	stats := reapWorktreeTrash(root)
	if stats.Reaped != 1 || stats.Failed != 0 {
		t.Fatalf("reap = %+v, want the entry with a read-only folder reaped", stats)
	}
	if _, err := os.Lstat(entry); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the entry survived the reap: %v", err)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatalf("the link's target is gone: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o755 {
		t.Fatalf("the link's target is now %o, want 0755 untouched", got)
	}
}
