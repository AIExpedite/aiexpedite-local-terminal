// File: worktree_unfinished_test.go
// -----------------------------------------------------------------------------
// A worktree is handed out only when it is complete: one that was cut off at any
// step is made again from the start, and only while nothing in it is anybody's
// (worktree_unfinished.go). With real git, a checkout that a test can hold, and the
// app killed the way it happens: a helper process that runs the ensure.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// checkoutGate holds git in a checkout: while it is closed, git waits at every file
// named *.slow. It is in the owner's own global config, so it reaches a submodule's
// checkout too.
type checkoutGate struct {
	t   *testing.T
	dir string
}

// newCheckoutGate also gives origin/main a tree that goes through it: a file before
// the two slow ones, and one after.
func newCheckoutGate(t *testing.T, fx wtFixture) checkoutGate {
	t.Helper()
	g := checkoutGate{t: t, dir: filepath.Join(fx.Base, "gate")}
	if err := os.MkdirAll(g.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// The other gits that run on a computer in the same second are not this test's.
	setForTest(t, &gitProcesses, func(ctx context.Context, limit time.Time) ([]gitProcess, error) {
		running, err := listGitProcesses(ctx, limit)
		return slices.DeleteFunc(running, func(p gitProcess) bool {
			return !strings.Contains(strings.Join(append(p.args, p.dir), " "), filepath.Base(fx.Base))
		}), err
	})
	wtMustGit(t, fx.Base, "config", "--global", "filter.gate.smudge",
		fmt.Sprintf("%q %s %q", filepath.ToSlash(program), checkoutGateArg, filepath.ToSlash(g.dir)))
	wtMustGit(t, fx.Base, "config", "--global", "filter.gate.clean", "cat")
	t.Cleanup(func() {
		g.open()
		_, _ = wtGit(context.Background(), fx.Base, "config", "--global", "--remove-section", "filter.gate")
	})
	seed := filepath.Join(fx.Base, "seed")
	wtWrite(t, filepath.Join(seed, ".gitattributes"), "*.slow filter=gate\n")
	wtWrite(t, filepath.Join(seed, ".gitignore"), ".env.local\n")
	for _, name := range gatedFiles {
		wtWrite(t, filepath.Join(seed, name), "the content of "+name+"\n")
	}
	wtMustGit(t, seed, "add", "-A")
	wtMustGit(t, seed, "commit", "-m", "files that go through the gate")
	wtMustGit(t, seed, "push", "origin", "main")
	wtMustGit(t, fx.MainRepo, "fetch", "origin")
	return g
}

// checkoutGateArg makes this test binary the gate's filter (TestMain).
const checkoutGateArg = "aix-test-checkout-gate"

// runCheckoutGate is the gate's filter: it says that git came to a file, and hands that on
// once the gate is open. It is not a shell: one that waits starts a process at every look,
// and killed in the middle of that, Windows can keep a copy of it that sits in the folder
// for ever.
func runCheckoutGate(dir string) {
	_ = os.WriteFile(filepath.Join(dir, "reached"), nil, 0o644)
	for {
		if _, err := os.Stat(filepath.Join(dir, "closed")); err != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := io.Copy(os.Stdout, os.Stdin); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

var gatedFiles = []string{"before.txt", "m1.slow", "m2.slow", "zlast.txt"}

func (g checkoutGate) close() {
	g.t.Helper()
	_ = os.Remove(filepath.Join(g.dir, "reached"))
	wtWrite(g.t, filepath.Join(g.dir, "closed"), "")
}

func (g checkoutGate) open() { _ = os.Remove(filepath.Join(g.dir, "closed")) }

func (g checkoutGate) waitReached() {
	g.t.Helper()
	waitForFile(g.t, filepath.Join(g.dir, "reached"))
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	mustComeTrue(t, path+" is there", func() bool { _, err := os.Stat(path); return err == nil })
}

func mustComeTrue(t *testing.T, what string, holds func() bool) {
	t.Helper()
	if !waitUntil(time.Now().Add(2*time.Minute), holds) {
		t.Fatalf("waited in vain until %s", what)
	}
}

func setForTest[T any](t *testing.T, target *T, value T) {
	t.Helper()
	before := *target
	*target = value
	t.Cleanup(func() { *target = before })
}

// patientRenames gives the processes of a git that was just killed longer to let go
// of the folder, which Windows refuses to rename until then.
func patientRenames(t *testing.T) {
	t.Helper()
	setForTest(t, &trashRenamePause, func() { time.Sleep(5 * time.Second) })
}

// resolvedReq is the worktree a request names.
func resolvedReq(t *testing.T, req worktreeEnsureRequest) resolvedWorktreePath {
	t.Helper()
	wt, err := resolveWorktreePath(req.Root, req.Path)
	if err != nil {
		t.Fatal(err)
	}
	return wt
}

// assertComplete checks that the worktree at path has every file of its commit, as
// the commit has it, and that nothing marks it as unfinished.
func assertComplete(t *testing.T, fx wtFixture, path string) {
	t.Helper()
	for _, name := range gatedFiles {
		raw, err := os.ReadFile(filepath.Join(path, name))
		if err != nil || strings.TrimSpace(string(raw)) != "the content of "+name {
			t.Fatalf("%s in the worktree = %q, %v", name, raw, err)
		}
	}
	if status := wtMustGit(t, path, "status", "--porcelain"); status != "" {
		t.Fatalf("the worktree is not clean:\n%s", status)
	}
	wt, err := resolveWorktreePath(fx.Root, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, unfinished := unfinishedWorktreeAt(fx.MainRepo, wt); unfinished {
		t.Fatalf("%s counts as unfinished", path)
	}
}

// assertNothingLeft checks that the folder, git's record of it and its marks are
// gone.
func assertNothingLeft(t *testing.T, fx wtFixture, wt resolvedWorktreePath) {
	t.Helper()
	if _, err := os.Lstat(wt.Abs); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s is still there (%v)", wt.Abs, err)
	}
	if adminDir, err := findAdminDirForPath(fx.MainRepo, wt.Abs); err != nil || adminDir != "" {
		t.Fatalf("git still has a record of %s: %q, %v", wt.Abs, adminDir, err)
	}
	for _, suffix := range []string{makingMarkSuffix, resetMarkSuffix} {
		if _, marked := readWorktreeMark(wt, suffix); marked {
			t.Fatalf("%s still has its %s mark", wt.Abs, suffix)
		}
	}
}

// ─── the app, killed ────────────────────────────────────────────────────────

const (
	worktreeEnsureHelperMode = "worktree-ensure-helper"
	worktreeHelperRequestEnv = "AIX_TEST_ENSURE_REQUEST"
	worktreeHelperStopEnv    = "AIX_TEST_ENSURE_STOP_AT"
	worktreeHelperReachedEnv = "AIX_TEST_ENSURE_REACHED"
)

// runWorktreeEnsureHelper is the app in a process of its own. It runs one ensure,
// and stands still at the step it is told.
func runWorktreeEnsureHelper() {
	allowDirectGitCalls()
	worktreeRemoveAfterTrashRename = func(string) { worktreeMakingStep("moved") }
	worktreeRestoreBeforeWrite = func(string) { worktreeMakingStep("restoring") }
	worktreeRestoreBeforeCreate = func(string) { worktreeMakingStep("creating") }
	worktreeMakingStep = func(step string) {
		if step == os.Getenv(worktreeHelperStopEnv) {
			_ = os.WriteFile(os.Getenv(worktreeHelperReachedEnv), nil, 0o644)
			select {}
		}
	}
	var req worktreeEnsureRequest
	if err := json.Unmarshal([]byte(os.Getenv(worktreeHelperRequestEnv)), &req); err != nil {
		panic(err)
	}
	if _, err := ensureWorktree(context.Background(), req); err != nil {
		_, _ = os.Stderr.WriteString(err.Error())
		os.Exit(1)
	}
	os.Exit(0)
}

// killAppAt runs an ensure in a helper process until it stands at step, or, with
// step "", until reached holds, and kills that process and nothing else.
func killAppAt(t *testing.T, req worktreeEnsureRequest, step string, reached func()) {
	t.Helper()
	// What it kept git's output in stays behind, and a later test takes that for a
	// removal's.
	t.Cleanup(func() {
		left, _ := filepath.Glob(filepath.Join(GetConfigDir(), snapshotTempPrefix+"*"))
		for _, dir := range left {
			mustComeTrue(t, dir+" can be removed", func() bool { _, err := linkSafeRemoveAll(dir); return err == nil })
		}
	})
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	signal := filepath.Join(tempRootDir(t), "reached")
	env := setEnvVar(os.Environ(), mockCLIEnvVar, worktreeEnsureHelperMode)
	env = setEnvVar(env, worktreeHelperRequestEnv, string(raw))
	env = setEnvVar(env, worktreeHelperStopEnv, step)
	env = setEnvVar(env, worktreeHelperReachedEnv, signal)
	// git inherits no handle of ours, so Wait returns when the app alone is gone.
	app := exec.Command(os.Args[0])
	app.Env = env
	if err := app.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = app.Process.Kill()
		_ = app.Wait()
	}()
	if step == "" {
		reached()
		return
	}
	waitForFile(t, signal)
}

// gitLeftAtWork is the git that the mark of wt names, which must be running.
func gitLeftAtWork(t *testing.T, wt resolvedWorktreePath, suffix string) ledgerProcess {
	t.Helper()
	mark, marked := readWorktreeMark(wt, suffix)
	if !marked || mark.Git == nil || mark.gitRuns() != processOurs {
		t.Fatalf("premise: the killed app's git is not at work (mark %+v, %v)", mark, marked)
	}
	return *mark.Git
}

// assertBusyWithItsGit checks that a removal leaves a folder that a git of ours is
// at work in. Where a program's current directory can be read, that is found first.
func assertBusyWithItsGit(t *testing.T, fx wtFixture, wt resolvedWorktreePath) {
	t.Helper()
	res := mustRemove(t, fx.removeReq(wt.Rel))
	if res.BusyReason != worktreeBusyProcessCwd {
		assertRemoveBusy(t, res, worktreeBusyCommand)
	}
}

// The app is killed at every step of a making. The folder is then never answered as
// a worktree: a removal takes it away, and an ensure makes it again from the start,
// with its approved files and its submodules.
func TestAMakingCutOffAtAnyStepIsMadeAgain(t *testing.T) {
	patientRenames(t)
	fx := newWorktreeFixture(t)
	cleanTrashLinkSafely(t, fx.Root)
	gate := newCheckoutGate(t, fx)
	subRemote, subSeed, _ := newSubmoduleRemote(t, fx, "sub")
	wtWrite(t, filepath.Join(subSeed, ".gitattributes"), "*.slow filter=gate\n")
	wtWrite(t, filepath.Join(subSeed, "inner.slow"), "inner\n")
	wtMustGit(t, subSeed, "add", "-A")
	wtMustGit(t, subSeed, "commit", "-m", "a slow file")
	wtMustGit(t, subSeed, "push", "origin", "main")
	addSubmodule(t, fx, filepath.ToSlash(subRemote), wtMustGit(t, subSeed, "rev-parse", "HEAD"))
	allowLocalSubmoduleClones(t, fx)
	wtWrite(t, filepath.Join(fx.MainRepo, ".env.local"), "SECRET=1\n")

	for i, step := range []string{"checkout", "added", "seeded", "submodules", "done"} {
		t.Run(step, func(t *testing.T) {
			defer gate.open()
			cut := func(feature string) (worktreeEnsureRequest, resolvedWorktreePath) {
				req := fx.featureReq(feature+"-a1b2c3d4e5f"+string(rune('0'+i)), feature+"/"+step)
				req.CopyUntracked = []string{".env.local"}
				wt := resolvedReq(t, req)
				switch step {
				case "checkout":
					gate.close()
					killAppAt(t, req, "", gate.waitReached)
				case "submodules":
					killAppAt(t, req, "", func() {
						waitForFile(t, filepath.Join(wt.Abs, "zlast.txt"))
						gate.close()
						gate.waitReached()
					})
				default:
					killAppAt(t, req, step, nil)
				}
				if _, unfinished := unfinishedWorktreeAt(fx.MainRepo, wt); !unfinished {
					t.Fatal("the cut-off folder does not count as unfinished")
				}
				return req, wt
			}
			gitAtWork := step == "checkout" || step == "submodules"

			req, wt := cut("remade")
			if gitAtWork {
				// The next ensure ends the git that the killed app left.
				left := gitLeftAtWork(t, wt, makingMarkSuffix)
				go func() {
					for probeRecordedProcess(left) == processOurs {
						time.Sleep(20 * time.Millisecond)
					}
					gate.open()
				}()
			}
			res, err := ensureWorktree(context.Background(), req)
			if err != nil {
				t.Fatalf("the ensure after the cut: %v", err)
			}
			assertComplete(t, fx, res.Path)
			if !res.Created || res.Dirty || !slices.Equal(res.SeededNow, []string{".env.local"}) ||
				res.Submodules == nil || !res.Submodules.Initialised || len(res.Notes) == 0 {
				t.Fatalf("the worktree was not made again from the start: %+v (submodules %+v)", res, res.Submodules)
			}
			if _, err := os.Stat(filepath.Join(res.Path, "sub", "inner.slow")); err != nil {
				t.Fatal(err)
			}

			_, wt = cut("removed")
			if gitAtWork {
				assertBusyWithItsGit(t, fx, wt)
				endRecordedProcess(gitLeftAtWork(t, wt, makingMarkSuffix), time.Minute)
				gate.open()
			}
			assertRemoved(t, mustRemove(t, fx.removeReq(wt.Rel)), wt.Abs)
			assertNothingLeft(t, fx, wt)
		})
	}
	if stats := reapWorktreeTrash(fx.Root); len(trashEntryNames(t, fx.Root)) != 0 {
		t.Fatalf("the trash keeps %v (%+v)", trashEntryNames(t, fx.Root), stats)
	}
	// git's own count: one that was ended can leave an empty record.
	if n := worktreesLeft(t, fx); n != 5 {
		t.Fatalf("git has %d worktrees, want the 5 that were made", n)
	}
}

// A `git worktree add` that fails takes its record away first and the folder after it.
// Stopped in between, or kept from a file, it leaves a folder without a record. The main
// folder stands at another commit and has staged the very file that is somebody's here,
// so its index would say the wrong thing of both.
func TestAnUnfinishedFolderWithoutARecordIsMadeAgain(t *testing.T) {
	fx := newWorktreeFixture(t)
	cleanTrashLinkSafely(t, fx.Root)
	patientRenames(t)
	seed := filepath.Join(fx.Base, "seed")
	commitIn(t, seed, "later.txt")
	wtMustGit(t, seed, "push", "origin", "HEAD:"+fx.Default)
	wtMustGit(t, fx.MainRepo, "fetch", "origin")
	wtWrite(t, filepath.Join(fx.MainRepo, "notes.txt"), "the owner's\n")
	wtMustGit(t, fx.MainRepo, "add", "notes.txt")
	req := fx.featureReq("halfway-a1b2c3d4e5f6", "feature/halfway")
	wt := resolvedReq(t, req)
	withoutRecord := func() {
		t.Helper()
		killAppAt(t, req, "added", nil)
		if err := os.RemoveAll(unfinishedRecord(t, fx, wt)); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(wt.Abs, "later.txt")); err != nil {
			t.Fatalf("premise: the worktree is at a commit that the main folder does not have: %v", err)
		}
	}
	withoutRecord()
	wtWrite(t, filepath.Join(wt.Abs, "notes.txt"), "mine\n")
	refused := func(named string) {
		t.Helper()
		_, err := ensureWorktree(context.Background(), req)
		assertEnsureRule(t, err, ruleIncompleteKeepsWork)
		if !strings.Contains(err.Error(), "(1): "+named) {
			t.Fatalf("the refusal names other files than the one that is somebody's (%s): %v", named, err)
		}
		if err := os.Remove(filepath.Join(wt.Abs, named)); err != nil {
			t.Fatal(err)
		}
	}
	refused("notes.txt")

	// A file that comes between the look and the move goes back with the folder.
	setForTest(t, &worktreeRemoveAfterTrashRename, func(entry string) {
		wtWrite(t, filepath.Join(entry, "late.txt"), "late\n")
	})
	if _, err := ensureWorktree(context.Background(), req); err == nil || !strings.Contains(err.Error(), "late.txt") {
		t.Fatalf("err = %v, want it to name the file", err)
	}
	worktreeRemoveAfterTrashRename = func(string) {}
	refused("late.txt")
	if left := trashEntryNames(t, fx.Root); len(left) != 0 {
		t.Fatalf("the trash holds %v although the folder went back", left)
	}

	// The app is killed between the move and the look after it: nobody knows then what
	// came meanwhile, so the folder is kept.
	killAppAt(t, req, "moved", nil)
	kept := trashEntryNames(t, fx.Root)
	if len(kept) != 2 || kept[1] != kept[0]+trashHeldSuffix {
		t.Fatalf("the trash holds %v, want the folder and the marker that keeps it", kept)
	}
	res, err := ensureWorktree(context.Background(), req)
	if err != nil || !res.Created || res.Dirty {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	reapWorktreeTrash(fx.Root)
	if _, err := os.Stat(filepath.Join(trashDirOf(fx.Root), kept[0], "later.txt")); err != nil {
		t.Fatalf("the folder that nobody had looked at was deleted: %v", err)
	}
	assertRemoved(t, mustRemove(t, fx.removeReq(wt.Rel)), wt.Abs)

	withoutRecord()
	res, err = ensureWorktree(context.Background(), req)
	if err != nil || !res.Created || res.Dirty {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	assertNotUnfinished(t, fx, wt)
	reapWorktreeTrash(fx.Root)
	if left := trashEntryNames(t, fx.Root); !slices.Equal(left, kept) {
		t.Fatalf("the trash holds %v, want nothing of the last folder", left)
	}
}

func assertNotUnfinished(t *testing.T, fx wtFixture, wt resolvedWorktreePath) {
	t.Helper()
	if _, unfinished := unfinishedWorktreeAt(fx.MainRepo, wt); unfinished {
		t.Fatalf("%s still counts as unfinished", wt.Abs)
	}
}

// git dies with its process tree while the app lives: the same ensure takes away
// what it made, and keeps the branch.
func TestAnEnsureTakesAwayWhatItCouldNotFinish(t *testing.T) {
	patientRenames(t)
	fx := newWorktreeFixture(t)
	cleanTrashLinkSafely(t, fx.Root)
	gate := newCheckoutGate(t, fx)
	req := fx.ensureReq("feature/cut")
	wt := resolvedReq(t, req)

	t.Run("git is killed", func(t *testing.T) {
		gate.close()
		failed := make(chan error, 1)
		go func() { _, err := ensureWorktree(context.Background(), req); failed <- err }()
		gate.waitReached()
		mustComeTrue(t, "the mark names the git", func() bool {
			mark, _ := readWorktreeMark(wt, makingMarkSuffix)
			return mark.Git != nil
		})
		endRecordedProcess(gitLeftAtWork(t, wt, makingMarkSuffix), time.Minute)
		if err := <-failed; err == nil {
			t.Fatal("an ensure whose git was killed answered success")
		}
		assertNothingLeft(t, fx, wt)
	})
	t.Run("its own limit", func(t *testing.T) {
		setForTest(t, &worktreeWorkLimit, 8*time.Second)
		gate.close()
		if _, err := ensureWorktree(context.Background(), req); err == nil {
			t.Fatal("an ensure that ran out of its limit answered success")
		}
		assertNothingLeft(t, fx, wt)
	})
	gate.open()
	t.Run("a panic", func(t *testing.T) {
		setForTest(t, &worktreeMakingStep, func(string) { panic("a bug") })
		func() {
			defer func() {
				if recover() == nil {
					t.Error("the panic did not reach the command")
				}
			}()
			_, _ = ensureWorktree(context.Background(), req)
		}()
		assertNothingLeft(t, fx, wt)
	})
	if wtMustGit(t, fx.MainRepo, "rev-parse", "feature/cut") == "" {
		t.Fatal("the branch went too")
	}
	res, err := ensureWorktree(context.Background(), req)
	if err != nil || !res.Created {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	assertComplete(t, fx, res.Path)
}

// While git was still checking the files out, one of the commit that is cut short is
// its own unfinished write. A file that is not git's is somebody's.
func TestAMarkedFolderKeepsOnlyWhatIsSomebodys(t *testing.T) {
	fx := newWorktreeFixture(t)
	cleanTrashLinkSafely(t, fx.Root)
	newCheckoutGate(t, fx)
	// Not by ending a git, which can begin to take its record back before it is gone.
	req, wt, _ := fx.cutInCheckout(t, "x")
	wtWrite(t, filepath.Join(wt.Abs, "mine.txt"), "mine\n")

	_, err := ensureWorktree(context.Background(), req)
	assertEnsureRule(t, err, ruleIncompleteKeepsWork)
	if !strings.Contains(err.Error(), "mine.txt") || strings.Contains(err.Error(), "before.txt") {
		t.Fatalf("the refusal does not name what is somebody's, and only that: %v", err)
	}
	if review := unfinishedReview(t, fx, wt); review.Report == nil || !slices.Equal(review.Report.DirtySample, []string{"?? mine.txt"}) {
		t.Fatalf("the review says %+v (%q), want the one file", review.Report, review.Detail)
	}
	if res := mustRemove(t, fx.removeReq(wt.Rel)); !res.Kept || res.Removed {
		t.Fatalf("res = %+v, want the folder kept", res)
	}
	if raw, rerr := os.ReadFile(filepath.Join(wt.Abs, "mine.txt")); rerr != nil || string(raw) != "mine\n" {
		t.Fatalf("mine.txt = %q, %v", raw, rerr)
	}

	if err := os.Remove(filepath.Join(wt.Abs, "mine.txt")); err != nil {
		t.Fatal(err)
	}
	res, err := ensureWorktree(context.Background(), req)
	if err != nil || !res.Created {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	assertComplete(t, fx, res.Path)
}

// A file that comes between the look at an unfinished folder and its move into the
// trash is somebody's: the folder goes back.
func TestAnUnfinishedFolderWrittenToAtTheLastMomentIsPutBack(t *testing.T) {
	fx := newWorktreeFixture(t)
	cleanTrashLinkSafely(t, fx.Root)
	gate := newCheckoutGate(t, fx)
	req, wt := fx.olderHalf(t, gate, "late-a1b2c3d4e5f6", "feature/late")
	setForTest(t, &worktreeQuietAfter, 0)
	setForTest(t, &worktreeRemoveAfterTrashRename, func(entry string) {
		wtWrite(t, filepath.Join(entry, "late.txt"), "late\n")
	})
	assertThere := func() {
		t.Helper()
		if raw, err := os.ReadFile(filepath.Join(wt.Abs, "late.txt")); err != nil || string(raw) != "late\n" {
			t.Fatalf("late.txt = %q, %v", raw, err)
		}
		if err := os.Remove(filepath.Join(wt.Abs, "late.txt")); err != nil {
			t.Fatal(err)
		}
	}
	assertRemoveBusy(t, mustRemove(t, fx.removeReq(wt.Rel)), worktreeBusyChanging)
	assertThere()
	if _, err := ensureWorktree(context.Background(), req); err == nil || !strings.Contains(err.Error(), "late.txt") {
		t.Fatalf("err = %v, want it to name the file", err)
	}
	assertThere()
	worktreeRemoveAfterTrashRename = func(string) {}
	assertRemoved(t, mustRemove(t, fx.removeReq(wt.Rel)), wt.Abs)
	assertNothingLeft(t, fx, wt)
}

// A git that hangs after this app was killed holds its folder for the time that the
// work may take, and a removal then ends it.
func TestARemovalEndsAGitThatHadItsTime(t *testing.T) {
	fx := newWorktreeFixture(t)
	cleanTrashLinkSafely(t, fx.Root)
	gate := newCheckoutGate(t, fx)
	gate.close()
	req := fx.ensureReq("feature/hung")
	killAppAt(t, req, "", gate.waitReached)
	wt := resolvedReq(t, req)
	left := gitLeftAtWork(t, wt, makingMarkSuffix)
	mark, _ := readWorktreeMark(wt, makingMarkSuffix)
	mark.Since = time.Now().Add(-2 * worktreeWorkLimit)
	if err := writeWorktreeMark(wt, makingMarkSuffix, mark); err != nil {
		t.Fatal(err)
	}
	mustComeTrue(t, "the folder can be removed", func() bool { return mustRemove(t, fx.removeReq(wt.Rel)).Removed })
	if probeRecordedProcess(left) == processOurs {
		t.Fatal("the git still runs")
	}
	assertNothingLeft(t, fx, wt)
}

// ─── what an older version of the app left ──────────────────────────────────

// olderHalf leaves the folder an app without marks left when its git was killed in
// the checkout.
func (fx wtFixture) olderHalf(t *testing.T, gate checkoutGate, feature, branch string) (worktreeEnsureRequest, resolvedWorktreePath) {
	t.Helper()
	req := fx.featureReq(feature, branch)
	wt := resolvedReq(t, req)
	defer gate.open()
	adminDir := ""
	// git may have the time to take it away itself when its checkout is killed first.
	for try := 0; adminDir == ""; try++ {
		if try == 5 {
			t.Fatalf("premise: git keeps no record of %s", wt.Abs)
		}
		if err := os.RemoveAll(wt.Abs); err != nil {
			t.Fatal(err)
		}
		gate.close()
		cmd := exec.Command("git", "-C", fx.MainRepo, "worktree", "add", "--no-track", "-B", branch, wt.Abs, "origin/main")
		ownProcessGroup(cmd)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		gate.waitReached()
		token, err := processStartToken(cmd.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		endRecordedProcess(ledgerProcess{PID: cmd.Process.Pid, StartTime: token, PGID: processGroupOf(cmd.Process)}, time.Minute)
		<-done
		if adminDir, err = findAdminDirForPath(fx.MainRepo, wt.Abs); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Lstat(filepath.Join(adminDir, "index")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("premise: the record of a half-made worktree has an index (%v)", err)
	}
	if _, err := os.Lstat(filepath.Join(wt.Abs, "zlast.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("premise: the checkout got to its end (%v)", err)
	}
	return req, wt
}

func TestAnOlderHalfFolderIsMadeAgainOnlyWhenItIsNobodys(t *testing.T) {
	fx := newWorktreeFixture(t)
	cleanTrashLinkSafely(t, fx.Root)
	gate := newCheckoutGate(t, fx)
	setForTest(t, &worktreeQuietAfter, 0)
	ctx := context.Background()

	t.Run("untouched", func(t *testing.T) {
		req, wt := fx.olderHalf(t, gate, "untouched-a1b2c3d4e5f6", "feature/untouched")
		row := listedRow(t, fx, wt)
		if !row.Unfinished || row.Dirty {
			t.Fatalf("row = %+v, want an unfinished worktree and nothing about its files", row)
		}
		review := unfinishedReview(t, fx, wt)
		if review.Report == nil || review.Report.DirtyCount == nil || *review.Report.DirtyCount != 0 || !strings.Contains(review.Detail, "never finished") {
			t.Fatalf("the review says %+v (%q)", review.Report, review.Detail)
		}
		res, err := ensureWorktree(ctx, req)
		if err != nil || !res.Created || res.Dirty {
			t.Fatalf("res = %+v, err = %v", res, err)
		}
		assertComplete(t, fx, res.Path)
	})
	t.Run("removed", func(t *testing.T) {
		_, wt := fx.olderHalf(t, gate, "removed-a1b2c3d4e5f6", "feature/removed")
		assertRemoved(t, mustRemove(t, fx.removeReq(wt.Rel)), wt.Abs)
		assertNothingLeft(t, fx, wt)
	})
	t.Run("still being written", func(t *testing.T) {
		setForTest(t, &worktreeQuietAfter, time.Hour)
		req, wt := fx.olderHalf(t, gate, "fresh-a1b2c3d4e5f6", "feature/fresh")
		if _, err := os.Lstat(filepath.Join(unfinishedRecord(t, fx, wt), "index.lock")); err != nil {
			t.Fatalf("premise: %v", err)
		}
		_, err := ensureWorktree(ctx, req)
		assertEnsureRule(t, err, ruleStillInProgress)
		assertRemoveBusy(t, mustRemove(t, fx.removeReq(wt.Rel)), worktreeBusyCommand)
	})
	t.Run("gone from the disk", func(t *testing.T) {
		_, wt := fx.olderHalf(t, gate, wtTestOldFeatureFolder, "feature/gone")
		// What the killed git had started lets go of the folder a moment later.
		mustComeTrue(t, "the folder is gone", func() bool { return os.RemoveAll(filepath.Dir(wt.Abs)) == nil })
		res, err := ensureWorktree(ctx, fx.featureReq(wtTestNewFeatureFolder, "feature/gone"))
		if err != nil || !res.Created {
			t.Fatalf("the record of the folder that is gone still holds the branch: %+v, %v", res, err)
		}
		assertComplete(t, fx, res.Path)
	})

	for _, tc := range []struct {
		name  string
		touch func(t *testing.T, wt resolvedWorktreePath)
		names string
	}{
		{"an edited file", func(t *testing.T, wt resolvedWorktreePath) {
			wtWrite(t, filepath.Join(wt.Abs, "before.txt"), "edited\n")
		}, "before.txt"},
		{"an extra file", func(t *testing.T, wt resolvedWorktreePath) {
			wtWrite(t, filepath.Join(wt.Abs, "notes", "new.txt"), "new\n")
		}, "new.txt"},
		{"a commit", func(t *testing.T, wt resolvedWorktreePath) {
			made := wtMustGit(t, wt.Abs, "commit-tree", "-p", "HEAD", "-m", "work", "HEAD^{tree}")
			wtMustGit(t, wt.Abs, "update-ref", "HEAD", made)
		}, "a commit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, wt := fx.olderHalf(t, gate, strings.ReplaceAll(tc.name, " ", "-")+"-a1b2c3d4e5f6", "feature/"+strings.ReplaceAll(tc.name, " ", "-"))
			adminDir := unfinishedRecord(t, fx, wt)
			tc.touch(t, wt)
			_, err := ensureWorktree(ctx, req)
			assertEnsureRule(t, err, ruleIncompleteKeepsWork)
			if !strings.Contains(err.Error(), tc.names) || strings.Contains(err.Error(), "zlast.txt") {
				t.Fatalf("the refusal does not say what was found: %v", err)
			}
			if res := mustRemove(t, fx.removeReq(wt.Rel)); res.Removed {
				t.Fatalf("res = %+v, want the folder left", res)
			}
			if _, err := os.Lstat(filepath.Join(adminDir, "index")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("looking at the folder wrote an index into its record (%v)", err)
			}
		})
	}

	// Somebody's git wrote an index: a normal worktree, with today's answers.
	t.Run("an agent's own index", func(t *testing.T) {
		req, wt := fx.olderHalf(t, gate, "agent-a1b2c3d4e5f6", "feature/agent")
		adminDir := unfinishedRecord(t, fx, wt)
		_ = os.Remove(filepath.Join(adminDir, "index.lock"))
		if err := os.WriteFile(filepath.Join(adminDir, "locked"), []byte("initializing"), 0o644); err != nil {
			t.Fatal(err)
		}
		wtMustGit(t, wt.Abs, "add", "before.txt")
		res, err := ensureWorktree(ctx, req)
		if err != nil || res.Created || !res.Dirty {
			t.Fatalf("res = %+v, err = %v, want the worktree as it is", res, err)
		}
		if !slices.ContainsFunc(res.Notes, func(n string) bool { return strings.Contains(n, "lock") }) {
			t.Fatalf("notes = %q, want one about the lock that was left", res.Notes)
		}
	})
}

func unfinishedReview(t *testing.T, fx wtFixture, wt resolvedWorktreePath) worktreeRemoveResult {
	t.Helper()
	req := fx.removeReq(wt.Rel)
	req.ReportOnly = true
	return mustRemove(t, req)
}

func unfinishedRecord(t *testing.T, fx wtFixture, wt resolvedWorktreePath) string {
	t.Helper()
	adminDir, err := findAdminDirForPath(fx.MainRepo, wt.Abs)
	if err != nil || adminDir == "" {
		t.Fatalf("git has no record of %s (%v)", wt.Abs, err)
	}
	return adminDir
}

func listedRow(t *testing.T, fx wtFixture, wt resolvedWorktreePath) worktreeListEntry {
	t.Helper()
	listed, err := listWorktrees(context.Background(), worktreeListRequest{Root: fx.Root, MainRepos: []string{fx.MainRepo}})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range listed.Worktrees {
		if sameFolder(row.Path, wt.Abs) {
			return row
		}
	}
	t.Fatalf("the list has no row for %s: %+v", wt.Abs, listed.Worktrees)
	return worktreeListEntry{}
}

// A companion is a worktree like any other.
func TestACompanionThatWasCutOffIsMadeAgain(t *testing.T) {
	fx := newWorktreeFixture(t)
	cleanTrashLinkSafely(t, fx.Root)
	gate := newCheckoutGate(t, fx)
	lib := fx.ensureReq("")
	lib.Path, lib.Detach = fx.wtPath("lib"), true
	gate.close()
	killAppAt(t, lib, "", gate.waitReached)
	wt := resolvedReq(t, lib)
	endRecordedProcess(gitLeftAtWork(t, wt, makingMarkSuffix), time.Minute)
	gate.open()

	req := fx.ensureReq("feature/x")
	req.Companions = []worktreeCompanionSpec{{MainRepo: fx.MainRepo, Path: lib.Path, DefaultBranch: fx.Default, Remote: "origin"}}
	res, err := ensureWorktree(context.Background(), req)
	if err != nil || len(res.Companions) != 1 || !res.Companions[0].Created {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	assertComplete(t, fx, wt.Abs)
}

// An ensure that made nothing answers what is true of the submodules now, and runs
// no git command that goes through them, also when one is not there.
func TestEveryEnsureReportsTheSubmodules(t *testing.T) {
	nw := newNestedSubmoduleWorktree(t, "feature/sub")
	allowLocalSubmoduleClones(t, nw.fx)
	ensure := func() *worktreeSubmoduleResult {
		t.Helper()
		trace := filepath.Join(tempRootDir(t), "trace")
		t.Setenv("GIT_TRACE", trace)
		res, err := ensureWorktree(context.Background(), nw.fx.ensureReq("feature/sub"))
		t.Setenv("GIT_TRACE", "")
		if err != nil || res.Created || res.Submodules == nil || !res.Submodules.Present {
			t.Fatalf("res = %+v, err = %v", res, err)
		}
		if raw, err := os.ReadFile(trace); err != nil || strings.Contains(string(raw), "git-submodule") || strings.Contains(string(raw), "git submodule") {
			t.Fatalf("an ensure that made nothing ran a submodule command (%v):\n%s", err, raw)
		}
		return res.Submodules
	}
	if s := ensure(); !s.Initialised || s.Count != 2 || s.Reason != "" {
		t.Fatalf("submodules = %+v, want the two that are checked out", s)
	}
	wtMustGit(t, nw.sub, "submodule", "deinit", "-f", "inner")
	if s := ensure(); s.Initialised || s.Count != 1 || s.Reason != "failed" || s.Error != "1 of 2 submodules are not checked out" {
		t.Fatalf("submodules = %+v, want the one that is missing", s)
	}
	if entries, err := os.ReadDir(nw.inner); err != nil || len(entries) != 0 {
		t.Fatalf("the ensure checked the submodule out (%v, %v)", entries, err)
	}
	// A list that cannot be read is no answer about them.
	over, cancel := context.WithCancel(context.Background())
	cancel()
	req := nw.fx.ensureReq("feature/sub")
	if s := submodulesNow(over, resolvedReq(t, req), req); s.Initialised || s.Reason != "failed" || !strings.Contains(s.Error, "cannot be read") {
		t.Fatalf("submodules = %+v, want it to say that they cannot be read", s)
	}
	// A name for which the worktree has no submodule is not a missing one.
	wtWrite(t, filepath.Join(nw.path, ".gitmodules"), "[submodule \"none\"]\n\tpath = none\n\turl = ../none\n")
	if s := ensure(); s.Initialised || s.Count != 0 || s.Reason != "none_registered" || s.Error != "" {
		t.Fatalf("submodules = %+v, want none", s)
	}

	plain := newWorktreeFixture(t)
	for range 2 {
		if res, err := ensureWorktree(context.Background(), plain.ensureReq("feature/x")); err != nil || res.Submodules != nil {
			t.Fatalf("submodules = %+v, err = %v, want none for a repository without any", res.Submodules, err)
		}
	}
}

// A submodule whose checkout was cut off has a repository and a commit, and git's
// own status takes it for a checked-out one. No ensure does.
func TestASubmoduleThatWasCutOffIsNotReportedAsCheckedOut(t *testing.T) {
	fx := newWorktreeFixture(t)
	gate := newCheckoutGate(t, fx)
	subRemote, subSeed, _ := newSubmoduleRemote(t, fx, "sub")
	wtWrite(t, filepath.Join(subSeed, ".gitattributes"), "*.slow filter=gate\n")
	wtWrite(t, filepath.Join(subSeed, "inner.slow"), "inner\n")
	wtMustGit(t, subSeed, "add", "-A")
	wtMustGit(t, subSeed, "commit", "-m", "a slow file")
	wtMustGit(t, subSeed, "push", "origin", "main")
	addSubmodule(t, fx, filepath.ToSlash(subRemote), wtMustGit(t, subSeed, "rev-parse", "HEAD"))
	allowLocalSubmoduleClones(t, fx)
	req := fx.ensureReq("feature/sub")
	wt := resolvedReq(t, req)

	answered := ensureInBackground(context.Background(), req)
	waitForFile(t, filepath.Join(wt.Abs, "zlast.txt"))
	gate.close()
	gate.waitReached()
	endRecordedProcess(gitLeftAtWork(t, wt, makingMarkSuffix), time.Minute)
	gate.open()
	made := <-answered
	if made.err != nil || !made.res.Created {
		t.Fatalf("res = %+v, err = %v", made.res, made.err)
	}
	again, err := ensureWorktree(context.Background(), req)
	if err != nil || again.Created {
		t.Fatalf("res = %+v, err = %v", again, err)
	}
	for _, s := range []*worktreeSubmoduleResult{made.res.Submodules, again.Submodules} {
		if s == nil || !s.Present || s.Initialised || s.Count != 0 || s.Reason != "failed" {
			t.Fatalf("submodules = %+v, want one that is not checked out", s)
		}
	}
}
