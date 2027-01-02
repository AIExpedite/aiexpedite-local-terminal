//go:build windows

// The Windows side of strict_dir.go: names Win32 cannot say, and the delete of file
// systems that lack the newer one.
package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// A worktree can hold a file called `nul` (a `2>nul` in Git Bash leaves one). Win32
// takes the name for the null device, so the folder could never be deleted.
func TestStrictDir_RemovesNamesWin32CannotSay(t *testing.T) {
	base := tempRootDir(t)
	tree := filepath.Join(base, "tree")
	if err := os.MkdirAll(filepath.Join(tree, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	names := []string{"nul", "con", "aux.txt", "dot.", "space ", filepath.Join("sub", "nul")}
	for _, name := range names {
		if err := os.WriteFile(`\\?\`+tree+`\`+name, []byte("x"), 0o644); err != nil {
			t.Skipf("cannot make a file called %q on this host: %v", name, err)
		}
	}
	d := openBase(t, tree)
	for _, name := range []string{"nul", "dot.", "space "} {
		if raw, _, err := d.readFile(name, 10); err != nil || string(raw) != "x" {
			t.Errorf("readFile(%q) = %q, %v; want the file itself", name, raw, err)
		}
	}
	stats, err := linkSafeRemoveAll(tree)
	if err != nil || stats.Files != len(names) {
		t.Fatalf("stats %+v, err %v; want all %d files removed", stats, err, len(names))
	}
	if _, err := os.Lstat(tree); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the folder is still there: %v", err)
	}
}

// The delete of older systems does what the newer one does: read-only things go, a
// link goes without its target, a folder that is not empty stays.
func TestStrictDir_RemovesTheOldWayToo(t *testing.T) {
	strictRemoveOldWay = true
	t.Cleanup(func() { strictRemoveOldWay = false })
	base := tempRootDir(t)
	writeTree(t, base, map[string]string{"tree/a/read-only.txt": "x", "tree/b.txt": "x", "outside/precious.txt": "p"})
	makeAbsDirLink(t, filepath.Join(base, "tree", "a", "link"), filepath.Join(base, "outside"))
	for _, name := range []string{"tree/a/read-only.txt", "tree/a"} {
		p, err := windows.UTF16PtrFromString(filepath.Join(base, filepath.FromSlash(name)))
		if err != nil {
			t.Fatal(err)
		}
		if err := windows.SetFileAttributes(p, windows.FILE_ATTRIBUTE_READONLY); err != nil {
			t.Fatal(err)
		}
	}
	d := openBase(t, base)
	if err := d.remove("tree"); err == nil {
		t.Error("a folder that is not empty was removed")
	}
	stats, err := linkSafeRemoveAll(filepath.Join(base, "tree"))
	if err != nil || stats.Files != 2 || stats.Links != 1 || stats.Dirs != 2 {
		t.Errorf("stats %+v, err %v", stats, err)
	}
	if _, err := os.Lstat(filepath.Join(base, "tree")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the folder is still there: %v", err)
	}
	wantTree(t, base, map[string]string{"outside/precious.txt": "p"})
}

// What a person has open can still be renamed and deleted by them.
func TestStrictDir_HoldsNothingAgainstAPerson(t *testing.T) {
	base := tempRootDir(t)
	writeTree(t, base, map[string]string{"work/a.txt": "a"})
	d := openBase(t, filepath.Join(base, "work"))
	f, _, err := d.openFile("a.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := os.Remove(filepath.Join(base, "work", "a.txt")); err != nil {
		t.Errorf("a file open here cannot be deleted: %v", err)
	}
	if err := os.Remove(filepath.Join(base, "work")); err != nil {
		t.Errorf("a folder open here cannot be deleted: %v", err)
	}
}
