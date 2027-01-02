// File: worktree_unfinished_undone_test.go
// -----------------------------------------------------------------------------
// A `git worktree add` whose checkout fails takes back what it made: it unlocks its
// record of the worktree, deletes that file by file, and then the folder. When it is
// ended in the middle of that, a part of them stays (recordIsGoing, restOfRecord). The
// states that it can leave are made by hand here, one by one.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// cutInCheckout leaves the worktree of feature as an app leaves it that was killed in its
// checkout: with its mark, one file cut short and one missing, and git's record of it
// without an index. git has taken its lock off the record already.
func (fx wtFixture) cutInCheckout(t *testing.T, feature string) (req worktreeEnsureRequest, wt resolvedWorktreePath, record string) {
	t.Helper()
	req, wt, record = fx.cutAfterCheckout(t, feature)
	mustDo(t, os.Remove(filepath.Join(record, "index")))
	wtWrite(t, filepath.Join(wt.Abs, "before.txt"), "the con")
	mustDo(t, os.Remove(filepath.Join(wt.Abs, "zlast.txt")))
	return req, wt, record
}

// cutAfterCheckout is cutInCheckout for an app that was killed when git had just written
// every file and the index.
func (fx wtFixture) cutAfterCheckout(t *testing.T, feature string) (req worktreeEnsureRequest, wt resolvedWorktreePath, record string) {
	t.Helper()
	branch := "feature/" + feature
	req = fx.featureReq(feature+"-a1b2c3d4e5f6", branch)
	wt = resolvedReq(t, req)
	turn := &worktreeTurn{wt: wt}
	mustDo(t, turn.startMaking(fx.MainRepo, "origin/main"))
	turn.making.mark.Commit = wtMustGit(t, fx.MainRepo, "rev-parse", "origin/main")
	mustDo(t, writeWorktreeMark(wt, makingMarkSuffix, turn.making.mark))
	wtMustGit(t, fx.MainRepo, "worktree", "add", "-q", "--no-track", "-B", branch, "--", wt.Abs, "origin/main")
	return req, wt, unfinishedRecord(t, fx, wt)
}

// takeOff deletes names from dir.
func takeOff(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, name := range names {
		if _, err := os.Lstat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("premise: %v", err)
		}
		mustDo(t, os.RemoveAll(filepath.Join(dir, name)))
	}
}

func recordsOf(t *testing.T, fx wtFixture) (names []string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(fx.MainRepo, ".git", "worktrees"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// assertKeepsOnly checks that one file of somebody's keeps the folder at wt from a removal
// and from an ensure, which names that file and no other, and that it can go again.
func assertKeepsOnly(t *testing.T, fx wtFixture, req worktreeEnsureRequest, wt resolvedWorktreePath) {
	t.Helper()
	mine := filepath.Join(wt.Abs, "mine.txt")
	wtWrite(t, mine, "mine\n")
	if res := mustRemove(t, fx.removeReq(wt.Rel)); !res.Kept || res.Removed {
		t.Fatalf("res = %+v, want the folder kept", res)
	}
	_, err := ensureWorktree(context.Background(), req)
	assertEnsureRule(t, err, ruleIncompleteKeepsWork)
	if !strings.Contains(err.Error(), "(1): mine.txt.") {
		t.Fatalf("the refusal does not name mine.txt, and only that: %v", err)
	}
	if raw, err := os.ReadFile(mine); err != nil || string(raw) != "mine\n" {
		t.Fatalf("mine.txt = %q, %v", raw, err)
	}
	mustDo(t, os.Remove(mine))
}

// undoneState is what a git left that was ended while it took its worktree back.
type undoneState struct {
	name  string
	leave func(t *testing.T, fx wtFixture, wt resolvedWorktreePath, record string)
	// folderGone: nothing is left that somebody could have put a file into.
	folderGone bool
	// stays: a record of it stays, which names nothing and holds no branch.
	stays bool
}

// On Windows git deletes the files of a folder by their names, in this order. Elsewhere
// it can be any order.
var undoneStates = []undoneState{
	{name: "without the way to the repository", leave: func(t *testing.T, _ wtFixture, _ resolvedWorktreePath, record string) {
		takeOff(t, record, "commondir")
	}},
	{name: "without the way to the folder either", leave: func(t *testing.T, _ wtFixture, _ resolvedWorktreePath, record string) {
		takeOff(t, record, "commondir", "gitdir")
	}},
	{name: "without HEAD either", leave: func(t *testing.T, _ wtFixture, _ resolvedWorktreePath, record string) {
		takeOff(t, record, "commondir", "gitdir", "HEAD")
	}},
	{name: "with nothing in the record", stays: true, leave: func(t *testing.T, _ wtFixture, _ resolvedWorktreePath, record string) {
		takeOff(t, record, ".")
		mustDo(t, os.Mkdir(record, 0o755))
	}},
	{name: "without the record", leave: func(t *testing.T, _ wtFixture, _ resolvedWorktreePath, record string) {
		takeOff(t, record, ".")
	}},
	{name: "without the record and the folder's pointer", leave: func(t *testing.T, _ wtFixture, wt resolvedWorktreePath, record string) {
		takeOff(t, record, ".")
		takeOff(t, wt.Abs, ".git", "before.txt")
	}},
	{name: "without the record and the folder", folderGone: true, leave: func(t *testing.T, _ wtFixture, wt resolvedWorktreePath, record string) {
		takeOff(t, record, ".")
		takeOff(t, wt.Abs, ".")
	}},
	{name: "only without the way to the folder", leave: func(t *testing.T, _ wtFixture, _ resolvedWorktreePath, record string) {
		takeOff(t, record, "gitdir")
	}},
	{name: "only without HEAD", leave: func(t *testing.T, _ wtFixture, _ resolvedWorktreePath, record string) {
		takeOff(t, record, "HEAD")
	}},
	{name: "without the way to the repository and the folder", folderGone: true, leave: func(t *testing.T, _ wtFixture, wt resolvedWorktreePath, record string) {
		takeOff(t, record, "commondir")
		takeOff(t, wt.Abs, ".")
	}},
}

func TestAMakingThatGitWasTakingBackIsMadeAgain(t *testing.T) {
	fx := newWorktreeFixture(t)
	newCheckoutGate(t, fx)
	assertUndoneStates(t, fx, append(slices.Clone(undoneStates), undoneState{
		name: "only without HEAD's log", leave: func(t *testing.T, _ wtFixture, _ resolvedWorktreePath, record string) {
			takeOff(t, record, "logs")
		}}))
}

// Where refs are kept in reftable, HEAD and its log are in tables of the record.
func TestAMakingInRefTablesThatGitWasTakingBackIsMadeAgain(t *testing.T) {
	fx := newWorktreeFixture(t)
	newCheckoutGate(t, fx)
	inRefTables(t, fx)
	states := []undoneState{{name: "without the tables", leave: func(t *testing.T, _ wtFixture, _ resolvedWorktreePath, record string) {
		takeOff(t, record, "reftable")
	}}, {name: "before its first table", leave: func(t *testing.T, _ wtFixture, _ resolvedWorktreePath, record string) {
		takeOff(t, record, "reftable")
		mustDo(t, os.Mkdir(filepath.Join(record, "reftable"), 0o755))
		wtWrite(t, filepath.Join(record, "locked"), "initializing")
	}}}
	for _, name := range []string{"without the way to the repository", "without HEAD either", "only without HEAD"} {
		states = append(states, undoneStates[slices.IndexFunc(undoneStates, func(s undoneState) bool { return s.name == name })])
	}
	assertUndoneStates(t, fx, states)
}

// git goes on for a moment when every file and the index are there. The repository's own
// HEAD is at another commit here, which says nothing of a worktree.
func TestAWholeCheckoutThatGitWasTakingBackIsMadeAgain(t *testing.T) {
	type state struct {
		name  string
		leave func(t *testing.T, record string)
	}
	gone := func(names ...string) func(*testing.T, string) {
		return func(t *testing.T, record string) { takeOff(t, record, names...) }
	}
	// git's record of a worktree has one table when the worktree is new.
	table := func(t *testing.T, record string) string {
		list, err := os.ReadFile(filepath.Join(record, "reftable", "tables.list"))
		mustDo(t, err)
		return filepath.Join("reftable", strings.Fields(string(list))[0])
	}
	for kind, states := range map[string][]state{
		"files": {
			{"without the way to the repository", gone("commondir")},
			{"without HEAD", gone("commondir", "gitdir", "HEAD")},
		},
		"tables": {
			{"without the way to the repository", gone("commondir")},
			{"without the list of its tables", gone("reftable/tables.list")},
			{"without a table that is listed", func(t *testing.T, record string) { takeOff(t, record, table(t, record)) }},
			{"without its tables while it is locked", func(t *testing.T, record string) {
				takeOff(t, record, "reftable")
				wtWrite(t, filepath.Join(record, "locked"), "initializing")
			}},
		},
	} {
		t.Run(kind, func(t *testing.T) {
			fx := newWorktreeFixture(t)
			cleanTrashLinkSafely(t, fx.Root)
			newCheckoutGate(t, fx)
			if kind == "tables" {
				inRefTables(t, fx)
			}
			if wtMustGit(t, fx.MainRepo, "rev-parse", "HEAD") == wtMustGit(t, fx.MainRepo, "rev-parse", "origin/main") {
				t.Fatal("premise: the repository's own HEAD is where the worktree is made")
			}
			for i, state := range states {
				t.Run(state.name, func(t *testing.T) {
					req, wt, record := fx.cutAfterCheckout(t, "whole-"+string(rune('a'+i)))
					state.leave(t, record)
					assertKeepsOnly(t, fx, req, wt)
					for name, change := range map[string]func(file string){
						"before.txt": func(file string) { wtWrite(t, file, "mine\n") },
						"zlast.txt":  func(file string) { mustDo(t, os.Remove(file)) },
					} {
						file := filepath.Join(wt.Abs, name)
						was, err := os.ReadFile(file)
						mustDo(t, err)
						change(file)
						_, err = ensureWorktree(context.Background(), req)
						assertEnsureRule(t, err, ruleIncompleteKeepsWork)
						if !strings.Contains(err.Error(), "(1): "+name+".") {
							t.Fatalf("the refusal does not name %s, and only that: %v", name, err)
						}
						wtWrite(t, file, string(was))
					}
					putBack := emptyFolder(t, wt.Abs)
					_, err := ensureWorktree(context.Background(), req)
					assertEnsureRule(t, err, ruleIncompleteKeepsWork)
					if !strings.Contains(err.Error(), "zlast.txt") {
						t.Fatalf("the refusal does not name the deleted files: %v", err)
					}
					putBack()
					res, err := ensureWorktree(context.Background(), req)
					if err != nil || !res.Created || res.Dirty {
						t.Fatalf("res = %+v, err = %v, want it made again", res, err)
					}
					assertComplete(t, fx, res.Path)

					_, wt, record = fx.cutAfterCheckout(t, "whole-removed-"+string(rune('a'+i)))
					state.leave(t, record)
					assertRemoved(t, mustRemove(t, fx.removeReq(wt.Rel)), wt.Abs)
					assertNothingLeft(t, fx, wt)
				})
			}
		})
	}
}

// emptyFolder takes everything but its `.git` out of dir, until putBack.
func emptyFolder(t *testing.T, dir string) (putBack func()) {
	t.Helper()
	aside := t.TempDir()
	entries, err := os.ReadDir(dir)
	mustDo(t, err)
	entries = slices.DeleteFunc(entries, func(e fs.DirEntry) bool { return e.Name() == ".git" })
	for _, e := range entries {
		mustDo(t, os.Rename(filepath.Join(dir, e.Name()), filepath.Join(aside, e.Name())))
	}
	return func() {
		for _, e := range entries {
			mustDo(t, os.Rename(filepath.Join(aside, e.Name()), filepath.Join(dir, e.Name())))
		}
	}
}

// goingRecords are records that git cannot read any more.
var goingRecords = []struct {
	name       string
	gone       []string
	folderGone bool
}{
	{name: "without the way to the repository", gone: []string{"commondir"}},
	{name: "without HEAD", gone: []string{"commondir", "gitdir", "HEAD"}},
	{name: "without the folder", gone: []string{"commondir"}, folderGone: true},
}

// A commit without changes is in no comparison of files. Made on no branch, it is named by
// HEAD alone, and by HEAD's log.
func TestACommitOnNoBranchKeepsAFolderWhoseRecordIsGoing(t *testing.T) {
	for _, kind := range []string{"files", "tables"} {
		t.Run(kind, func(t *testing.T) {
			fx := newWorktreeFixture(t)
			cleanTrashLinkSafely(t, fx.Root)
			newCheckoutGate(t, fx)
			if kind == "tables" {
				inRefTables(t, fx)
			}
			for i, state := range goingRecords {
				t.Run(state.name, func(t *testing.T) {
					letter := string(rune('a' + i))
					commit := wtMustGit(t, fx.MainRepo, "commit-tree", "-m", "mine "+letter, "HEAD^{tree}")
					req, wt, record := fx.cutInCheckout(t, "detached-"+letter)
					wtMustGit(t, wt.Abs, "update-ref", "--no-deref", "HEAD", commit)
					takeOff(t, record, state.gone...)
					if state.folderGone {
						takeOff(t, wt.Abs, ".")
					}
					_, err := ensureWorktree(context.Background(), req)
					if err == nil || !strings.Contains(err.Error(), commit+", a commit no branch") {
						t.Fatalf("err = %v, want %s named", err, commit)
					}
					if !state.folderGone {
						if res := mustRemove(t, fx.removeReq(wt.Rel)); !res.Kept || res.Removed {
							t.Fatalf("res = %+v, want the folder kept", res)
						}
					}

					wtMustGit(t, fx.MainRepo, "branch", "saved-"+letter, commit)
					res, err := ensureWorktree(context.Background(), req)
					if err != nil || !res.Created || res.Dirty {
						t.Fatalf("res = %+v, err = %v, want it made again", res, err)
					}
					assertComplete(t, fx, res.Path)
				})
			}
		})
	}
}

// A ref that only the worktree's own record has can name a commit that is nowhere else.
func TestARefOfItsOwnKeepsAFolderWhoseRecordIsGoing(t *testing.T) {
	for kind, refs := range map[string]string{"files": "refs", "tables": "reftable"} {
		t.Run(kind, func(t *testing.T) {
			fx := newWorktreeFixture(t)
			cleanTrashLinkSafely(t, fx.Root)
			newCheckoutGate(t, fx)
			if kind == "tables" {
				inRefTables(t, fx)
			}
			commit := wtMustGit(t, fx.MainRepo, "commit-tree", "-m", "mine", "HEAD^{tree}")
			for i, state := range goingRecords {
				t.Run(state.name, func(t *testing.T) {
					req, wt, record := fx.cutInCheckout(t, "ref-"+string(rune('a'+i)))
					own, asMade := filepath.Join(record, refs), filepath.Join(t.TempDir(), refs)
					mustDo(t, os.CopyFS(asMade, os.DirFS(own)))
					wtMustGit(t, wt.Abs, "update-ref", "refs/worktree/mine", commit)
					takeOff(t, record, state.gone...)
					if state.folderGone {
						takeOff(t, wt.Abs, ".")
					}
					_, err := ensureWorktree(context.Background(), req)
					if err == nil || !strings.Contains(err.Error(), "of its own") {
						t.Fatalf("err = %v, want the ref named", err)
					}
					if !state.folderGone {
						if res := mustRemove(t, fx.removeReq(wt.Rel)); !res.Kept || res.Removed {
							t.Fatalf("res = %+v, want the folder kept", res)
						}
					}

					takeOff(t, record, refs)
					mustDo(t, os.CopyFS(own, os.DirFS(asMade)))
					res, err := ensureWorktree(context.Background(), req)
					if err != nil || !res.Created || res.Dirty {
						t.Fatalf("res = %+v, err = %v, want it made again", res, err)
					}
					assertComplete(t, fx, res.Path)
				})
			}
		})
	}
}

// What somebody staged can be in the index alone: here the file in the folder is as it was
// again. The index outlives other parts of its record, and git cannot read it then.
func TestWhatWasStagedKeepsAFolderWhoseRecordIsGoing(t *testing.T) {
	type state struct {
		name       string
		gone       []string
		folderGone bool
	}
	for i, state := range []state{
		{name: "without the way to the repository", gone: []string{"commondir"}},
		{name: "without the way to the folder either", gone: []string{"commondir", "gitdir"}},
		{name: "without HEAD", gone: []string{"HEAD"}},
		{name: "without the folder", gone: []string{"commondir"}, folderGone: true},
	} {
		t.Run(state.name, func(t *testing.T) {
			fx := newWorktreeFixture(t)
			cleanTrashLinkSafely(t, fx.Root)
			newCheckoutGate(t, fx)
			req, wt, record := fx.cutAfterCheckout(t, "staged-"+string(rune('a'+i)))
			file, index := filepath.Join(wt.Abs, "before.txt"), filepath.Join(record, "index")
			was, err := os.ReadFile(file)
			mustDo(t, err)
			asMade, err := os.ReadFile(index)
			mustDo(t, err)
			wtWrite(t, file, "mine\n")
			wtMustGit(t, wt.Abs, "add", "before.txt")
			wtWrite(t, file, string(was))
			staged, err := os.ReadFile(index)
			mustDo(t, err)
			takeOff(t, record, state.gone...)
			if state.folderGone {
				takeOff(t, wt.Abs, ".")
			}
			want := "what was staged in it (1): before.txt"
			keeps := func(why string) {
				t.Helper()
				_, err := ensureWorktree(context.Background(), req)
				if err == nil || !strings.Contains(err.Error(), why) {
					t.Fatalf("err = %v, want %q", err, why)
				}
				if state.folderGone {
					return
				}
				if res := mustRemove(t, fx.removeReq(wt.Rel)); !res.Kept || res.Removed {
					t.Fatalf("res = %+v, want the folder kept", res)
				}
			}
			keeps(want)
			if now, err := os.ReadFile(index); err != nil || !slices.Equal(now, staged) {
				t.Fatalf("the index is not as it was: %v", err)
			}
			mustDo(t, os.WriteFile(index, make([]byte, len(staged)), 0o644))
			keeps("index file corrupt")

			mustDo(t, os.WriteFile(index, asMade, 0o644))
			res, err := ensureWorktree(context.Background(), req)
			if err != nil || !res.Created || res.Dirty {
				t.Fatalf("res = %+v, err = %v, want it made again", res, err)
			}
			assertComplete(t, fx, res.Path)
		})
	}
}

// assertUndoneStates checks for each state that a file of somebody's keeps the folder, and
// that without one an ensure makes the worktree again and a removal takes it away. Nothing
// else of git's is touched.
func assertUndoneStates(t *testing.T, fx wtFixture, states []undoneState) {
	cleanTrashLinkSafely(t, fx.Root)
	for i, state := range states {
		t.Run(state.name, func(t *testing.T) {
			before := recordsOf(t, fx)
			assertRecords := func(more int) {
				t.Helper()
				if state.stays {
					more++
				}
				if now := recordsOf(t, fx); len(now) != len(before)+more {
					t.Fatalf("git has the records %v, and had %v: want %d more", now, before, more)
				}
			}
			feature := "remade-" + string(rune('a'+i))
			req, wt, record := fx.cutInCheckout(t, feature)
			state.leave(t, fx, wt, record)
			if !state.folderGone {
				assertKeepsOnly(t, fx, req, wt)
			}
			res, err := ensureWorktree(context.Background(), req)
			if err != nil || !res.Created || res.Dirty {
				t.Fatalf("res = %+v, err = %v, want it made again", res, err)
			}
			assertComplete(t, fx, res.Path)
			assertRecords(1)
			assertRemoved(t, mustRemove(t, fx.removeReq(wt.Rel)), wt.Abs)
			wtMustGit(t, fx.MainRepo, "worktree", "prune")
			if now := recordsOf(t, fx); !slices.Equal(now, before) {
				t.Fatalf("git has the records %v once it has pruned them, want %v", now, before)
			}

			_, wt, record = fx.cutInCheckout(t, strings.Replace(feature, "remade", "removed", 1))
			state.leave(t, fx, wt, record)
			assertRemoved(t, mustRemove(t, fx.removeReq(wt.Rel)), wt.Abs)
			assertNothingLeft(t, fx, wt)
			assertRecords(0)
			wtMustGit(t, fx.MainRepo, "worktree", "prune")
		})
	}
	reapWorktreeTrash(fx.Root)
	if left := trashEntryNames(t, fx.Root); len(left) != 0 {
		t.Fatalf("the trash keeps %v although nothing was anybody's", left)
	}
}

// The children of a git that was ended are seen in the folder for a moment more.
func TestAProgramThatIsJustEndingKeepsNoUnfinishedFolder(t *testing.T) {
	fx := newWorktreeFixture(t)
	cleanTrashLinkSafely(t, fx.Root)
	newCheckoutGate(t, fx)
	for name, looks := range map[string]int{"ending": 3, "running": -1} {
		t.Run(name, func(t *testing.T) {
			req, wt, _ := fx.cutInCheckout(t, name)
			if looks < 0 {
				setForTest(t, &worktreeLastMoments, 200*time.Millisecond)
			}
			setForTest(t, &processCwdsWithinFn, func(_ context.Context, dirs []string) ([]string, error) {
				if looks == 0 {
					return nil, nil
				}
				looks--
				return dirs[:1], nil
			})
			res, err := ensureWorktree(context.Background(), req)
			if name == "ending" {
				if err != nil || !res.Created {
					t.Fatalf("res = %+v, err = %v, want it made again", res, err)
				}
				assertComplete(t, fx, res.Path)
				return
			}
			if err == nil || !strings.Contains(err.Error(), "a program is running in it") {
				t.Fatalf("err = %v, want the program to keep the folder", err)
			}
			if _, err := os.Lstat(filepath.Join(wt.Abs, "before.txt")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// git gives the name of a record that is gone to the next worktree. The folder that had it
// is still told apart from that one, which nothing touches.
func TestTheNextWorktreeWithTheNameOfARecordThatIsGoneIsLeftAlone(t *testing.T) {
	fx := newWorktreeFixture(t)
	cleanTrashLinkSafely(t, fx.Root)
	newCheckoutGate(t, fx)
	for _, removed := range []bool{false, true} {
		feature := map[bool]string{false: "remade", true: "removed"}[removed]
		t.Run(feature, func(t *testing.T) {
			req, wt, record := fx.cutInCheckout(t, feature)
			takeOff(t, record, ".")
			other, err := ensureWorktree(context.Background(), fx.featureReq("next-"+feature+"-b1b2c3d4e5f6", "feature/next-"+feature))
			mustDo(t, err)
			if got := unfinishedRecord(t, fx, resolvedReq(t, fx.featureReq("next-"+feature+"-b1b2c3d4e5f6", ""))); !sameFolder(got, record) {
				t.Fatalf("premise: the next worktree has the record %s, not %s", got, record)
			}
			work := filepath.Join(other.Path, "work.txt")
			wtWrite(t, work, "work\n")

			assertKeepsOnly(t, fx, req, wt)
			if removed {
				assertRemoved(t, mustRemove(t, fx.removeReq(wt.Rel)), wt.Abs)
				assertNothingLeft(t, fx, wt)
			} else {
				res, err := ensureWorktree(context.Background(), req)
				if err != nil || !res.Created {
					t.Fatalf("res = %+v, err = %v, want it made again", res, err)
				}
				assertComplete(t, fx, res.Path)
			}
			if status := wtMustGit(t, other.Path, "status", "--porcelain"); status != "?? work.txt" {
				t.Fatalf("the next worktree's status is %q", status)
			}
			mustDo(t, os.Remove(work))
			assertComplete(t, fx, other.Path)
		})
	}
}

// What is left of a record is looked at once more before it is deleted: git may have given
// its name away by then, and a record that it is just making has nothing, or only a lock.
func TestARecordThatGitIsMakingIsNoRestOfAnother(t *testing.T) {
	record := filepath.Join(tempRootDir(t), "repo", ".git", "worktrees", "demo")
	rest := &unfinishedWorktree{rest: record}
	for _, tc := range []struct {
		name  string
		files []string
		is    bool
	}{
		{"none", nil, false},
		{"just made", []string{}, false},
		{"locked", []string{"locked"}, false},
		{"that names its folder", []string{"locked", "gitdir", "commondir"}, false},
		{"unlocked and going", []string{"gitdir", "HEAD"}, false},
		{"a rest", []string{"HEAD", "ORIG_HEAD"}, true},
		{"a rest that was not unlocked", []string{"locked", "HEAD"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mustDo(t, os.RemoveAll(record))
			if tc.files != nil {
				mustDo(t, os.MkdirAll(record, 0o755))
			}
			for _, name := range tc.files {
				wtWrite(t, filepath.Join(record, name), "x\n")
			}
			if is, err := isRestOfRecord(record); err != nil || is != tc.is {
				t.Fatalf("isRestOfRecord = %v, %v, want %v", is, err, tc.is)
			}
			rest.takeRestAway()
			_, err := os.Lstat(record)
			if there := err == nil; there != (tc.files != nil && !tc.is) {
				t.Fatalf("the record is there: %v (%v)", there, err)
			}
		})
	}
}

// A making is compared with the commit that it was made at, also when the branch or the
// ref has moved since. The mark of an app that was killed says which that is.
func TestAMakingIsComparedWithTheCommitItWasMadeAt(t *testing.T) {
	fx := newWorktreeFixture(t)
	cleanTrashLinkSafely(t, fx.Root)
	newCheckoutGate(t, fx)
	moved := wtMustGit(t, fx.MainRepo, "rev-parse", "origin/main~1")
	made := wtMustGit(t, fx.MainRepo, "rev-parse", "origin/main")
	wtMustGit(t, fx.MainRepo, "branch", "feature/existing", made)
	// git takes the branch for this name, and a plain rev-parse takes the tag.
	wtMustGit(t, fx.MainRepo, "tag", "feature/existing", moved)
	for folder, tc := range map[string]struct {
		branch string
		gone   string // from git's record of it
	}{
		"new-record":      {"feature/new", "."},
		"new-log":         {"feature/new", "logs"},
		"existing-record": {"feature/existing", "."},
		"existing-log":    {"feature/existing", "logs"},
	} {
		t.Run(folder, func(t *testing.T) {
			defer wtMustGit(t, fx.MainRepo, "update-ref", "refs/remotes/origin/main", made)
			req := fx.featureReq(folder+"-a1b2c3d4e5f6", tc.branch)
			wt := resolvedReq(t, req)
			killAppAt(t, req, "added", nil)
			if mark, _ := readWorktreeMark(wt, makingMarkSuffix); mark.Commit != made {
				t.Fatalf("the mark says that it was made at %q, want %s", mark.Commit, made)
			}
			takeOff(t, unfinishedRecord(t, fx, wt), tc.gone)
			wtMustGit(t, fx.MainRepo, "update-ref", "refs/remotes/origin/main", moved)
			if tc.gone == "." {
				wtMustGit(t, fx.MainRepo, "update-ref", "refs/heads/"+tc.branch, moved)
				defer wtMustGit(t, fx.MainRepo, "update-ref", "refs/heads/"+tc.branch, made)
			}
			assertRemoved(t, mustRemove(t, fx.removeReq(wt.Rel)), wt.Abs)
			assertNothingLeft(t, fx, wt)
		})
	}
}
