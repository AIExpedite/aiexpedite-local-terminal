package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// savedSnapshotFixture is a worktree whose uncommitted work a removal saved,
// with the request that deletes that snapshot. folderBack puts the worktree
// folder back in place.
func savedSnapshotFixture(t *testing.T, branch string, folderBack bool) (wtFixture, worktreeSnapshotDeleteRequest) {
	t.Helper()
	fx, path := snapshotFixture(t, branch, nil, nil)
	wtWrite(t, filepath.Join(path, "README.md"), "edited\n")
	res := mustRemove(t, fx.snapshotReq())
	assertSnapshotted(t, fx, res, path)
	if folderBack {
		if _, err := ensureWorktree(context.Background(), fx.ensureReq(branch)); err != nil {
			t.Fatalf("ensure: %v", err)
		}
	}
	if _, err := os.Lstat(path); (err == nil) != folderBack {
		t.Fatalf("the worktree folder: %v, want it there: %v", err, folderBack)
	}
	return fx, worktreeSnapshotDeleteRequest{
		Root: fx.Root, MainRepo: fx.MainRepo, Path: fx.wtPath("demo"), Ref: res.SnapshotRef, Commit: res.SnapshotCommit,
	}
}

func sendSnapshotDelete(t *testing.T, req worktreeSnapshotDeleteRequest) (string, error) {
	t.Helper()
	args, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return runWorktreeDeviceCommand(context.Background(), commandMsg{Command: worktreeSnapshotDeleteCommand, Args: []string{string(args)}})
}

func mustSendSnapshotDelete(t *testing.T, req worktreeSnapshotDeleteRequest) worktreeSnapshotDeleteResult {
	t.Helper()
	out, err := sendSnapshotDelete(t, req)
	if err != nil {
		t.Fatalf("%s: %v", worktreeSnapshotDeleteCommand, err)
	}
	var res worktreeSnapshotDeleteResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("answer %q: %v", out, err)
	}
	return res
}

// everyRefOf is every ref of the main repository.
func everyRefOf(t *testing.T, fx wtFixture) []string {
	t.Helper()
	return nonEmptyLines(wtMustGit(t, fx.MainRepo, "for-each-ref", "--format=%(refname) %(objectname) %(symref)"))
}

func withoutRef(refs []string, ref string) []string {
	return slices.DeleteFunc(slices.Clone(refs), func(line string) bool { return strings.HasPrefix(line, ref+" ") })
}

func assertRefs(t *testing.T, fx wtFixture, want []string) {
	t.Helper()
	if got := everyRefOf(t, fx); !slices.Equal(got, want) {
		t.Fatalf("refs:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// What each request answers and what is left of the refs, with the worktree
// folder gone, as it normally is, and with it there again.
func TestSnapshotDeleteAnswers(t *testing.T) {
	for _, folderBack := range []bool{false, true} {
		t.Run(fmt.Sprintf("folder there=%v", folderBack), func(t *testing.T) {
			fx, req := savedSnapshotFixture(t, "feature/snapshot-delete", folderBack)
			// Everything else a wrong delete could take: an older snapshot of the
			// same folder at the same commit, a rescue branch and a stash.
			older := req.Ref[:strings.LastIndex(req.Ref, "/")+1] + "20200101T000000.000Z"
			for _, ref := range []string{older, "refs/heads/" + fx.rescueRef(), "refs/stash"} {
				wtMustGit(t, fx.MainRepo, "update-ref", ref, req.Commit)
			}
			all := everyRefOf(t, fx)
			send := func(change func(*worktreeSnapshotDeleteRequest), want worktreeSnapshotDeleteResult, refs []string) {
				t.Helper()
				sent := req
				change(&sent)
				want.Ref = sent.Ref
				if got := mustSendSnapshotDelete(t, sent); got != want {
					t.Fatalf("answer = %+v, want %+v", got, want)
				}
				assertRefs(t, fx, refs)
			}

			send(func(r *worktreeSnapshotDeleteRequest) { r.Commit = wtMustGit(t, fx.MainRepo, "rev-parse", "HEAD") },
				worktreeSnapshotDeleteResult{Found: true}, all)
			send(func(r *worktreeSnapshotDeleteRequest) { r.DryRun = true },
				worktreeSnapshotDeleteResult{Found: true, Matched: true, DryRun: true}, all)
			send(func(r *worktreeSnapshotDeleteRequest) { r.Ref = strings.Replace(older, "2020", "2019", 1) },
				worktreeSnapshotDeleteResult{}, all)

			left := withoutRef(all, req.Ref)
			if len(left) != len(all)-1 {
				t.Fatalf("refs = %v, want one %s", all, req.Ref)
			}
			send(func(*worktreeSnapshotDeleteRequest) {}, worktreeSnapshotDeleteResult{Found: true, Matched: true, Deleted: true}, left)
			send(func(*worktreeSnapshotDeleteRequest) {}, worktreeSnapshotDeleteResult{}, left)
		})
	}
}

// A ref that is packed is deleted too.
func TestSnapshotDeleteOfAPackedRef(t *testing.T) {
	fx, req := savedSnapshotFixture(t, "feature/snapshot-delete-packed", false)
	wtMustGit(t, fx.MainRepo, "pack-refs", "--all")
	all := everyRefOf(t, fx)
	if res := mustSendSnapshotDelete(t, req); !res.Deleted {
		t.Fatalf("res = %+v, want it deleted", res)
	}
	assertRefs(t, fx, withoutRef(all, req.Ref))
}

// Contract pin: the field names and rule words terminal-service reads, every
// boolean sent whatever its value. The literals ARE the assertion.
func TestSnapshotDeleteOnTheWire(t *testing.T) {
	fx, req := savedSnapshotFixture(t, "feature/snapshot-delete-wire", false)
	send := func(fields map[string]any) (string, error) {
		args, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		return runWorktreeDeviceCommand(context.Background(), commandMsg{Command: "__worktree_snapshot_delete__", Args: []string{string(args)}})
	}
	fields := map[string]any{
		"root": fx.Root, "mainRepo": fx.MainRepo, "path": fx.wtPath("demo"), "ref": req.Ref, "commit": req.Commit, "dryRun": true,
	}
	for _, want := range []string{
		`{"deleted":false,"dryRun":true,"found":true,"matched":true,"ref":"` + req.Ref + `"}`,
		`{"deleted":true,"dryRun":false,"found":true,"matched":true,"ref":"` + req.Ref + `"}`,
		`{"deleted":false,"dryRun":false,"found":false,"matched":false,"ref":"` + req.Ref + `"}`,
	} {
		if out, err := send(fields); err != nil || out != want {
			t.Fatalf("answer %s (%v), want %s", out, err, want)
		}
		fields["dryRun"] = false
	}
	fields["commit"] = "HEAD"
	if _, err := send(fields); err == nil ||
		!strings.HasPrefix(err.Error(), "__worktree_snapshot_delete__: path policy refused (snapshot_commit_invalid): ") {
		t.Fatalf("err = %v", err)
	}
	fields["ref"] = "refs/stash"
	if _, err := send(fields); err == nil ||
		!strings.HasPrefix(err.Error(), "__worktree_snapshot_delete__: path policy refused (snapshot_ref_outside_feature): ") {
		t.Fatalf("err = %v", err)
	}
}

// A request that names any other ref, or a commit that is not a full id, is
// refused by its rule, and no ref moves.
func TestSnapshotDeleteRefusesWhatItCannotProve(t *testing.T) {
	fx, req := savedSnapshotFixture(t, "feature/snapshot-delete-refused", false)
	stamp := req.Ref[strings.LastIndex(req.Ref, "/")+1:]
	prefix := strings.TrimSuffix(req.Ref, stamp)
	otherFeature := "refs/aix/snapshots/other-0123456789ab/demo" + wtTestRepoDiscriminator + "/" + stamp
	otherRepo := "refs/aix/snapshots/" + wtTestFeatureFolder + "/demo-ffffff/" + stamp
	for _, ref := range []string{otherFeature, otherRepo, "refs/stash", "refs/heads/" + fx.rescueRef(), prefix + "20200101T000000Z"} {
		wtMustGit(t, fx.MainRepo, "update-ref", ref, req.Commit)
	}
	wtMustGit(t, fx.MainRepo, "update-ref", "refs/heads/main", req.Commit)
	all := everyRefOf(t, fx)

	refuse := func(change func(*worktreeSnapshotDeleteRequest), rule string) {
		t.Helper()
		sent := req
		change(&sent)
		out, err := sendSnapshotDelete(t, sent)
		if err == nil || !strings.Contains(err.Error(), "path policy refused ("+rule+"): ") {
			t.Fatalf("%+v answered %q, %v, want a refusal by %s", sent, out, err, rule)
		}
		assertRefs(t, fx, all)
	}
	for _, ref := range []string{
		otherFeature, otherRepo, "refs/stash", "refs/heads/main", "refs/heads/" + fx.rescueRef(), "HEAD", "",
		prefix, strings.TrimSuffix(prefix, "/"),
		prefix + "20200101T000000Z", prefix + "20200101T000000.0000Z", prefix + "20200101t000000.000z",
		prefix + "x" + stamp, req.Ref + "x", req.Ref + "/x", req.Ref + " ", " " + req.Ref, req.Ref + "\n", req.Ref + "^2",
		prefix + "*", strings.ToUpper(req.Ref), strings.TrimPrefix(req.Ref, "refs/"),
		prefix + "../demo-ffffff/" + stamp,
	} {
		refuse(func(r *worktreeSnapshotDeleteRequest) { r.Ref = ref }, ruleSnapshotRefOutsideFeature)
	}
	for _, commit := range []string{
		"", "HEAD", req.Commit[:12], strings.ToUpper("abcdef") + req.Commit[6:], req.Commit + "\n", req.Commit + "00", req.Ref,
	} {
		refuse(func(r *worktreeSnapshotDeleteRequest) { r.Commit = commit }, ruleSnapshotCommitInvalid)
	}
	refuse(func(r *worktreeSnapshotDeleteRequest) { r.Path = "aixwt/" + wtTestFeatureFolder }, rulePathSegmentCount)
	refuse(func(r *worktreeSnapshotDeleteRequest) { r.MainRepo = filepath.Join(fx.Root, "nowhere") }, ruleMainRepoNotCheckout)
}

// The prefix is the one a snapshot is saved under, a repository folder git
// cannot name as it is included.
func TestSnapshotDeleteTakesTheRefOfADotFolder(t *testing.T) {
	wt := resolvedWorktreePath{FeatureFolder: wtTestFeatureFolder, RepoFolder: ".github-7b3c91"}
	if err := checkSnapshotRefOf(wt, "refs/aix/snapshots/"+wtTestFeatureFolder+"/github-7b3c91/20270101T000000.000Z"); err != nil {
		t.Fatal(err)
	}
}

// failSnapshotGit makes git's sub command fail with err and not run.
func failSnapshotGit(t *testing.T, sub string, err error) {
	t.Helper()
	stubSnapshotGit(t, func(args []string, run func() (string, string, error)) (string, string, error) {
		if slices.Contains(args, sub) {
			return "", "", err
		}
		return run()
	})
}

// `found: false` is recorded as "already gone", so a read that failed never
// answers it, whatever git said, and nothing is deleted after one.
func TestSnapshotDeleteFailedGitCallIsACommandError(t *testing.T) {
	fx, req := savedSnapshotFixture(t, "feature/snapshot-delete-failed", false)
	all := everyRefOf(t, fx)
	for _, tc := range []struct {
		name, sub string
		err       error
	}{
		{"the read is killed at its deadline", "for-each-ref", &wtGitError{Err: errors.New("exit status 1"), TimedOut: true}},
		{"the read fails without a word", "for-each-ref", &wtGitError{Err: errors.New("exit status 1")}},
		{"the delete fails", "update-ref", &wtGitError{Err: errors.New("exit status 128"), Stderr: "fatal: cannot lock ref"}},
		{"the delete is killed at its deadline", "update-ref", &wtGitError{Err: errors.New("exit status 1"), TimedOut: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failSnapshotGit(t, tc.sub, tc.err)
			out, err := sendSnapshotDelete(t, req)
			if err == nil || out != "" || strings.Contains(err.Error(), "path policy refused") {
				t.Fatalf("answered %q, %v, want a command error", out, err)
			}
			assertRefs(t, fx, all)
		})
	}
	t.Run("the command's own time is over", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if res, err := deleteWorktreeSnapshot(ctx, req); err == nil || !wtGitTimedOut(err) {
			t.Fatalf("res = %+v, %v, want a git call that ran out of time", res, err)
		}
		assertRefs(t, fx, all)
	})
}

// git answers for a ref it cannot read as if it were not there, with exit code 0:
// with a warning for a damaged ref file, without a word for a folder it may not
// open, and, left to find the repository itself, from the enclosing one when this
// one's HEAD is damaged.
func TestSnapshotDeleteOfARefGitCannotReadIsACommandError(t *testing.T) {
	fx, req := savedSnapshotFixture(t, "feature/snapshot-delete-unreadable", false)
	gitDir := filepath.Join(fx.MainRepo, ".git")
	file := filepath.Join(gitDir, filepath.FromSlash(req.Ref))
	refuse := func(t *testing.T) {
		t.Helper()
		if out, err := sendSnapshotDelete(t, req); err == nil || strings.Contains(err.Error(), "path policy refused") {
			t.Fatalf("answered %q, %v, want a command error", out, err)
		}
	}
	emptied := func(t *testing.T, path string) {
		t.Helper()
		was, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		wtWrite(t, path, "")
		t.Cleanup(func() { wtWrite(t, path, string(was)) })
	}
	t.Run("a damaged ref file", func(t *testing.T) {
		emptied(t, file)
		refuse(t)
	})
	t.Run("a folder git may not open", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("no folder is closed to this user by its mode")
		}
		if err := os.Chmod(filepath.Dir(file), 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(filepath.Dir(file), 0o755) })
		refuse(t)
	})
	walkedPast := func(t *testing.T) {
		wtMustGit(t, fx.Root, "init", "-q")
		t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(fx.Root, ".git")) })
		emptied(t, filepath.Join(gitDir, "HEAD"))
		if top := wtMustGit(t, fx.MainRepo, "rev-parse", "--show-toplevel"); filepath.Base(top) == filepath.Base(fx.MainRepo) {
			t.Fatalf("git still reads %s", top)
		}
		refuse(t)
	}
	t.Run("a repository git walks past", walkedPast)
	// The ref has no file of its own then. This subtest comes last: it stays packed.
	t.Run("a repository git walks past, with its refs packed", func(t *testing.T) {
		wtMustGit(t, fx.MainRepo, "pack-refs", "--all")
		if _, err := os.Lstat(file); err == nil {
			t.Fatalf("%s is still there", file)
		}
		walkedPast(t)
	})
	if res := mustSendSnapshotDelete(t, req); !res.Deleted {
		t.Fatalf("res = %+v, want the snapshot still there to delete", res)
	}
}

// The ref moved after it was read: git refuses, and the new commit keeps its
// name.
func TestSnapshotDeleteOfARefThatMovesMeanwhile(t *testing.T) {
	fx, req := savedSnapshotFixture(t, "feature/snapshot-delete-moved", false)
	moved := wtMustGit(t, fx.MainRepo, "rev-parse", "HEAD")
	stubSnapshotGit(t, func(args []string, run func() (string, string, error)) (string, string, error) {
		if slices.Contains(args, "update-ref") {
			wtMustGit(t, fx.MainRepo, "update-ref", req.Ref, moved)
		}
		return run()
	})
	if out, err := sendSnapshotDelete(t, req); err == nil {
		t.Fatalf("answered %q, want a command error", out)
	}
	if got := wtMustGit(t, fx.MainRepo, "rev-parse", "--verify", req.Ref); got != moved {
		t.Fatalf("%s is at %s, want %s", req.Ref, got, moved)
	}
}

// A ref under the folder's prefix that only names a branch: plain
// `update-ref -d` would delete the branch.
func TestSnapshotDeleteNeverFollowsARefToAnother(t *testing.T) {
	fx, req := savedSnapshotFixture(t, "feature/snapshot-delete-symref", false)
	wtMustGit(t, fx.MainRepo, "update-ref", "refs/heads/keep", req.Commit)
	wtMustGit(t, fx.MainRepo, "symbolic-ref", req.Ref, "refs/heads/keep")
	all := everyRefOf(t, fx)
	if res := mustSendSnapshotDelete(t, req); !res.Deleted {
		t.Fatalf("res = %+v, want the ref itself deleted", res)
	}
	assertRefs(t, fx, withoutRef(all, req.Ref))
}
