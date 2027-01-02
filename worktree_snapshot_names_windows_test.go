// Saving files whose names Windows reserves (worktree_snapshot_names.go).
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// holdUnreadable opens the file at path until the test ends, and nobody else can read it.
func holdUnreadable(t *testing.T, path string) {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = windows.CloseHandle(h) })
}

// writeReserved writes a file under its literal name, as Git Bash does.
func writeReserved(t *testing.T, root, rel, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, filepath.Dir(rel)), 0o755); err != nil {
		t.Fatal(err)
	}
	parent, name, err := openStrictParent(root, rel)
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	if err := parent.replaceFile(name, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotSavesAFileWhoseNameWindowsReserves(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/reserved", nil, nil)
	saved := map[string]string{"README.md": "edited\n"}
	wtWrite(t, filepath.Join(path, "README.md"), "edited\n")
	// The first name for what is in nul is taken.
	wtWrite(t, filepath.Join(path, "aix-unsafe-name.nul.saved"), "mine\n")
	saved["aix-unsafe-name.nul.saved"] = "mine\n"
	for rel, as := range map[string]string{
		"nul":         "aix-unsafe-name.nul.2.saved",
		"out/nul":     "out/aix-unsafe-name.nul.saved",
		"out/aux.txt": "out/aix-unsafe-name.aux.txt.saved",
		"dot.":        "aix-unsafe-name.dot..saved",
		"space ":      "aix-unsafe-name.space .saved",
	} {
		body := "what " + rel + " held\r\n"
		writeReserved(t, path, rel, body)
		saved[as] = body
	}
	writeReserved(t, path, "out/con", "")
	saved["out/aix-unsafe-name.con.saved"] = ""

	res := mustRemove(t, fx.snapshotReq())
	assertSnapshotted(t, fx, res, path)
	var size int64
	var names []string
	for name, body := range saved {
		got, err := wtGitReadRaw(context.Background(), fx.MainRepo, "cat-file", "blob", res.SnapshotCommit+":"+name)
		if err != nil || got != body {
			t.Errorf("%s in the snapshot = %q (%v), want %q", name, got, err, body)
		}
		size += int64(len(body))
		names = append(names, name)
	}
	slices.Sort(names)
	if got := slices.Sorted(slices.Values(res.SnapshotPaths)); !slices.Equal(got, names) {
		t.Errorf("paths = %q, want %q", got, names)
	}
	if res.SnapshotBytes == nil || *res.SnapshotBytes != size {
		t.Errorf("bytes = %v, want %d", *res.SnapshotBytes, size)
	}
	reapWorktreeTrash(fx.Root)
	if left := trashEntryNames(t, fx.Root); len(left) != 0 {
		t.Errorf("the trash still holds %v", left)
	}
}

// Not every install of git has its cache of file names on.
func TestSnapshotSavesAReservedNameWithoutGitsFileCache(t *testing.T) {
	fx, path := snapshotFixture(t, "feature/reserved", nil, map[string]string{"core.fscache": "false"})
	writeReserved(t, path, "nul", "what nul held\n")
	wtWrite(t, filepath.Join(path, "note.txt"), "beside it\n")
	res := mustRemove(t, fx.snapshotReq())
	assertSnapshotted(t, fx, res, path)
	if got := slices.Sorted(slices.Values(res.SnapshotPaths)); !slices.Equal(got, []string{"aix-unsafe-name.nul.saved", "note.txt"}) {
		t.Errorf("paths = %q", got)
	}
}

// A write to such a file counts as one wherever it lands.
func TestSnapshotIsBusyWhenAFileWithAReservedNameChanges(t *testing.T) {
	for _, body := range []string{"more than before\n", "Before\n", ""} {
		t.Run(fmt.Sprintf("%q", body), func(t *testing.T) {
			fx, path := snapshotFixture(t, "feature/reserved", nil, nil)
			writeReserved(t, path, "nul", "before\n")
			t.Run("after the add", func(t *testing.T) {
				onSnapshotAdd(t, func(worktree string) { writeReserved(t, worktree, "nul", body) })
				res := mustRemove(t, fx.snapshotReq())
				assertRemoveBusy(t, res, worktreeBusyChanging)
				assertNotSnapshotted(t, fx, res, path)
			})
			writeReserved(t, path, "nul", "before\n")
			t.Run("after the move", func(t *testing.T) {
				onTrashRename(t, func(entry string) { writeReserved(t, entry, "nul", body) })
				res := mustRemove(t, fx.snapshotReq())
				assertRemoveBusy(t, res, worktreeBusyChanging)
				assertNotSnapshotted(t, fx, res, path)
			})
		})
	}
}

// What a removal that was cut off noted covers such a file too.
func TestARemovalThatWasCutOffKnowsAReservedName(t *testing.T) {
	for name, late := range map[string]bool{"unchanged": false, "written to": true} {
		t.Run(name, func(t *testing.T) {
			isolateTrashRoots(t)
			isolateTrashRecords(t)
			fx, path := snapshotFixture(t, "feature/reserved", nil, nil)
			writeReserved(t, path, "nul", "before\n")
			entry, _ := cutOffRemoval(t, fx, path, fx.snapshotReq())
			want := []string(nil)
			if late {
				writeReserved(t, entry, "nul", "after\n")
				want = []string{filepath.Base(entry) + trashHeldSuffix}
			}
			reapWorktreeTrash(fx.Root)
			if left := trashEntryNames(t, fx.Root); !slices.Equal(left, want) {
				t.Errorf("the trash holds %v, want %v", left, want)
			}
		})
	}
}

// What cannot be saved this way keeps the folder, and the answer says what to do.
func TestSnapshotFailsOnAReservedNameItCannotSave(t *testing.T) {
	check := func(t *testing.T, fx wtFixture, path, name string) {
		t.Helper()
		res := mustRemove(t, fx.snapshotReq())
		assertSnapshotKept(t, fx, res, path, keptCodeSnapshotFailed)
		if want := "'" + name + "' is a name Windows reserves. Delete or rename it"; !strings.Contains(res.Detail, want) {
			t.Errorf("detail = %q, want it to say %q", res.Detail, want)
		}
	}
	t.Run("more than twenty", func(t *testing.T) {
		fx, path := snapshotFixture(t, "feature/reserved", nil, nil)
		for i := range maxSavedUnderOtherNames + 1 {
			writeReserved(t, path, fmt.Sprintf("out%02d/nul", i), "x\n")
		}
		check(t, fx, path, "out00/nul")
	})
	t.Run("too large", func(t *testing.T) {
		fx, path := snapshotFixture(t, "feature/reserved", nil, nil)
		prev := maxSnapshotBytes
		maxSnapshotBytes = 1000
		t.Cleanup(func() { maxSnapshotBytes = prev })
		writeReserved(t, path, "dot.", strings.Repeat("x", 1001))
		check(t, fx, path, "dot.")
	})
	// A file of an ordinary name that git could not read is not saved under another one.
	t.Run("beside a file that is held open", func(t *testing.T) {
		fx, path := snapshotFixture(t, "feature/reserved", nil, nil)
		writeReserved(t, path, "nul", "x\n")
		wtWrite(t, filepath.Join(path, "held.txt"), "x\n")
		holdUnreadable(t, filepath.Join(path, "held.txt"))
		res := mustRemove(t, fx.snapshotReq())
		assertSnapshotKept(t, fx, res, path, keptCodeSnapshotFailed)
		if !strings.Contains(res.Detail, "held.txt") || strings.Contains(res.Detail, "reserves") {
			t.Errorf("detail = %q, want it to name held.txt", res.Detail)
		}
	})
}

// Under another name a restore would bring it back where git does not ignore it.
func TestADeclaredFileWithAReservedNameKeepsTheFolder(t *testing.T) {
	const rules = "*.env*\nnul\n"
	fx := includeFixture(t, rules, rules, map[string]string{worktreeIncludeFile: rules})
	created := mustEnsure(t, includeReq(fx, "feature/reserved-declared"))
	req := fx.snapshotReq()
	req.UseWorktreeInclude = true
	for _, name := range []string{"aux.env", "nul", "dot.env."} {
		writeReserved(t, created.Path, name, "SECRET=1\n")
		res := mustRemove(t, req)
		assertKept(t, res, keptReasonUncommittedWork, keptCodeSnapshotFailed, created.Path)
		if !strings.Contains(res.Detail, "'"+name+"' is a name Windows reserves") {
			t.Errorf("%s: detail = %s", name, res.Detail)
		}
		folder, err := openStrictBase(created.Path)
		mustDo(t, err)
		mustDo(t, folder.remove(name))
		folder.Close()
	}
	assertRemoved(t, mustRemove(t, req), created.Path)
}
