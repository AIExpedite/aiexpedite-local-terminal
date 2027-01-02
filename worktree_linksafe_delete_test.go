package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
)

// TestLinkSafeRemoveAllNeverFollowsALink is the 2026-09-17 incident as a test.
//
// A dependency directory holds a junction into a sibling checkout
// (`node_modules/@aiexpedite/*`). A recursive delete that followed it emptied
// `local/node_modules` AND two entire sibling repositories, `.git` included,
// losing unpushed work. The property that prevents it: the link is UNLINKED and
// its target is untouched.
func TestLinkSafeRemoveAllNeverFollowsALink(t *testing.T) {
	base := tempRootDir(t)
	sibling := filepath.Join(base, "sibling-repo")
	deps := filepath.Join(base, "worktree", "node_modules", "@aiexpedite")
	for _, dir := range []string{sibling, deps} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Content inside the sibling that must survive, including its .git.
	if err := os.MkdirAll(filepath.Join(sibling, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	precious := filepath.Join(sibling, "src.js")
	if err := os.WriteFile(precious, []byte("unpushed work"), 0o644); err != nil {
		t.Fatal(err)
	}
	makeAbsDirLink(t, filepath.Join(deps, "shared-constants"), sibling)

	// Something ordinary to delete alongside it.
	if err := os.WriteFile(filepath.Join(deps, "index.js"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(base, "worktree", "node_modules")
	stats, err := linkSafeRemoveAll(target)
	if err != nil {
		t.Fatalf("link-safe delete failed: %v", err)
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Fatalf("%s should be gone, lstat err = %v", target, err)
	}
	if stats.Links != 1 {
		t.Fatalf("links unlinked = %d, want 1 (the junction into the sibling checkout)", stats.Links)
	}
	// The whole point.
	if _, err := os.Stat(precious); err != nil {
		t.Fatalf("the sibling checkout's content was deleted through the link: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sibling, ".git")); err != nil {
		t.Fatalf("the sibling checkout's .git was deleted through the link: %v", err)
	}
}

// TestLinkSafeRemoveAllUnlinksALinkedTargetItself covers the entry point being
// a link: it is unlinked, never descended.
func TestLinkSafeRemoveAllUnlinksALinkedTargetItself(t *testing.T) {
	base := tempRootDir(t)
	sibling := filepath.Join(base, "sibling")
	if err := os.MkdirAll(sibling, 0o755); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(sibling, "keep.txt")
	if err := os.WriteFile(keep, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	makeAbsDirLink(t, link, sibling)

	stats, err := linkSafeRemoveAll(link)
	if err != nil {
		t.Fatalf("link-safe delete failed: %v", err)
	}
	if stats.Links != 1 || stats.Dirs != 0 {
		t.Fatalf("stats = %+v, want exactly one unlinked link and no directory walk", stats)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("the link target's content was deleted: %v", err)
	}
}

func TestLinkSafeRemoveAllDeletesAnOrdinaryTree(t *testing.T) {
	base := tempRootDir(t)
	tree := filepath.Join(base, "node_modules", "pkg", "dist")
	if err := os.MkdirAll(tree, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "a.js"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A read-only file, which npm and pip both leave behind and which refuses
	// to unlink on Windows until the attribute goes.
	readOnly := filepath.Join(tree, "ro.js")
	if err := os.WriteFile(readOnly, []byte("ro"), 0o444); err != nil {
		t.Fatal(err)
	}
	stats, err := linkSafeRemoveAll(filepath.Join(base, "node_modules"))
	if err != nil {
		t.Fatalf("link-safe delete failed: %v", err)
	}
	if stats.Files != 2 {
		t.Fatalf("files = %d, want 2", stats.Files)
	}
	if stats.Dirs != 3 {
		t.Fatalf("dirs = %d, want 3", stats.Dirs)
	}
	if stats.Bytes != int64(len("hello")+len("ro")) {
		t.Fatalf("bytes = %d, want %d", stats.Bytes, len("hello")+len("ro"))
	}
}

// The paced walk is the same walk, calling pace once after every unlink: each
// file, each directory and each link, never descending the link. The trash
// reaper sleeps in it while sessions run (worktree_trash.go).
func TestLinkSafeRemoveAllPacedCallsThePaceAfterEveryUnlink(t *testing.T) {
	base := tempRootDir(t)
	tree := filepath.Join(base, "entry")
	for _, f := range []string{"a.txt", filepath.Join("src", "b.txt"), filepath.Join("src", "deep", "c.txt")} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(tree, f)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tree, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sibling := filepath.Join(base, "sibling")
	keep := filepath.Join(sibling, "keep.txt")
	if err := os.MkdirAll(sibling, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keep, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	makeAbsDirLink(t, filepath.Join(tree, "src", "linked"), sibling)

	paced := 0
	stats, err := linkSafeRemoveWithin(base, tree, func() { paced++ })
	if err != nil {
		t.Fatalf("paced delete failed: %v", err)
	}
	if stats.Files != 3 || stats.Dirs != 3 || stats.Links != 1 {
		t.Fatalf("stats = %+v, want 3 files, 3 directories and 1 link", stats)
	}
	if paced != stats.Files+stats.Dirs+stats.Links {
		t.Fatalf("pace ran %d time(s), want once per unlink (%d)", paced, stats.Files+stats.Dirs+stats.Links)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("the link's target was deleted: %v", err)
	}
	// A nil pace is no pace: a real tree, a file and a directory, is deleted
	// with nothing called after its unlinks.
	plain := filepath.Join(base, "plain")
	if err := os.MkdirAll(filepath.Join(plain, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plain, "dir", "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	stats, err = linkSafeRemoveWithin(base, plain, nil)
	if err != nil {
		t.Fatalf("nil pace: %v", err)
	}
	if stats.Files != 1 || stats.Dirs != 2 {
		t.Fatalf("nil pace stats = %+v, want 1 file and 2 directories", stats)
	}
	if _, err := os.Lstat(plain); !os.IsNotExist(err) {
		t.Fatalf("nil pace left the tree: %v", err)
	}
}

func TestLinkSafeRemoveAllOnAnAbsentPathIsSuccess(t *testing.T) {
	stats, err := linkSafeRemoveAll(filepath.Join(tempRootDir(t), "never-existed"))
	if err != nil {
		t.Fatalf("an absent path should be success so a retry is safe: %v", err)
	}
	if stats.Files+stats.Dirs+stats.Links != 0 {
		t.Fatalf("stats = %+v, want zero", stats)
	}
}

func TestCountReparsePointsSeesALinkWithoutFollowingIt(t *testing.T) {
	base := tempRootDir(t)
	sibling := filepath.Join(base, "sibling")
	inner := filepath.Join(base, "deps", "nested")
	for _, dir := range []string{sibling, inner} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Three levels of content inside the target, to prove the count is not
	// coming from a walk through the link.
	if err := os.MkdirAll(filepath.Join(sibling, "a", "b", "c"), 0o755); err != nil {
		t.Fatal(err)
	}
	makeAbsDirLink(t, filepath.Join(inner, "link"), sibling)
	n, err := countReparsePoints(filepath.Join(base, "deps"))
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("reparse points = %d, want 1", n)
	}
}

// TestScanRelocatableRefusesAnEscapingLink pins §4.3.1's frame of reference:
// the scan is scoped to THE DIRECTORY BEING CLONED, not the worktree. The
// example in the plan — node_modules/@scope/plugin -> <repo>/eslint-rules —
// resolves INSIDE the repository, so a worktree-scoped test would pass it and
// the clone would still load that package from the root.
func TestScanRelocatableRefusesAnEscapingLink(t *testing.T) {
	base := tempRootDir(t)
	repo := filepath.Join(base, "frontend")
	deps := filepath.Join(repo, "node_modules", "@aiexpedite")
	rules := filepath.Join(repo, "eslint-rules")
	for _, dir := range []string{deps, rules} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	makeAbsDirLink(t, filepath.Join(deps, "eslint-plugin-architecture"), rules)

	scan, err := scanRelocatable(filepath.Join(repo, "node_modules"))
	if err != nil {
		t.Fatal(err)
	}
	if scan.Relocatable {
		t.Fatal("a link out of node_modules into the repository must make the tree non-relocatable")
	}
	if scan.Links != 1 || len(scan.Escaping) != 1 {
		t.Fatalf("scan = %+v, want one link, reported as escaping", scan)
	}
}

func TestScanRelocatableAcceptsASelfContainedTree(t *testing.T) {
	base := tempRootDir(t)
	deps := filepath.Join(base, "node_modules", "pkg")
	if err := os.MkdirAll(deps, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deps, "index.js"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A link that stays inside the directory being cloned is fine.
	makeAbsDirLink(t, filepath.Join(base, "node_modules", "alias"), deps)
	scan, err := scanRelocatable(filepath.Join(base, "node_modules"))
	if err != nil {
		t.Fatal(err)
	}
	if !scan.Relocatable {
		t.Fatalf("scan = %+v, want relocatable", scan)
	}
}

// undeletable makes the file at path one that nothing can delete until release runs: on
// Windows it is open, elsewhere it is in a folder that nobody may open.
func undeletable(t *testing.T, path string) (release func()) {
	t.Helper()
	wtWrite(t, path, "held\n")
	if runtime.GOOS == "windows" {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		release = sync.OnceFunc(func() { _ = f.Close() })
	} else {
		if os.Geteuid() == 0 {
			t.Skip("root deletes everything")
		}
		mustDo(t, os.Chmod(filepath.Dir(path), 0))
		release = sync.OnceFunc(func() { _ = os.Chmod(filepath.Dir(path), 0o755) })
	}
	t.Cleanup(release)
	return release
}

// filesIn is every file below dir, by its path in it.
func filesIn(t *testing.T, dir string) []string {
	t.Helper()
	var files []string
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(dir, path)
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	return files
}

// One file that cannot be deleted used to leave everything after it on the disk. The
// reaper deletes what it can, says what stayed, and finishes once that is free.
func TestReapDeletesEverythingButWhatCannotBeDeleted(t *testing.T) {
	root := tempRootDir(t)
	entry := filepath.Join(trashDirOf(root), "aabbccddeeff-7b3c91-stuck0001")
	first := undeletable(t, filepath.Join(entry, "a", "held", "one.txt"))
	second := undeletable(t, filepath.Join(entry, "node_modules", "pkg", "held", "two.txt"))
	for _, name := range []string{"a/b.txt", "node_modules/pkg/index.js", "node_modules/z/index.js", "z.txt"} {
		wtWrite(t, filepath.Join(entry, filepath.FromSlash(name)), "x")
	}
	log := captureLocalLog(t)
	stats := reapWorktreeTrash(root)
	if stats.Reaped != 0 || stats.Failed != 1 || stats.Deleted.Files != 4 {
		t.Fatalf("reap = %+v, want one entry failed and the four other files gone", stats)
	}
	where := filepath.Join(entry, "a", "held")
	if text := log(); !strings.Contains(text, where) || !strings.Contains(text, ", and 1 more could not be deleted") ||
		strings.Contains(text, filepath.Join("pkg", "held")) {
		t.Errorf("the log does not name %s and count the other:\n%s", where, text)
	}
	first()
	second()
	if got := filesIn(t, entry); !slices.Equal(got, []string{"a/held/one.txt", "node_modules/pkg/held/two.txt"}) {
		t.Fatalf("%q are left, want the two that could not be deleted", got)
	}
	if stats = reapWorktreeTrash(root); stats.Reaped != 1 || stats.Failed != 0 {
		t.Fatalf("the next reap = %+v, want the entry gone", stats)
	}
}

// What ends every delete: a folder that became a link, and a layout without an end. And
// the delete of a git record ends at the first thing that stays.
func TestWhatEndsADelete(t *testing.T) {
	for _, remove := range []func(base, path string, pace func()) (linkSafeDeleteStats, error){linkSafeRemoveWithin, linkSafeRemoveWhatGoes} {
		base := tempRootDir(t)
		tree, outside := filepath.Join(base, "tree"), filepath.Join(base, "outside")
		writeTree(t, base, map[string]string{"tree/b/inside.txt": "x", "tree/z.txt": "x", "outside/precious.txt": "p"})
		setForTest(t, &linkSafeBeforeOpen, func(path string) {
			if filepath.Base(path) == "b" {
				mustDo(t, os.Rename(path, filepath.Join(base, "moved")))
				makeAbsDirLink(t, path, outside)
			}
		})
		_, err := remove(base, tree, nil)
		if !errors.Is(err, errStrictLink) {
			t.Errorf("err = %v, want the link that took the folder's place", err)
		}
		if _, err := os.Stat(filepath.Join(tree, "z.txt")); err != nil {
			t.Errorf("the delete went on after a folder was swapped: %v", err)
		}
		linkSafeBeforeOpen = func(string) {}
		wantTree(t, base, map[string]string{"outside/precious.txt": "p", "moved/inside.txt": "x"})

		deep := filepath.Join(base, "deep")
		mustDo(t, os.MkdirAll(filepath.Join(deep, strings.Repeat("d"+string(filepath.Separator), linkSafeDeleteMaxDepth+1)), 0o755))
		wtWrite(t, filepath.Join(deep, "z.txt"), "x")
		if _, err := remove(base, deep, nil); !errors.Is(err, errLinkSafeTooDeep) {
			t.Errorf("err = %v, want the depth limit", err)
		}
		if _, err := os.Stat(filepath.Join(deep, "z.txt")); err != nil {
			t.Errorf("the delete went on below its limit: %v", err)
		}
	}

	record := filepath.Join(tempRootDir(t), "worktrees", "demo")
	undeletable(t, filepath.Join(record, "a", "index.lock"))
	wtWrite(t, filepath.Join(record, "gitdir"), "x")
	if err := removeAdminRecord(record); err == nil {
		t.Error("the record was deleted, and something in it cannot be")
	}
	if _, err := os.Stat(filepath.Join(record, "gitdir")); err != nil {
		t.Errorf("half of the record is gone: %v", err)
	}
}
