//go:build windows

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// The rename to trash on Windows (worktree_trash_windows.go): Windows refuses
// to rename a folder something holds, so the rename is its busy probe. Real
// handles here, not a seam: a file of the worktree held open, and a process
// whose current directory is inside it.

func TestIsRenameBusyErrorReadsWhatHoldsAFolder(t *testing.T) {
	for _, errno := range []windows.Errno{windows.ERROR_ACCESS_DENIED, windows.ERROR_SHARING_VIOLATION, windows.ERROR_LOCK_VIOLATION} {
		if !isRenameBusyError(&os.LinkError{Op: "rename", Old: `C:\a`, New: `C:\b`, Err: errno}) {
			t.Errorf("isRenameBusyError(%v) = false, want true", errno)
		}
	}
	for _, errno := range []windows.Errno{windows.ERROR_FILE_NOT_FOUND, windows.ERROR_PATH_NOT_FOUND, windows.ERROR_NOT_SAME_DEVICE} {
		if isRenameBusyError(&os.LinkError{Op: "rename", Old: `C:\a`, New: `C:\b`, Err: errno}) {
			t.Errorf("isRenameBusyError(%v) = true, want false", errno)
		}
	}
}

// assertRenameDeniedAndIntact checks a busy `rename_denied` answer after every
// try, a worktree that is still a working, registered worktree, and no trash
// entry or trash folder left by the attempt.
func assertRenameDeniedAndIntact(t *testing.T, fx wtFixture, path string, res worktreeRemoveResult, pauses int) {
	t.Helper()
	assertRemoveBusy(t, res, worktreeBusyRenameDenied)
	if pauses != trashRenameTries-1 {
		t.Fatalf("the rename paused %d time(s) between tries, want %d (%d tries)", pauses, trashRenameTries-1, trashRenameTries)
	}
	assertStillRegistered(t, fx, path)
	if names := trashEntryNames(t, fx.Root); len(names) != 0 {
		t.Fatalf("the trash holds %v after a refused rename", names)
	}
	if _, err := os.Lstat(trashDirOf(fx.Root)); !os.IsNotExist(err) {
		t.Fatalf("a refused rename left its trash folder: %v", err)
	}
}

// A file held open inside the worktree: the rename is refused three times,
// the answer is busy `rename_denied`, and the tree is intact. Once the file is
// closed, the next removal goes through.
func TestRemoveWorktreeAnswersAFileHeldOpenAsRenameDenied(t *testing.T) {
	fx, created := busyFixture(t, "feature/held-open")
	pauses := stubTrashRenamePause(t)
	f, err := os.Open(filepath.Join(created.Path, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = f.Close()
		}
	})

	res, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	_ = f.Close()
	closed = true
	assertRenameDeniedAndIntact(t, fx, created.Path, res, *pauses)

	res, err = removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree after the file was closed: %v", err)
	}
	assertRemoved(t, res, created.Path)
}

// A process whose current directory is inside the worktree (a person's own
// terminal) holds it the same way, with no process scan: the rename is the
// probe. The child is this test binary, sleeping.
func TestRemoveWorktreeAnswersAProcessInsideAsRenameDenied(t *testing.T) {
	fx, created := busyFixture(t, "feature/terminal-inside")
	pauses := stubTrashRenamePause(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(self)
	child.Env = append(os.Environ(), mockCLIEnvVar+"=stdin-deaf-hang")
	child.Dir = created.Path
	if err := child.Start(); err != nil {
		t.Fatalf("start the child: %v", err)
	}
	ended := false
	end := func() {
		if !ended {
			ended = true
			_ = child.Process.Kill()
			_ = child.Wait()
		}
	}
	t.Cleanup(end)

	res, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	end()
	assertRenameDeniedAndIntact(t, fx, created.Path, res, *pauses)
}

// An entry with names that Windows keeps for itself, or reads another way, used to stay in
// the trash of every version before this delete: one pass takes the whole of it.
func TestReapDeletesAnEntryWithNamesWindowsReserves(t *testing.T) {
	root := tempRootDir(t)
	entry := filepath.Join(trashDirOf(root), "aabbccddeeff-7b3c91-nul000001")
	wtWrite(t, filepath.Join(entry, "node_modules", "pkg", "index.js"), "x")
	mustDo(t, os.MkdirAll(filepath.Join(entry, "dist"), 0o755))
	for _, folder := range []string{"aux", "dist.", "con "} {
		mustDo(t, os.Mkdir(`\\?\`+filepath.Join(entry, "node_modules")+`\`+folder, 0o755))
		mustDo(t, os.WriteFile(`\\?\`+filepath.Join(entry, "node_modules")+`\`+folder+`\nul`, []byte("x"), 0o644))
	}
	for _, name := range []string{`nul`, `dist\nul`, `dist\x.`, `dist\y `, `dist\aux.txt`} {
		mustDo(t, os.WriteFile(`\\?\`+entry+`\`+name, []byte("x"), 0o644))
	}
	stats := reapWorktreeTrash(root)
	if stats.Reaped != 1 || stats.Failed != 0 || stats.Deleted.Files != 9 {
		t.Fatalf("reap = %+v, want the entry and its 9 files gone", stats)
	}
	if _, err := os.Lstat(trashDirOf(root)); !os.IsNotExist(err) {
		t.Fatalf("the trash is still there: %v", err)
	}
}
