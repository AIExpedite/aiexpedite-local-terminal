// Tests for strict_dir.go and the delete that walks with it: a folder held open
// is worked in through no link, whatever replaces it on disk meanwhile.
package main

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// writeTree writes files (slash paths, content) under dir.
func writeTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// wantTree fails unless files are all there with their content.
func wantTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		raw, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
		if err != nil {
			t.Errorf("%s is gone: %v", name, err)
		} else if string(raw) != content {
			t.Errorf("%s now holds %q, want %q", name, raw, content)
		}
	}
}

func openBase(t *testing.T, path string) *strictDir {
	t.Helper()
	d, err := openStrictBase(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	return d
}

func TestStrictDir_ReachesNothingThroughALink(t *testing.T) {
	base := tempRootDir(t)
	outside := filepath.Join(base, "outside")
	inside := filepath.Join(base, "inside")
	writeTree(t, outside, map[string]string{"secret.txt": "secret", "deep/secret.txt": "secret"})
	writeTree(t, inside, map[string]string{"real/ok.txt": "ok"})
	makeAbsDirLink(t, filepath.Join(inside, "link"), outside)
	makeAbsDirLink(t, filepath.Join(inside, "real", "link"), filepath.Join(outside, "deep"))
	d := openBase(t, inside)

	if _, err := d.dir("link"); !errors.Is(err, errStrictLink) {
		t.Errorf("dir through a link = %v, want it refused as a link", err)
	}
	for _, rel := range []string{"link", "link/deep", "real/link"} {
		if got, err := d.below(rel); !errors.Is(err, errStrictLink) {
			got.Close()
			t.Errorf("below(%s) = %v, want it refused as a link", rel, err)
		}
	}
	if _, _, err := d.openFile("link"); !errors.Is(err, errStrictLink) {
		t.Errorf("openFile of a link = %v, want it refused as a link", err)
	}
	if _, err := d.makeDir("link", 0o755); !errors.Is(err, errStrictLink) {
		t.Errorf("makeDir at a link = %v, want it refused as a link", err)
	}
	if e, err := d.lstat("link"); err != nil || e.kind != strictLink {
		t.Errorf("lstat of a link = %+v, %v; want a link", e, err)
	}
	// A real folder and file are reached.
	real, err := d.below("real")
	if err != nil {
		t.Fatal(err)
	}
	defer real.Close()
	raw, _, err := real.readFile("ok.txt", 10)
	if err != nil || string(raw) != "ok" {
		t.Errorf("readFile = %q, %v", raw, err)
	}
	if _, err := d.below("real/ok.txt"); !errors.Is(err, errStrictNotFolder) {
		t.Errorf("below a file = %v, want: not a folder", err)
	}
	if _, _, err := d.openFile("real"); !errors.Is(err, errStrictNotRegular) {
		t.Errorf("openFile of a folder = %v, want: not a regular file", err)
	}
	if _, err := d.dir("absent"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("dir of nothing = %v, want fs.ErrNotExist", err)
	}
	if _, _, err := d.openFile("absent"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("openFile of nothing = %v, want fs.ErrNotExist", err)
	}
}

// A link that stays inside the folder is a link too: os.Root would follow it.
func TestStrictDir_RefusesALinkToAFile(t *testing.T) {
	dir := tempRootDir(t)
	writeTree(t, dir, map[string]string{"real.txt": "real"})
	for _, target := range []string{"real.txt", filepath.Join(dir, "real.txt"), "absent.txt"} {
		link := filepath.Join(dir, "link.txt")
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("cannot create a symlink on this host: %v", err)
		}
		d := openBase(t, dir)
		if _, _, err := d.openFile("link.txt"); !errors.Is(err, errStrictLink) {
			t.Errorf("openFile of a link to %s = %v, want it refused as a link", target, err)
		}
		if err := d.writeNewFile("link.txt", []byte("written"), 0o644); !errors.Is(err, fs.ErrExist) {
			t.Errorf("writeNewFile at a link to %s = %v, want fs.ErrExist", target, err)
		}
		if err := d.remove("link.txt"); err != nil {
			t.Errorf("remove of a link to %s: %v", target, err)
		}
		wantTree(t, dir, map[string]string{"real.txt": "real"})
		if _, err := os.Lstat(filepath.Join(dir, "absent.txt")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("something was created through the link: %v", err)
		}
	}
}

func TestStrictDir_RefusesAFileWithASecondName(t *testing.T) {
	base := tempRootDir(t)
	writeTree(t, base, map[string]string{"outside/key.pem": "secret", "inside/plain.txt": "plain"})
	inside := filepath.Join(base, "inside")
	if err := os.Link(filepath.Join(base, "outside", "key.pem"), filepath.Join(inside, "shot.png")); err != nil {
		t.Skipf("cannot create a hard link on this host: %v", err)
	}
	d := openBase(t, inside)
	if _, _, err := d.openFile("shot.png"); !errors.Is(err, errStrictHardLinked) {
		t.Fatalf("openFile of a hard link = %v, want it refused", err)
	}
	if _, _, err := d.readFile("shot.png", 100); !errors.Is(err, errStrictHardLinked) {
		t.Fatalf("readFile of a hard link = %v, want it refused", err)
	}
	if f, _, err := d.openFile("plain.txt"); err != nil {
		t.Fatalf("a file with one name is refused: %v", err)
	} else {
		f.Close()
	}
}

// The handle is the folder that was opened, whatever its path names later.
func TestStrictDir_StaysInTheFolderItOpened(t *testing.T) {
	base := tempRootDir(t)
	writeTree(t, base, map[string]string{"work/a.txt": "mine", "outside/a.txt": "theirs"})
	work, outside := filepath.Join(base, "work"), filepath.Join(base, "outside")
	d := openBase(t, work)
	was, err := d.identity()
	if err != nil {
		t.Fatal(err)
	}
	if !was.isAt(work) || was.isAt(outside) || was.isAt(filepath.Join(base, "absent")) || (folderIdentity{}).isAt(work) {
		t.Fatal("the identity is not that of the one folder it was taken from")
	}
	if err := os.Rename(work, filepath.Join(base, "moved")); err != nil {
		t.Fatalf("an open folder could not be renamed, so holding one would be in a person's way: %v", err)
	}
	makeAbsDirLink(t, work, outside)
	if was.isAt(work) {
		t.Error("a folder that was swapped for a link still counts as the same one")
	}
	if !was.isAt(filepath.Join(base, "moved")) {
		t.Error("the folder is not known again under its new name")
	}
	if raw, _, err := d.readFile("a.txt", 100); err != nil || string(raw) != "mine" {
		t.Errorf("read %q, %v; want the file of the folder that was opened", raw, err)
	}
	if err := d.writeNewFile("b.txt", []byte("new"), 0o644); err != nil {
		t.Error(err)
	}
	if err := d.remove("a.txt"); err != nil {
		t.Error(err)
	}
	wantTree(t, base, map[string]string{"outside/a.txt": "theirs", "moved/b.txt": "new"})
	if _, err := os.Lstat(filepath.Join(outside, "b.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Error("the write went through the link")
	}
}

func TestStrictDir_TakesOnlyPlainNames(t *testing.T) {
	base := tempRootDir(t)
	writeTree(t, base, map[string]string{"in/a.txt": "a", "b.txt": "b"})
	d := openBase(t, filepath.Join(base, "in"))
	names := []string{"", ".", "..", "../b.txt", "a/b", "a\x00b"}
	if runtime.GOOS == "windows" {
		names = append(names, `..\b.txt`, `a\b`, "a.txt:stream")
	}
	for _, name := range names {
		if _, _, err := d.openFile(name); !errors.Is(err, errStrictName) {
			t.Errorf("openFile(%q) = %v, want it refused as a name", name, err)
		}
		if _, err := d.dir(name); !errors.Is(err, errStrictName) {
			t.Errorf("dir(%q) = %v, want it refused as a name", name, err)
		}
		if _, err := d.createFile(name, 0o644); !errors.Is(err, errStrictName) {
			t.Errorf("createFile(%q) = %v, want it refused as a name", name, err)
		}
		if _, err := d.makeDir(name, 0o755); !errors.Is(err, errStrictName) {
			t.Errorf("makeDir(%q) = %v, want it refused as a name", name, err)
		}
		if err := d.remove(name); !errors.Is(err, errStrictName) {
			t.Errorf("remove(%q) = %v, want it refused as a name", name, err)
		}
	}
	for _, rel := range []string{"../b.txt", "x/../../b.txt", filepath.Join(base, "b.txt")} {
		if _, err := strictNames(rel); err == nil {
			t.Errorf("strictNames(%q) was accepted", rel)
		}
	}
	if got, err := strictNames("./a//b/./c/"); err != nil || strings.Join(got, "|") != "a|b|c" {
		t.Errorf("strictNames = %q, %v", got, err)
	}
	for _, rel := range []string{"", "."} {
		if _, _, err := openStrictParent(base, rel); err == nil {
			t.Errorf("openStrictParent(%q) found a parent for the folder itself", rel)
		}
	}
	wantTree(t, base, map[string]string{"in/a.txt": "a", "b.txt": "b"})
}

func TestStrictDir_ListsRemovesAndLimits(t *testing.T) {
	dir := tempRootDir(t)
	writeTree(t, dir, map[string]string{"a.txt": "12345", "sub/b.txt": "b", "read-only.txt": "ro"})
	if err := os.Chmod(filepath.Join(dir, "read-only.txt"), 0o444); err != nil {
		t.Fatal(err)
	}
	d := openBase(t, dir)
	// Twice: the second listing starts from the beginning again.
	for i := 0; i < 2; i++ {
		entries, err := d.list()
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]strictEntry{}
		for _, e := range entries {
			got[e.name] = e
		}
		if !slices.IsSortedFunc(entries, func(a, b strictEntry) int { return strings.Compare(a.name, b.name) }) {
			t.Errorf("listing %d is not in the order of the names: %+v", i+1, entries)
		}
		if len(got) != 3 || got["sub"].kind != strictFolder || got["a.txt"].kind != strictOther || got["a.txt"].size != 5 {
			t.Fatalf("listing %d = %+v", i+1, entries)
		}
	}
	var large *strictTooLargeError
	if _, _, err := d.readFile("a.txt", 4); !errors.As(err, &large) || large.size != 5 {
		t.Errorf("readFile over the limit = %v", err)
	}
	if raw, _, err := d.readFile("a.txt", 5); err != nil || string(raw) != "12345" {
		t.Errorf("readFile at the limit = %q, %v", raw, err)
	}
	if err := d.remove("sub"); err == nil {
		t.Error("a folder that is not empty was removed")
	}
	if err := d.removeFile("sub"); err == nil {
		t.Error("a folder was removed as a file")
	}
	for _, name := range []string{"read-only.txt", "a.txt", "absent.txt"} {
		if err := d.remove(name); err != nil {
			t.Errorf("remove(%s) = %v", name, err)
		}
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s is still there", name)
		}
	}
	if f, err := d.createFile("new.txt", 0o644); err != nil {
		t.Error(err)
	} else {
		_, _ = io.WriteString(f, "new")
		f.Close()
	}
	if err := d.writeNewFile("new.txt", []byte("other"), 0o644); !errors.Is(err, fs.ErrExist) {
		t.Errorf("writeNewFile over a file = %v, want fs.ErrExist", err)
	}
	wantTree(t, dir, map[string]string{"new.txt": "new", "sub/b.txt": "b"})
}

// What the app leaves in a git admin record replaces what is there. A name planted
// for it, that leads to a file somewhere else, is removed and never written into.
func TestReplaceAdminRecordFile_WritesIntoNothingPlantedThere(t *testing.T) {
	base := tempRootDir(t)
	precious := map[string]string{"home/.profile": "export PATH"}
	writeTree(t, base, precious)
	writeTree(t, base, map[string]string{"repo/.git/worktrees/demo/gitdir": "x"})
	target := filepath.Join(base, "home", ".profile")
	record := filepath.Join(base, "repo", ".git", "worktrees", "demo")
	for kind, plant := range map[string]func(string, string) error{"symlink": os.Symlink, "hard link": os.Link} {
		t.Run(kind, func(t *testing.T) {
			if err := plant(target, filepath.Join(record, "marker")); err != nil {
				t.Skipf("cannot create one on this host: %v", err)
			}
			if err := replaceAdminRecordFile(record, "marker", []byte("mine")); err != nil {
				t.Fatal(err)
			}
			wantTree(t, base, precious)
			wantTree(t, record, map[string]string{"marker": "mine"})
			if err := replaceAdminRecordFile(record, "marker", []byte("again")); err != nil {
				t.Errorf("replacing its own: %v", err)
			}
			wantTree(t, record, map[string]string{"marker": "again"})
			_ = os.Remove(filepath.Join(record, "marker"))
		})
	}
	// The record itself, or the folder of the records, swapped for a link.
	makeAbsDirLink(t, filepath.Join(base, "repo", ".git", "worktrees", "other"), filepath.Join(base, "home"))
	if err := replaceAdminRecordFile(filepath.Join(filepath.Dir(record), "other"), ".profile", []byte("mine")); !errors.Is(err, errStrictLink) {
		t.Errorf("err = %v, want it refused as a link", err)
	}
	wantTree(t, base, precious)
}

// A file is replaced in one step: a program that is reading it reads the old one to
// its end. What cannot be replaced leaves nothing behind.
func TestStrictDir_ReplacesAFileWhole(t *testing.T) {
	dir := tempRootDir(t)
	writeTree(t, dir, map[string]string{"state": "old", "folder/x.txt": "x"})
	if err := os.Chmod(filepath.Join(dir, "state"), 0o444); err != nil {
		t.Fatal(err)
	}
	d := openBase(t, dir)
	reading, _, err := d.openFile("state")
	if err != nil {
		t.Fatal(err)
	}
	defer reading.Close()
	if err := d.replaceFile("state", []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if raw, err := io.ReadAll(reading); string(raw) != "old" {
		t.Errorf("the reader got %q (%v)", raw, err)
	}
	if err := d.replaceFile("folder", []byte("new"), 0o600); err == nil {
		t.Error("a folder was replaced")
	}
	if err := d.replaceFile("../state", []byte("new"), 0o600); !errors.Is(err, errStrictName) {
		t.Errorf("a path = %v, want it refused", err)
	}
	wantTree(t, dir, map[string]string{"state": "new", "folder/x.txt": "x"})
	if entries, err := d.list(); err != nil || len(entries) != 2 {
		t.Errorf("the folder holds %v (%v)", entries, err)
	}
}

func TestStrictDir_MakesFoldersThroughNoLink(t *testing.T) {
	base := tempRootDir(t)
	writeTree(t, base, map[string]string{"outside/keep.txt": "k", "in/here.txt": "h"})
	makeAbsDirLink(t, filepath.Join(base, "in", "link"), filepath.Join(base, "outside"))
	in := filepath.Join(base, "in")
	if err := writeFileBelow(in, filepath.Join(in, "a", "b", "c.txt"), []byte("c"), 0o644); err != nil {
		t.Error(err)
	}
	wantTree(t, in, map[string]string{"a/b/c.txt": "c"})
	if err := writeFileBelow(in, filepath.Join(in, "a", "b", "c.txt"), []byte("other"), 0o644); !errors.Is(err, fs.ErrExist) {
		t.Errorf("writing over a file = %v, want fs.ErrExist", err)
	}
	for _, path := range []string{"link/new.txt", "link/sub/new.txt", "a/../../outside/new.txt"} {
		if err := writeFileBelow(in, in+"/"+path, []byte("x"), 0o644); err == nil {
			t.Errorf("writeFileBelow(%s) wrote outside", path)
		}
	}
	entries, err := os.ReadDir(filepath.Join(base, "outside"))
	if err != nil || len(entries) != 1 {
		t.Errorf("outside now holds %v (%v)", entries, err)
	}
}

func TestStrictDir_RenamesThroughNoLink(t *testing.T) {
	base := tempRootDir(t)
	writeTree(t, base, map[string]string{"in/a/f.txt": "f", "in/b/keep.txt": "k", "outside/a/theirs.txt": "t"})
	in := filepath.Join(base, "in")
	makeAbsDirLink(t, filepath.Join(in, "link"), filepath.Join(base, "outside"))
	if err := os.Mkdir(filepath.Join(in, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		from, to string
		want     error
	}{
		{"link/a", "b/a", errStrictLink},
		{"a", "link/b", errStrictLink},
		{"a", "b", fs.ErrExist},
		{"a", "empty", fs.ErrExist},
		{"a/f.txt", "b/keep.txt", fs.ErrExist},
		{"absent", "b/new", fs.ErrNotExist},
		{"a", "absent/new", fs.ErrNotExist},
		{"a", "../outside/new", errStrictName},
	} {
		if err := renameWithin(in, filepath.Join(in, tc.from), filepath.Join(in, tc.to)); !errors.Is(err, tc.want) {
			t.Errorf("%s to %s = %v, want: %v", tc.from, tc.to, err, tc.want)
		}
	}
	wantTree(t, base, map[string]string{"in/a/f.txt": "f", "in/b/keep.txt": "k", "outside/a/theirs.txt": "t"})
	if err := renameWithin(in, filepath.Join(in, "a"), filepath.Join(in, "b", "moved")); err != nil {
		t.Error(err)
	}
	// A link moves itself, never what it points at.
	if err := renameWithin(in, filepath.Join(in, "link"), filepath.Join(in, "b", "link")); err != nil {
		t.Error(err)
	}
	t.Cleanup(func() { _ = os.Remove(filepath.Join(in, "b", "link")) })
	wantTree(t, base, map[string]string{"in/b/moved/f.txt": "f", "in/b/link/a/theirs.txt": "t", "outside/a/theirs.txt": "t"})
}

// ─── the delete ─────────────────────────────────────────────────────────────

// swapForLink replaces the folder at path with link, which already exists, and
// keeps the folder beside it as `<path>.kept`. Renames only, so it is quick.
func swapForLink(path, link string) error {
	if err := os.Rename(path, path+".kept"); err != nil {
		return fmt.Errorf("moving the folder away: %w", err)
	}
	if err := os.Rename(link, path); err != nil {
		return fmt.Errorf("moving the link into its place: %w", err)
	}
	return nil
}

// beforeDeleteOpens runs fn at each folder the delete is about to open.
func beforeDeleteOpens(t *testing.T, fn func(path string)) {
	t.Helper()
	prev := linkSafeBeforeOpen
	linkSafeBeforeOpen = fn
	t.Cleanup(func() { linkSafeBeforeOpen = prev })
}

// A folder becomes a link between the walk's look at it and the walk's listing of it.
func TestLinkSafeDelete_RefusesAFolderSwappedForALink(t *testing.T) {
	precious := map[string]string{"repo/.git/HEAD": "ref", "repo/src/unpushed.go": "work"}
	for _, swapped := range []string{"tree", "tree/node_modules", "tree/node_modules/pkg"} {
		t.Run(strings.ReplaceAll(swapped, "/", "_"), func(t *testing.T) {
			base := tempRootDir(t)
			writeTree(t, base, map[string]string{"tree/node_modules/pkg/index.js": "x", "tree/a.txt": "x"})
			writeTree(t, base, precious)
			link := filepath.Join(base, "waiting-link")
			makeAbsDirLink(t, link, filepath.Join(base, "repo"))
			target := filepath.Join(base, filepath.FromSlash(swapped))
			t.Cleanup(func() { _ = os.Remove(target) })
			done := false
			beforeDeleteOpens(t, func(path string) {
				if !done && pathIdentityKey(path) == pathIdentityKey(target) {
					done = true
					if err := swapForLink(target, link); err != nil {
						t.Errorf("premise: %v", err)
					}
				}
			})
			_, err := linkSafeRemoveAll(filepath.Join(base, "tree"))
			if !done {
				t.Fatal("premise: the folder was never swapped")
			}
			if !errors.Is(err, errStrictLink) {
				t.Errorf("err = %v, want the delete refused because a link took the folder's place", err)
			}
			wantTree(t, base, precious)
			if info, lerr := os.Lstat(target); lerr != nil || !isWorktreeLink(info, target) {
				t.Errorf("the link that took the folder's place is not left for a person: %v, %v", info, lerr)
			}
		})
	}
}

// A folder ABOVE the one being emptied is swapped. The walk works from the
// folders it opened, so it goes on in the real ones. Windows refuses the swap
// itself: a folder that has an open one in it cannot be renamed.
func TestLinkSafeDelete_AFolderAboveIsSwappedForALink(t *testing.T) {
	base := tempRootDir(t)
	writeTree(t, base, map[string]string{"tree/a/b/c/x.txt": "x"})
	// The same layout outside, so every path of the walk exists there too.
	precious := map[string]string{"outside/b/c/x.txt": "precious", "outside/b/y.txt": "precious"}
	writeTree(t, base, precious)
	link := filepath.Join(base, "waiting-link")
	makeAbsDirLink(t, link, filepath.Join(base, "outside"))
	above := filepath.Join(base, "tree", "a")
	t.Cleanup(func() { _ = os.Remove(above) })
	tried, swapErr := false, error(nil)
	beforeDeleteOpens(t, func(path string) {
		if !tried && filepath.Base(path) == "c" {
			tried = true
			swapErr = swapForLink(above, link)
		}
	})
	_, err := linkSafeRemoveAll(filepath.Join(base, "tree"))
	if !tried {
		t.Fatal("premise: the walk never reached the folder below")
	}
	wantTree(t, base, precious)
	if swapErr != nil && runtime.GOOS != "windows" {
		t.Errorf("premise: %v", swapErr)
	}
	if swapErr != nil && err != nil {
		t.Errorf("nothing was swapped, and the delete failed: %v", err)
	}
	if swapErr == nil {
		if _, serr := os.Lstat(filepath.Join(above+".kept", "b")); !errors.Is(serr, fs.ErrNotExist) {
			t.Errorf("the walk did not go on in the folder it had open: %v", serr)
		}
	}
}

// What is between the trusted folder and the thing to delete is reached through no
// link either.
func TestLinkSafeDelete_ReachesItsTargetThroughNoLink(t *testing.T) {
	base := tempRootDir(t)
	precious := map[string]string{"outside/entry/x.txt": "precious"}
	writeTree(t, base, precious)
	if err := os.MkdirAll(filepath.Join(base, "root", "aixwt"), 0o755); err != nil {
		t.Fatal(err)
	}
	trash := trashDirOf(filepath.Join(base, "root"))
	makeAbsDirLink(t, trash, filepath.Join(base, "outside"))
	stats, err := linkSafeRemoveWithin(filepath.Join(base, "root"), filepath.Join(trash, "entry"), nil)
	if !errors.Is(err, errStrictLink) || stats != (linkSafeDeleteStats{}) {
		t.Errorf("stats %+v, err %v; want nothing deleted through the link", stats, err)
	}
	if err := removeOneWithin(filepath.Join(base, "root"), filepath.Join(trash, "entry", "x.txt")); !errors.Is(err, errStrictLink) {
		t.Errorf("removeOneWithin = %v, want it refused", err)
	}
	wantTree(t, base, precious)
	if _, err := linkSafeRemoveWithin(filepath.Join(base, "root"), filepath.Join(base, "outside"), nil); err == nil {
		t.Error("a path outside the base was accepted")
	}
	wantTree(t, base, precious)
}

// What this app makes, writes and removes around a worktree is reached through no
// link, also when the link appeared after the worktree's path was judged.
func TestWorktreeBookkeepingGoesThroughNoLink(t *testing.T) {
	root := func(base string) string { return filepath.Join(base, "root") }
	record := func(base string) string { return filepath.Join(base, "repo", ".git", "worktrees", "demo") }
	for name, tc := range map[string]struct {
		link string // leads to the folder outside
		do   func(base string) error
	}{
		"a feature folder is made": {"root/aixwt", func(base string) error {
			return makeFeatureFolder(resolvedWorktreePath{Root: root(base), Abs: filepath.Join(root(base), "aixwt", "feature", "demo")})
		}},
		"an entry of the trash is kept": {"root/aixwt/.aix-trash", func(base string) error {
			entry := filepath.Join(trashDirOf(root(base)), "entry")
			defer trashKept.remove(entry)
			return keepTrashEntryInPlace(entry)
		}},
		"an admin record is removed": {"repo/.git/worktrees", func(base string) error { return removeAdminRecord(record(base)) }},
		"a file in an admin record is replaced": {"repo/.git/worktrees", func(base string) error {
			return replaceAdminRecordFile(record(base), "marker", []byte("mine"))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			base := tempRootDir(t)
			writeTree(t, base, map[string]string{"outside/demo/keep.txt": "precious"})
			link := filepath.Join(base, filepath.FromSlash(tc.link))
			if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
				t.Fatal(err)
			}
			makeAbsDirLink(t, link, filepath.Join(base, "outside"))
			if err := tc.do(base); !errors.Is(err, errStrictLink) {
				t.Errorf("err = %v, want the link refused", err)
			}
			wantTree(t, base, map[string]string{"outside/demo/keep.txt": "precious"})
			for _, dir := range []string{"outside", "outside/demo"} {
				if in, err := os.ReadDir(filepath.Join(base, filepath.FromSlash(dir))); err != nil || len(in) != 1 {
					t.Errorf("%s now holds %v (%v)", dir, in, err)
				}
			}
		})
	}
}

// A coding agent can change the folders it works in, and those of the repository, at any
// moment. So what this app writes there goes through a folder that it holds open, and
// never through a path. These are the functions that do write by path, and where.
func TestWorktreeCodeWritesThroughAFolderItHolds(t *testing.T) {
	const own = "in the app's own folder"
	byPath := map[string]string{
		"makeFeatureFolder":    "the root, which its owner chose",
		"writeDepsMarker":      own,
		"removeDepsMarker":     own,
		"exportBaselineDiff":   own,
		"removeMarkersUnder":   own,
		"snapshotTempDir":      own,
		"copyIndexKeepingTime": own,
		"worktreeTreeInto":     own,
		"checkRecord":          own,
		"emptyGitFolder":       own,
		"newRepositoryLook":    own,
	}
	writes := regexp.MustCompile(`^(WriteFile|Create|CreateTemp|OpenFile|Mkdir|MkdirAll|MkdirTemp|Rename|Remove|RemoveAll|Symlink|Link|Chmod|Chown|Lchown|Chtimes|Truncate|CopyFS)$`)
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") || !strings.HasPrefix(file, "worktree_") && !strings.HasPrefix(file, "root_restore") &&
			!strings.HasPrefix(file, "git_") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range parsed.Decls {
			for name, body := range namedBodies(decl) {
				ast.Inspect(body, func(n ast.Node) bool {
					fun, ok := n.(*ast.SelectorExpr)
					if !ok || !writes.MatchString(fun.Sel.Name) {
						return true
					}
					if pkg, ok := fun.X.(*ast.Ident); ok && pkg.Name == "os" {
						if seen[name] = true; byPath[name] == "" {
							t.Errorf("%s: %s uses os.%s: in a worktree or a repository that goes through strict_dir.go", file, name, fun.Sel.Name)
						}
					}
					return true
				})
			}
		}
	}
	for name := range byPath {
		if !seen[name] {
			t.Errorf("%s is listed but writes nothing by path", name)
		}
	}
}
