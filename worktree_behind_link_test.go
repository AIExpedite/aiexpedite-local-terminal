// File: worktree_behind_link_test.go
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// linksFixture is a worktree with a new file, an edited one and three links: two at its
// top, one of them into a folder with two thousand files, and one in a folder of the
// repository. behind is a file of the person's that is only behind the first.
func linksFixture(t *testing.T) (fx wtFixture, path, behind string) {
	t.Helper()
	isolateTrashRoots(t)
	isolateTrashRecords(t)
	fx, path = snapshotFixture(t, "feature/links", map[string]string{"docs/guide.md": "a guide\n"}, nil)
	cleanTrashLinkSafely(t, fx.Root)
	mine := filepath.Join(fx.Base, "my documents")
	behind = filepath.Join(mine, "precious.txt")
	wtWrite(t, behind, "not part of any feature\n")
	wtWrite(t, filepath.Join(mine, "letters", "one.txt"), "a letter\n")
	photos := filepath.Join(fx.Base, "photos")
	for i := range 2000 {
		wtWrite(t, filepath.Join(photos, fmt.Sprintf("%02d", i%20), fmt.Sprintf("%04d.jpg", i)), "a photo\n")
	}
	makeAbsDirLink(t, filepath.Join(path, "documents"), mine)
	makeAbsDirLink(t, filepath.Join(path, "photos"), photos)
	makeAbsDirLink(t, filepath.Join(path, "docs", "sub"), mine)
	wtWrite(t, filepath.Join(path, "note.txt"), "mine\n")
	wtWrite(t, filepath.Join(path, "README.md"), "edited\n")
	t.Cleanup(func() { // whatever the test did
		if text, err := os.ReadFile(behind); err != nil || !strings.HasPrefix(string(text), "not part of any feature") {
			t.Errorf("the person's file behind the link is %q (%v)", text, err)
		}
	})
	return fx, path, behind
}

// linksFixtureLists is what a person reads of it, on every system.
var linksFixtureLists = []string{" M README.md", "?? docs/sub", "?? documents", "?? note.txt", "?? photos"}

func TestAReviewNamesALinkAndNotTheFilesBehindIt(t *testing.T) {
	fx, path, behind := linksFixture(t)
	rel := fx.wtPath("demo")

	kept := mustRemove(t, fx.removeReq(rel))
	assertKept(t, kept, keptReasonUncommittedWork, "", path)
	if !slices.Equal(kept.DirtyPaths, linksFixtureLists) || kept.DirtyCount == nil || *kept.DirtyCount != 5 {
		t.Errorf("the kept answer lists %q (%v), want %q", kept.DirtyPaths, *kept.DirtyCount, linksFixtureLists)
	}

	req := fx.removeReq(rel)
	req.ReportOnly = true
	answer := mustRemove(t, req)
	report := answer.Report
	if !slices.Equal(report.DirtySample, linksFixtureLists) || report.DirtyCount == nil || *report.DirtyCount != 5 {
		t.Fatalf("the review lists %q (%v), want %q", report.DirtySample, *report.DirtyCount, linksFixtureLists)
	}
	note := ""
	if runtime.GOOS == "windows" { // elsewhere git knows the links as such, and nothing is said of them
		note = "docs/sub, documents and photos are links to folders somewhere else. Only the links are deleted with this folder, and nothing behind them"
	}
	if answer.Detail != note {
		t.Errorf("the review says %q, want %q", answer.Detail, note)
	}
	// What the discard is bound to still goes by all that git shows.
	if seen, err := readWorktreeReview(context.Background(), path, nil); err != nil || seen.digest() != report.Digest {
		t.Errorf("the digest is %s, and that of git's own status %s (%v)", report.Digest, seen.digest(), err)
	} else if runtime.GOOS == "windows" && !slices.Contains(seen.entries(), "?? documents/precious.txt") {
		t.Errorf("premise: this git does not read through the link")
	}

	assertRemoved(t, mustRemove(t, fx.discardReq(rel, report)), path)
	reapWorktreeTrash(fx.Root)
	if left := trashEntryNames(t, fx.Root); len(left) != 0 {
		t.Errorf("the trash still holds %v", left)
	}
	if _, err := os.Stat(behind); err != nil {
		t.Fatal(err)
	}
	if photos, err := filepath.Glob(filepath.Join(fx.Base, "photos", "*", "*.jpg")); err != nil || len(photos) != 2000 {
		t.Errorf("%d of the 2000 photos are left (%v)", len(photos), err)
	}
}

// A file behind a link that changes after the review makes the review stale, as before.
// The person is told that it may be that, and what ends it.
func TestAChangeBehindALinkAfterTheReviewIsExplained(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("git shows nothing of what is behind a link here")
	}
	fx, path, behind := linksFixture(t)
	rel := fx.wtPath("demo")
	report := reviewOf(t, fx, rel)
	wtWrite(t, behind, "not part of any feature, and longer now\n")

	res := mustRemove(t, fx.discardReq(rel, report))
	assertKept(t, res, keptReasonUncommittedWork, keptCodeChangedSinceReview, path)
	for _, part := range []string{"changed since it was reviewed, so nothing was removed", "a file behind a link that changed counts as a change too", "delete the link, not the folder that it leads to"} {
		if !strings.Contains(res.Detail, part) {
			t.Errorf("the answer says %q, want it to say %q", res.Detail, part)
		}
	}
	if !slices.Equal(res.Report.DirtySample, linksFixtureLists) {
		t.Errorf("its new review lists %q", res.Report.DirtySample)
	}
	assertRemoved(t, mustRemove(t, fx.discardReq(rel, res.Report)), path)
}

// A snapshot holds the files of the worktree and nothing that is only behind a link, and
// the answer names the link.
func TestASnapshotLeavesOutWhatIsBehindALink(t *testing.T) {
	fx, path, _ := linksFixture(t)
	res := mustRemove(t, fx.snapshotReq())
	assertSnapshotted(t, fx, res, path)
	saved := nonEmptyLines(wtMustGit(t, fx.MainRepo, "diff", "--name-only", res.SnapshotRef+"^1", res.SnapshotRef))
	want, detail := []string{"README.md", "note.txt"}, "not in the saved copy: docs/sub, documents and photos are links to folders somewhere else. Only the links are deleted with this folder, and nothing behind them"
	if runtime.GOOS != "windows" { // the links themselves can be saved
		want, detail = []string{"README.md", "docs/sub", "documents", "note.txt", "photos"}, ""
	}
	if !slices.Equal(saved, want) || !slices.Equal(res.SnapshotPaths, want) {
		t.Errorf("the snapshot holds %q, and the answer says %q, want %q", saved, res.SnapshotPaths, want)
	}
	if res.Detail != detail {
		t.Errorf("the answer says %q, want %q", res.Detail, detail)
	}
}

// A snapshot of a worktree with links is checked again after a start that finds the folder
// in the trash, and what is behind the links is no late write then either.
func TestARemovalWithLinksThatWasCutOffIsFinished(t *testing.T) {
	fx, path, _ := linksFixture(t)
	req := fx.snapshotReq()
	_, record := cutOffRemoval(t, fx, path, req)
	reapWorktreeTrash(fx.Root)
	if left := trashEntryNames(t, fx.Root); len(left) != 0 {
		t.Fatalf("the trash still holds %v", left)
	}
	if _, err := os.Lstat(record); !os.IsNotExist(err) {
		t.Errorf("its git record is still there (%v)", err)
	}
	assertSnapshotted(t, fx, mustRemove(t, req), path)
}

// A link that came after the files were listed was named to nobody, so what git shows
// behind it stays a change. So does a file in a folder that took the place of a link.
func TestOnlyALinkThatWasNamedIsLeftOut(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("git does not go through a link here")
	}
	root, elsewhere := tempRootDir(t), tempRootDir(t)
	makeAbsDirLink(t, filepath.Join(root, "named"), elsewhere)
	makeAbsDirLink(t, filepath.Join(root, "late"), elsewhere)
	mustDo(t, os.Mkdir(filepath.Join(root, "replaced"), 0o755))
	left := withoutBehind(root, []string{"named", "replaced"}, "?? named/a\x00 M named/b/c\x00?? late/a\x00?? replaced/a\x00?? own\x00")
	if want := "?? late/a\x00?? replaced/a\x00?? own\x00"; left != want {
		t.Errorf("left = %q, want %q", left, want)
	}
}

// A folder of the commit where a link stands now.
func TestALinkInPlaceOfATrackedFolder(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("git lists the files of the commit as deleted here, which they are")
	}
	isolateTrashRoots(t)
	isolateTrashRecords(t)
	fx, path := snapshotFixture(t, "feature/links", map[string]string{"docs/guide.md": "a guide\n", "docs/more.md": "more\n"}, nil)
	mine := filepath.Join(fx.Base, "mine")
	wtWrite(t, filepath.Join(mine, "guide.md"), "my own\n")
	wtWrite(t, filepath.Join(mine, "own.txt"), "my own\n")
	mustDo(t, os.RemoveAll(filepath.Join(path, "docs")))
	makeAbsDirLink(t, filepath.Join(path, "docs"), mine)

	if report := reviewOf(t, fx, fx.wtPath("demo")); !slices.Equal(report.DirtySample, []string{"?? docs"}) {
		t.Errorf("the review lists %q, want the link", report.DirtySample)
	}
	res := mustRemove(t, fx.snapshotReq())
	assertSnapshotted(t, fx, res, path)
	if text := wtMustGit(t, fx.MainRepo, "show", res.SnapshotRef+":docs/guide.md"); text != "a guide" {
		t.Errorf("the snapshot has %q for a file of the commit", text)
	}
	if !strings.Contains(res.Detail, "docs is a link to a folder somewhere else") {
		t.Errorf("the answer says %q", res.Detail)
	}
	if text, err := os.ReadFile(filepath.Join(mine, "guide.md")); err != nil || string(text) != "my own\n" {
		t.Errorf("the person's file is %q (%v)", text, err)
	}
}

// A repository of the person's that is only behind a link stays where it is, so it keeps
// no worktree.
func TestARepositoryBehindALinkKeepsNothing(t *testing.T) {
	isolateTrashRoots(t)
	isolateTrashRecords(t)
	fx, path := snapshotFixture(t, "feature/links", nil, nil)
	other := filepath.Join(fx.Base, "other")
	wtMustGit(t, fx.Base, "init", "-q", other)
	wtConfigRepo(t, other)
	wtWrite(t, filepath.Join(other, "a.txt"), "a\n")
	wtMustGit(t, other, "add", "-A")
	wtMustGit(t, other, "commit", "-q", "-m", "only here")
	makeAbsDirLink(t, filepath.Join(path, "other"), other)

	rel := fx.wtPath("demo")
	report := reviewOf(t, fx, rel)
	if report.KeptCode != "" || !slices.Equal(report.DirtySample, []string{"?? other"}) {
		t.Errorf("the review says %q and lists %q, want the link and no code", report.KeptCode, report.DirtySample)
	}
	assertRemoved(t, mustRemove(t, fx.discardReq(rel, report)), path)
	if n := wtMustGit(t, other, "rev-list", "--count", "HEAD"); n != "1" {
		t.Errorf("the repository behind the link has %s commits", n)
	}
}

// The newest edit is that of the link, not of a file behind it.
func TestTheNewestEditLooksAtTheLink(t *testing.T) {
	_, path, behind := linksFixture(t)
	later := time.Now().Add(2 * time.Minute)
	mustDo(t, os.Chtimes(behind, later, later))
	state, err := readRemovalState(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	newest, found := newestDirtyEdit(path, state.dirtyFiles, later)
	if !found || !newest.Before(later.Add(-time.Minute)) {
		t.Errorf("the newest edit is of %v (%v), and the file behind the link of %v", newest, found, later)
	}
}

// However many files git lists, the disk is asked once about each folder.
func TestLinksAreLookedForOncePerFolder(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("nothing is looked for here")
	}
	looks := 0
	setForTest(t, &gitReadsThrough, func(path string) bool {
		looks++
		return filepath.Base(path) == "linked"
	})
	var lines []string
	for i := range 5000 {
		lines = append(lines, fmt.Sprintf("?? a/b/%d.txt", i), fmt.Sprintf("?? a/linked/x/%d.txt", i))
	}
	folded := newLinksIn("nowhere").foldLines(lines)
	if len(folded) != 5001 || folded[1] != "?? a/linked" {
		t.Errorf("%d lines, the second %q", len(folded), folded[1])
	}
	if looks != 3 { // a, a/b and a/linked
		t.Errorf("the disk was asked %d times about three folders", looks)
	}
}

// A link can lead to another folder of the worktree. What is behind it is deleted then,
// and the person is told so.
func TestALinkToAFolderInsideIsSaidToGoWithIt(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("git knows the link as one here, and nothing is said of it")
	}
	fx, path := snapshotFixture(t, "feature/links", map[string]string{".gitignore": "cache/\n"}, nil)
	mine := filepath.Join(fx.Base, "mine")
	wtWrite(t, filepath.Join(mine, "a.txt"), "a\n")
	wtWrite(t, filepath.Join(path, "cache", "data", "x.txt"), "x\n")
	makeAbsDirLink(t, filepath.Join(path, "data"), filepath.Join(path, "cache", "data"))
	makeAbsDirLink(t, filepath.Join(path, "documents"), mine)
	req := fx.removeReq(fx.wtPath("demo"))
	req.ReportOnly = true
	res := mustRemove(t, req)
	if want := []string{"?? data", "?? documents"}; !slices.Equal(res.Report.DirtySample, want) {
		t.Errorf("the review lists %q, want %q", res.Report.DirtySample, want)
	}
	want := "documents is a link to a folder somewhere else. Only the link is deleted with this folder, and nothing behind it; " +
		"data is a link to another folder inside this one, which is deleted with it"
	if res.Detail != want {
		t.Errorf("the review says %q, want %q", res.Detail, want)
	}
}

// The refusal after a reset that was cut off says which new files to delete. It names a
// link, and not the person's files behind it.
func TestACutOffResetNamesTheLinkAndNotTheFilesBehindIt(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("git shows nothing of what is behind a link here")
	}
	fx, path := snapshotFixture(t, "feature/links", nil, nil)
	mine := filepath.Join(fx.Base, "mine")
	wtWrite(t, filepath.Join(mine, "precious.txt"), "mine\n")
	makeAbsDirLink(t, filepath.Join(path, "documents"), mine)
	turn := &worktreeTurn{wt: resolvedReq(t, fx.ensureReq("feature/links"))}
	err := turn.cutOffResetError(inRepository(t, context.Background(), path), &worktreeResetNote{})
	assertEnsureRule(t, err, ruleResetIncomplete)
	if text := err.Error(); strings.Contains(text, "precious.txt") || !strings.Contains(text, "these files differ (1): documents") ||
		!strings.Contains(text, "only the link and not the folder that it leads to") {
		t.Errorf("the refusal says %q", text)
	}
}

// What was moved behind a link is still said to be gone from its own place.
func TestAFileMovedBehindALink(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("nothing is looked for here")
	}
	fx, path := snapshotFixture(t, "feature/links", nil, nil)
	mine := filepath.Join(fx.Base, "mine")
	mustDo(t, os.Mkdir(mine, 0o755))
	makeAbsDirLink(t, filepath.Join(path, "documents"), mine)
	wtMustGit(t, path, "mv", "README.md", "documents/README.md")
	lists := []string{"D  README.md", "?? documents"}
	if kept := mustRemove(t, fx.removeReq(fx.wtPath("demo"))); !slices.Equal(kept.DirtyPaths, lists) {
		t.Errorf("the kept answer lists %q, want %q", kept.DirtyPaths, lists)
	}
	if report := reviewOf(t, fx, fx.wtPath("demo")); !slices.Equal(report.DirtySample, lists) {
		t.Errorf("the review lists %q, want %q", report.DirtySample, lists)
	}

	setForTest(t, &gitReadsThrough, func(path string) bool { return filepath.Base(path) == "linked" })
	folded := newLinksIn("nowhere").foldEntries([]statusEntry{
		{line: "R  linked/new.txt", path: "linked/new.txt", from: "old.txt"},
		{line: "R  linked/b.txt", path: "linked/b.txt", from: "linked/a.txt"},
		{line: "C  linked/c.txt", path: "linked/c.txt", from: "kept.txt"},
	})
	want := []statusEntry{{line: "D  old.txt", path: "old.txt"}, {line: "?? linked", path: "linked"}}
	if !slices.Equal(folded, want) {
		t.Errorf("folded = %+v, want %+v", folded, want)
	}
}

func TestLinksNoteNamesAFew(t *testing.T) {
	for _, tc := range []struct {
		links []string
		says  string
	}{
		{nil, ""},
		{[]string{"a"}, "a is a link to a folder somewhere else."},
		{[]string{"a", "b"}, "a and b are links"},
		{[]string{"a", "b", "c", "d", "e", "f", "g"}, "a, b, c, d, e and 2 more are links"},
	} {
		if note := linksNote(tc.links); !strings.HasPrefix(note, tc.says) || (tc.says == "") != (note == "") {
			t.Errorf("%v: %q, want it to begin with %q", tc.links, note, tc.says)
		}
	}
}

// A helper's worktree in the folder is counted the same way.
func TestTheFilesOfAnInnerWorktreeAreCountedWithoutThoseBehindALink(t *testing.T) {
	fx, created, inner := innerFixture(t, "feature/inner")
	mine := filepath.Join(fx.Base, "mine")
	for i := range 3 {
		wtWrite(t, filepath.Join(mine, fmt.Sprintf("%d.txt", i)), "mine\n")
	}
	makeAbsDirLink(t, filepath.Join(inner, "documents"), mine)
	res := mustRemove(t, fx.removeReq(fx.wtPath("demo")))
	assertKept(t, res, keptReasonUncommittedWork, keptCodeNestedRepository, created.Path)
	if !strings.Contains(res.Detail, "with 1 uncommitted file(s)") {
		t.Errorf("the answer says %q, want the link counted once", res.Detail)
	}
}
