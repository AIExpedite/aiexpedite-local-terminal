// File: git_process_test.go

package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestGitProbe(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want processProbeResult
	}{
		{"git", nil, processOurs},
		{"Git.EXE", nil, processOurs},
		{"bash.exe", nil, processGone},
		{"git-credential-manager", nil, processGone},
		{"", nil, processUnknown},
		{"git", errors.New("not read"), processUnknown},
	} {
		if got := gitProbe(tc.name, tc.err); got != tc.want {
			t.Errorf("gitProbe(%q, %v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
}

// A mark can name a process that runs another program than git. It is not ended and not
// waited for: the ensure and the removal do what they do for a git that is gone.
func TestAMarkedProcessThatIsNoGitIsLeftAlone(t *testing.T) {
	if unsupportedIdentityPlatform() {
		t.Skip("no start-time reader on this platform")
	}
	program := func(t *testing.T) ledgerProcess {
		child, _ := startLedgerChild(t, "grok-smoke-hang")
		return recordedProcess(t, child.Process)
	}
	runs := func(t *testing.T, rec ledgerProcess) {
		t.Helper()
		time.Sleep(200 * time.Millisecond)
		if got := probeRecordedProcess(rec); got != processOurs {
			t.Fatalf("the program was ended (%v)", got)
		}
	}
	// named is the mark as it is on disk, with rec as its git, begun this long ago.
	named := func(t *testing.T, wt resolvedWorktreePath, suffix string, mark worktreeMark, rec ledgerProcess, ago time.Duration) {
		mark.Since, mark.GitSince = time.Now().Add(-ago), time.Now().Add(-ago)
		mark.Git, mark.GitBoot = &rec, readOSBootStamp()
		mustDo(t, writeWorktreeMark(wt, suffix, mark))
	}
	t.Run("by itself", func(t *testing.T) {
		rec := program(t)
		if got := probeRecordedGit(rec); got != processGone {
			t.Errorf("probe = %v, want gone", got)
		}
		if got := endRecordedGit(rec, time.Second); got != processGone {
			t.Errorf("end = %v, want gone", got)
		}
		runs(t, rec)
	})
	unfinished := func(t *testing.T, rec ledgerProcess, ago time.Duration) (wtFixture, worktreeEnsureRequest, resolvedWorktreePath) {
		fx := newWorktreeFixture(t)
		cleanTrashLinkSafely(t, fx.Root)
		req := fx.ensureReq("feature/marked")
		_, err := ensureWorktree(context.Background(), req)
		mustDo(t, err)
		wt := resolvedReq(t, req)
		leaveMark(t, fx, wt)
		mark, _ := readWorktreeMark(wt, makingMarkSuffix)
		named(t, wt, makingMarkSuffix, mark, rec, ago)
		return fx, req, wt
	}
	t.Run("an ensure makes the worktree again", func(t *testing.T) {
		rec := program(t)
		_, req, _ := unfinished(t, rec, time.Second)
		res, err := ensureWorktree(context.Background(), req)
		if err != nil || !res.Created {
			t.Fatalf("res = %+v, err = %v, want it made again", res, err)
		}
		if dirty := wtMustGit(t, res.Path, "status", "--porcelain"); dirty != "" {
			t.Errorf("the new worktree is not clean:\n%s", dirty)
		}
		runs(t, rec)
	})
	for name, ago := range map[string]time.Duration{"soon after": time.Second, "after its time": 2 * worktreeWorkLimit} {
		t.Run("a removal "+name, func(t *testing.T) {
			rec := program(t)
			fx, _, wt := unfinished(t, rec, ago)
			assertRemoved(t, mustRemove(t, fx.removeReq(wt.Rel)), wt.Abs)
			runs(t, rec)
		})
	}
	t.Run("a reset is not waited for", func(t *testing.T) {
		fx, created := busyFixture(t, "feature/reset")
		req := fx.ensureReq("feature/reset")
		rec := program(t)
		named(t, resolvedReq(t, req), resetMarkSuffix, worktreeMark{}, rec, time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		res, err := ensureWorktree(ctx, req)
		if err != nil || res.Created || res.Path != created.Path {
			t.Fatalf("res = %+v, err = %v, want the worktree as it is", res, err)
		}
		runs(t, rec)
	})
}
