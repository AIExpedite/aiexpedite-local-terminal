// File: worktree_ensure_turn_test.go
// -----------------------------------------------------------------------------
// One ensure at a time on a worktree, and an answer in time
// (worktree_ensure_turn.go).
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type ensureAnswer struct {
	res worktreeEnsureResult
	err error
}

func ensureInBackground(ctx context.Context, req worktreeEnsureRequest) <-chan ensureAnswer {
	answered := make(chan ensureAnswer, 1)
	go func() {
		res, err := ensureWorktree(ctx, req)
		answered <- ensureAnswer{res, err}
	}()
	return answered
}

// assertAnswersInTime runs an ensure as a command with this much time, which must
// answer still_in_progress before it is over.
func assertAnswersInTime(t *testing.T, req worktreeEnsureRequest, limit time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	_, err := ensureWorktree(ctx, req)
	if ctx.Err() != nil {
		t.Fatalf("the ensure answered after its command's deadline (err: %v)", err)
	}
	assertEnsureRule(t, err, ruleStillInProgress)
}

// A checkout that takes longer than the command goes on: the command answers in
// time, and a later ensure answers the worktree, which was made once.
func TestACheckoutLongerThanItsCommandIsMadeOnce(t *testing.T) {
	fx := newWorktreeFixture(t)
	cleanTrashLinkSafely(t, fx.Root)
	gate := newCheckoutGate(t, fx)
	wtWrite(t, fx.MainRepo+"/.env.local", "SECRET=1\n")
	wtMustGit(t, fx.MainRepo, "branch", "old", "main")
	req := fx.ensureReq("feature/slow")
	req.CopyUntracked = []string{".env.local"}
	wt := resolvedReq(t, req)

	var answer ensureAnswer
	adds := gitCommandsRun(t, "worktree", func() {
		gate.close()
		assertAnswersInTime(t, req, 20*time.Second)
		gate.waitReached()
		if n := worktreeTurnsUnanswered(); n != 1 {
			t.Fatalf("%d ensures count as going on after their answer, want 1", n)
		}
		assertBusyWithItsGit(t, fx, wt)
		if !listedRow(t, fx, wt).Unfinished {
			t.Fatal("the list takes the worktree for a finished one")
		}
		if review := unfinishedReview(t, fx, wt); review.Report == nil || review.Report.DirtyCount != nil || !strings.Contains(review.Detail, "is making") {
			t.Fatalf("the review says %+v (%q)", review.Report, review.Detail)
		}
		began := time.Now()
		assertAnswersInTime(t, req, 2*time.Second)
		if took := time.Since(began); took < time.Second {
			t.Fatalf("the second ensure did not wait for the first (%s)", took)
		}

		// Another worktree of the repository does not wait.
		other, err := ensureWorktree(context.Background(), fx.featureReq(wtTestAnotherFeatureFolder, "old"))
		if err != nil || !other.Created {
			t.Fatalf("another worktree: %+v, %v", other, err)
		}

		joined := ensureInBackground(context.Background(), req)
		gate.open()
		answer = <-joined
	})
	if answer.err != nil {
		t.Fatal(answer.err)
	}
	// The command that made it was never told, so this one says it.
	if !answer.res.Created || answer.res.Dirty || len(answer.res.SeededNow) != 1 {
		t.Fatalf("res = %+v, want the worktree that was made", answer.res)
	}
	assertComplete(t, fx, answer.res.Path)
	made := 0
	for _, command := range adds {
		if strings.HasPrefix(command, "add ") && strings.Contains(command, "feature/slow") {
			made++
		}
	}
	if made != 1 {
		t.Fatalf("the worktree was made %d times: %q", made, adds)
	}
	if n := worktreeTurnsUnanswered(); n != 0 {
		t.Fatalf("%d ensures still count as going on", n)
	}
}

func TestTenEnsuresMakeOneWorktree(t *testing.T) {
	fx := newWorktreeFixture(t)
	gate := newCheckoutGate(t, fx)
	req := fx.ensureReq("feature/ten")
	gate.close()
	answers := []<-chan ensureAnswer{ensureInBackground(context.Background(), req)}
	gate.waitReached()
	for range 9 {
		answers = append(answers, ensureInBackground(context.Background(), req))
	}
	// Long enough for an ensure that waits for nothing to have answered.
	time.Sleep(5 * time.Second)
	for _, answered := range answers {
		if len(answered) != 0 {
			t.Fatalf("an ensure answered while the worktree was being made: %+v", <-answered)
		}
	}
	gate.open()
	created := 0
	for _, answered := range answers {
		answer := <-answered
		if answer.err != nil || answer.res.Dirty || !answer.res.Registered {
			t.Fatalf("res = %+v, err = %v", answer.res, answer.err)
		}
		if answer.res.Created {
			created++
		}
	}
	if created != 1 {
		t.Fatalf("%d ensures say that they made the worktree, want 1", created)
	}
	assertComplete(t, fx, resolvedReq(t, req).Abs)
}

// Two worktrees that name each other as a companion do not wait for each other for
// ever: one of them answers without its companion, and the other then gets at its own.
func TestTwoWorktreesThatAreEachOthersCompanionBothAnswer(t *testing.T) {
	fx := newWorktreeFixture(t)
	gate := newCheckoutGate(t, fx)
	one, two := fx.ensureReq("feature/one"), fx.featureReq(wtTestAnotherFeatureFolder, "feature/two")
	companion := func(req worktreeEnsureRequest) []worktreeCompanionSpec {
		return []worktreeCompanionSpec{{MainRepo: fx.MainRepo, Path: filepath.ToSlash(req.Path), DefaultBranch: fx.Default, Remote: "origin"}}
	}
	one.Companions, two.Companions = companion(two), companion(one)

	gate.close()
	answers := []<-chan ensureAnswer{ensureInBackground(context.Background(), one), ensureInBackground(context.Background(), two)}
	mustComeTrue(t, "each has its own folder", func() bool {
		return worktreeAtWork(resolvedReq(t, one)) && worktreeAtWork(resolvedReq(t, two))
	})
	gate.open()
	without := 0
	for _, answered := range answers {
		select {
		case answer := <-answered:
			if answer.err != nil || !answer.res.Created || len(answer.res.Companions) != 1 {
				t.Fatalf("res = %+v, err = %v", answer.res, answer.err)
			}
			if c := answer.res.Companions[0]; c.Reason == ruleStillInProgress {
				without++
			} else if c.Error != "" {
				t.Fatalf("companion = %+v", c)
			}
		case <-time.After(2 * time.Minute):
			t.Fatal("the two wait for each other")
		}
	}
	if without != 1 {
		t.Fatalf("%d of the two answered without their companion, want 1", without)
	}
}

// The reset of a regenerated branch goes on past its command, and an ensure that
// arrives in the middle of it does not take the files it moves for uncommitted work.
func TestAnEnsureInTheMiddleOfAResetWaitsForIt(t *testing.T) {
	for _, tc := range []struct {
		name string
		// interrupt leaves a reset at work that no command waits for.
		interrupt func(t *testing.T, fx wtFixture, gate checkoutGate)
		told      bool
	}{
		{"its command has answered", func(t *testing.T, fx wtFixture, gate checkoutGate) {
			ctx, cancel := context.WithCancel(context.Background())
			answered := ensureInBackground(ctx, fx.resetReq())
			gate.waitReached()
			cancel()
			assertEnsureRule(t, (<-answered).err, ruleStillInProgress)
		}, true},
		{"the app was killed", func(t *testing.T, fx wtFixture, gate checkoutGate) {
			killAppAt(t, fx.resetReq(), "", gate.waitReached)
			gitLeftAtWork(t, resolvedReq(t, fx.resetReq()), resetMarkSuffix)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newWorktreeFixture(t)
			path, oldTip, _ := fx.regenerated(t)
			gate := newCheckoutGate(t, fx)
			target := wtMustGit(t, fx.MainRepo, "rev-parse", "origin/main")
			wtMustGit(t, fx.Base+"/seed", "push", "--force", "origin", "main:refs/heads/"+resetTestBranch)
			gate.close()
			tc.interrupt(t, fx, gate)
			wt := resolvedReq(t, fx.resetReq())
			assertAnswersInTime(t, fx.resetReq(), 2*time.Second)
			assertBusyWithItsGit(t, fx, wt)

			joined := ensureInBackground(context.Background(), fx.resetReq())
			gate.open()
			answer := <-joined
			if answer.err != nil || answer.res.Dirty || answer.res.Created {
				t.Fatalf("res = %+v, err = %v", answer.res, answer.err)
			}
			if tc.told && (!answer.res.BranchReset || answer.res.RescueBranch == "") {
				t.Fatalf("res = %+v, want the reset that no command was told of", answer.res)
			}
			if head := wtMustGit(t, path, "rev-parse", "HEAD"); head != target {
				t.Fatalf("HEAD = %s, want %s", head, target)
			}
			if saved := wtMustGit(t, fx.MainRepo, "rev-parse", fx.rescueRef()); saved != oldTip {
				t.Fatalf("the old tip was saved as %s, want %s", saved, oldTip)
			}
			assertComplete(t, fx, path)
		})
	}
}

// An ensure whose work failed after its command had answered is not lost: the next
// one says why, while it is at it again.
func TestAnUntoldFailureIsToldByTheNextEnsure(t *testing.T) {
	fx := newWorktreeFixture(t)
	cleanTrashLinkSafely(t, fx.Root)
	gate := newCheckoutGate(t, fx)
	setForTest(t, &worktreeWorkLimit, 12*time.Second)
	req := fx.ensureReq("feature/never")
	gate.close()
	ctx, cancel := context.WithCancel(context.Background())
	answered := ensureInBackground(ctx, req)
	gate.waitReached()
	cancel()
	assertEnsureRule(t, (<-answered).err, ruleStillInProgress)
	mustComeTrue(t, "the work has run out of its limit", func() bool { return worktreeTurnsUnanswered() == 0 })
	assertNothingLeft(t, fx, resolvedReq(t, req))

	gate.close()
	ctx, cancel = context.WithCancel(context.Background())
	answered = ensureInBackground(ctx, req)
	gate.waitReached()
	cancel()
	err := (<-answered).err
	assertEnsureRule(t, err, ruleStillInProgress)
	if !strings.Contains(err.Error(), "the attempt before this one failed") {
		t.Fatalf("err = %v, want it to say that the attempt before failed", err)
	}
	gate.open()
	mustComeTrue(t, "the work has ended", func() bool { return worktreeTurnsUnanswered() == 0 })
}
