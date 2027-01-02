package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The two proofs of worktree_remove_proofs.go, driven through the real
// removeWorktree against real git repositories. Every "kept" case below was a
// silent loss before: the folder and its admin record were deleted and the
// work went with them.

// ─── fixtures ───────────────────────────────────────────────────────────────

// newSubmoduleRemote builds a bare repository with one commit, standing in for
// a submodule's own origin, and returns it with its seed clone and that commit.
func newSubmoduleRemote(t *testing.T, fx wtFixture, name string) (remote, seed, head string) {
	t.Helper()
	remote = filepath.Join(fx.Base, name+".git")
	wtMustGit(t, fx.Base, "init", "--bare", "--initial-branch=main", remote)
	seed = filepath.Join(fx.Base, name+"-seed")
	wtMustGit(t, fx.Base, "init", "--initial-branch=main", seed)
	wtConfigRepo(t, seed)
	wtWrite(t, filepath.Join(seed, name+".txt"), "from "+name+"\n")
	wtMustGit(t, seed, "add", "-A")
	wtMustGit(t, seed, "commit", "-m", name+" initial")
	wtMustGit(t, seed, "remote", "add", "origin", remote)
	wtMustGit(t, seed, "push", "-u", "origin", "main")
	return remote, seed, wtMustGit(t, seed, "rev-parse", "HEAD")
}

// allowLocalSubmoduleClones is the owner's own global setting the submodule
// fixtures need (see TestEnsureInitialisesSubmodulesInANewWorktree): HOME is
// sandboxed for the whole test binary, so this never reaches a real config.
func allowLocalSubmoduleClones(t *testing.T, fx wtFixture) {
	t.Helper()
	wtMustGit(t, fx.Base, "config", "--global", "protocol.file.allow", "always")
	t.Cleanup(func() {
		_, _ = wtGit(context.Background(), fx.Base, "config", "--global", "--unset", "protocol.file.allow")
	})
}

// submoduleWorktree is a platform worktree whose repository has one submodule
// at `sub`, checked out by ensure exactly as the desktop app does it.
type submoduleWorktree struct {
	fx        wtFixture
	path      string // the worktree
	sub       string // the submodule's files inside it
	subRemote string
	subSeed   string
}

// newSubmoduleWorktree copies the layout buildSubmoduleWorktree makes, built
// once per test binary (worktree_submodule_fixture_test.go).
func newSubmoduleWorktree(t *testing.T, branch string) submoduleWorktree {
	t.Helper()
	fx, path := wtSubmoduleTemplate.copyFor(t, branch, func(t *testing.T, fx wtFixture, branch string) string {
		return buildSubmoduleWorktree(t, fx, branch).path
	})
	return submoduleWorktree{fx: fx, path: path, sub: filepath.Join(path, "sub"),
		subRemote: filepath.Join(fx.Base, "sub.git"), subSeed: filepath.Join(fx.Base, "sub-seed")}
}

// buildSubmoduleWorktree makes the layout with git and ensure, in fx.
func buildSubmoduleWorktree(t *testing.T, fx wtFixture, branch string) submoduleWorktree {
	t.Helper()
	subRemote, subSeed, subHead := newSubmoduleRemote(t, fx, "sub")
	addSubmodule(t, fx, filepath.ToSlash(subRemote), subHead)
	allowLocalSubmoduleClones(t, fx)
	created, err := ensureWorktree(context.Background(), fx.ensureReq(branch))
	if err != nil {
		t.Fatalf("ensureWorktree: %v", err)
	}
	if created.Submodules == nil || !created.Submodules.Initialised {
		t.Fatalf("the submodule was not checked out: %+v", created.Submodules)
	}
	sw := submoduleWorktree{fx: fx, path: created.Path, sub: filepath.Join(created.Path, "sub"),
		subRemote: subRemote, subSeed: subSeed}
	wtConfigRepo(t, sw.sub)
	return sw
}

// commitInSubmodule commits one new file in the submodule's checkout.
func (sw submoduleWorktree) commitInSubmodule(t *testing.T, name string) string {
	t.Helper()
	wtWrite(t, filepath.Join(sw.sub, name), "committed only in the submodule\n")
	wtMustGit(t, sw.sub, "add", "-A")
	// No background maintenance: for a moment that git still runs in the folder, and a
	// removal then rightly answers busy.
	wtMustGit(t, sw.sub, "-c", "maintenance.auto=false", "commit", "-m", "submodule work "+name)
	return wtMustGit(t, sw.sub, "rev-parse", "HEAD")
}

// recordSubmodulePin commits the submodule's checked-out commit as the
// superproject's pin on branch and pushes the branch. With onDefault the same
// commit is pushed to the superproject's default branch too, as merging a pull
// request puts it there, and the fixture checks which of the two the default
// branch now records: that record, and only that one, is the pin.
func (sw submoduleWorktree) recordSubmodulePin(t *testing.T, branch string, onDefault bool) {
	t.Helper()
	wtMustGit(t, sw.path, "add", "sub")
	wtMustGit(t, sw.path, "commit", "-m", "pin the submodule")
	wtMustGit(t, sw.path, "push", "-u", "origin", branch)
	if onDefault {
		wtMustGit(t, sw.path, "push", "origin", "HEAD:"+sw.fx.Default)
	}
	checkedOut := wtMustGit(t, sw.sub, "rev-parse", "HEAD")
	recorded := wtMustGit(t, sw.fx.MainRepo, "rev-parse", "refs/remotes/origin/"+sw.fx.Default+":sub")
	if (recorded == checkedOut) != onDefault {
		t.Fatalf("fixture: origin/%s records %s for sub and the submodule is at %s; want them equal = %v",
			sw.fx.Default, recorded, checkedOut, onDefault)
	}
	if status := wtMustGit(t, sw.path, "status", "--porcelain", "--untracked-files=all"); status != "" {
		t.Fatalf("fixture: the superproject should read clean, got %q", status)
	}
}

// pullRequestCommit makes a commit in seed that its remote holds only under a
// pull-request ref, fetches it by that ref into checkout (FETCH_HEAD, no
// remote-tracking ref) and checks it out detached: a pin fetched by its id.
// No remote-tracking ref of checkout reaches it.
func pullRequestCommit(t *testing.T, seed, checkout string) string {
	t.Helper()
	wtMustGit(t, seed, "switch", "-c", "pull-request")
	wtWrite(t, filepath.Join(seed, "reviewed.txt"), "on a pull request, merged into no branch\n")
	wtMustGit(t, seed, "add", "-A")
	wtMustGit(t, seed, "commit", "-m", "pull request")
	commit := wtMustGit(t, seed, "rev-parse", "HEAD")
	wtMustGit(t, seed, "push", "origin", "HEAD:refs/pull/1/head")
	wtMustGit(t, checkout, "fetch", "origin", "refs/pull/1/head")
	wtMustGit(t, checkout, "checkout", "--detach", commit)
	if reached := wtMustGit(t, checkout, "branch", "-r", "--contains", commit); reached != "" {
		t.Fatalf("fixture: %s should be on no remote-tracking ref, but %q reach it", commit, reached)
	}
	return commit
}

// tagPinnedSubmodule checks the submodule out at a release commit that only
// its tag reaches (the release branch is deleted, on the remote and in the
// clone), and records that pin on branch, and on the default branch when
// onDefault is set.
func (sw submoduleWorktree) tagPinnedSubmodule(t *testing.T, branch string, onDefault bool) string {
	t.Helper()
	wtMustGit(t, sw.subSeed, "switch", "-c", "release")
	wtWrite(t, filepath.Join(sw.subSeed, "release.txt"), "release\n")
	wtMustGit(t, sw.subSeed, "add", "-A")
	wtMustGit(t, sw.subSeed, "commit", "-m", "release")
	tagged := wtMustGit(t, sw.subSeed, "rev-parse", "HEAD")
	wtMustGit(t, sw.subSeed, "tag", "v2")
	wtMustGit(t, sw.subSeed, "push", "origin", "release", "v2")
	wtMustGit(t, sw.sub, "fetch", "origin", "--tags")
	wtMustGit(t, sw.subSeed, "push", "origin", "--delete", "release")
	wtMustGit(t, sw.sub, "fetch", "--prune", "origin")
	wtMustGit(t, sw.sub, "checkout", "--detach", "v2")
	if remoteBranches := wtMustGit(t, sw.sub, "branch", "-r", "--contains", tagged); remoteBranches != "" {
		t.Fatalf("fixture: %s should be reachable only from its tag, remote branches: %q", tagged, remoteBranches)
	}
	sw.recordSubmodulePin(t, branch, onDefault)
	return tagged
}

// bumpDefaultToAnotherRelease publishes another release of the submodule that
// only its tag reaches, records it on the superproject's default branch from
// the seed, and fetches the main repository, as the repository sync does. The
// worktree's own submodule repository gets the new release only when fetched
// is set: nothing in the desktop app fetches a worktree's submodules, so by
// default it never sees it. Returns the new release commit.
func (sw submoduleWorktree) bumpDefaultToAnotherRelease(t *testing.T, fetched bool) string {
	t.Helper()
	wtMustGit(t, sw.subSeed, "switch", "-c", "release-3", "main")
	wtWrite(t, filepath.Join(sw.subSeed, "release3.txt"), "release 3\n")
	wtMustGit(t, sw.subSeed, "add", "-A")
	wtMustGit(t, sw.subSeed, "commit", "-m", "release 3")
	release := wtMustGit(t, sw.subSeed, "rev-parse", "HEAD")
	wtMustGit(t, sw.subSeed, "tag", "v3")
	wtMustGit(t, sw.subSeed, "push", "origin", "v3")
	if fetched {
		wtMustGit(t, sw.sub, "fetch", "origin", "--tags")
	}
	// The seed never checked the submodule out, and an on-demand recursive
	// fetch refuses a submodule it cannot reach.
	seed := filepath.Join(sw.fx.Base, "seed")
	wtMustGit(t, seed, "fetch", "--no-recurse-submodules", "origin")
	wtMustGit(t, seed, "reset", "--hard", "origin/"+sw.fx.Default)
	wtMustGit(t, seed, "update-index", "--cacheinfo", "160000,"+release+",sub")
	wtMustGit(t, seed, "commit", "-m", "bump the submodule to v3")
	wtMustGit(t, seed, "push", "origin", sw.fx.Default)
	wtMustGit(t, sw.fx.MainRepo, "fetch", "origin")
	if recorded := wtMustGit(t, sw.fx.MainRepo, "rev-parse", "refs/remotes/origin/"+sw.fx.Default+":sub"); recorded != release {
		t.Fatalf("fixture: origin/%s records %s for sub, want %s", sw.fx.Default, recorded, release)
	}
	_, lookupErr := wtGit(context.Background(), sw.sub, "cat-file", "-e", release+"^{commit}")
	if held := lookupErr == nil; held != fetched {
		t.Fatalf("fixture: the worktree's submodule holds %s = %v, want %v", release, held, fetched)
	}
	if status := wtMustGit(t, sw.path, "status", "--porcelain", "--untracked-files=all"); status != "" {
		t.Fatalf("fixture: the superproject should read clean, got %q", status)
	}
	return release
}

// nestedSubmoduleWorktree is a platform worktree whose submodule `sub` has a
// submodule of its own, `inner`, both checked out by ensure as the desktop app
// does it. inner's repository lives under sub's `modules/` in the admin record.
type nestedSubmoduleWorktree struct {
	fx        wtFixture
	path      string // the worktree
	sub       string // sub's files inside it
	inner     string // inner's files, inside sub's
	innerSeed string
}

// newNestedSubmoduleWorktree copies the layout buildNestedSubmoduleWorktree
// makes, built once per test binary.
func newNestedSubmoduleWorktree(t *testing.T, branch string) nestedSubmoduleWorktree {
	t.Helper()
	fx, path := wtNestedSubmoduleTemplate.copyFor(t, branch, func(t *testing.T, fx wtFixture, branch string) string {
		return buildNestedSubmoduleWorktree(t, fx, branch).path
	})
	return nestedSubmoduleWorktree{fx: fx, path: path, sub: filepath.Join(path, "sub"),
		inner: filepath.Join(path, "sub", "inner"), innerSeed: filepath.Join(fx.Base, "inner-seed")}
}

func buildNestedSubmoduleWorktree(t *testing.T, fx wtFixture, branch string) nestedSubmoduleWorktree {
	t.Helper()
	allowLocalSubmoduleClones(t, fx)
	innerRemote, innerSeed, innerHead := newSubmoduleRemote(t, fx, "inner")
	subRemote, subSeed, _ := newSubmoduleRemote(t, fx, "sub")
	// The middle repository carries the inner one as its own submodule.
	wtWrite(t, filepath.Join(subSeed, ".gitmodules"),
		"[submodule \"inner\"]\n\tpath = inner\n\turl = "+filepath.ToSlash(innerRemote)+"\n")
	wtMustGit(t, subSeed, "add", ".gitmodules")
	wtMustGit(t, subSeed, "update-index", "--add", "--cacheinfo", "160000,"+innerHead+",inner")
	wtMustGit(t, subSeed, "commit", "-m", "add inner")
	wtMustGit(t, subSeed, "push", "origin", "main")
	addSubmodule(t, fx, filepath.ToSlash(subRemote), wtMustGit(t, subSeed, "rev-parse", "HEAD"))

	created, err := ensureWorktree(context.Background(), fx.ensureReq(branch))
	if err != nil {
		t.Fatalf("ensureWorktree: %v", err)
	}
	nw := nestedSubmoduleWorktree{fx: fx, path: created.Path, sub: filepath.Join(created.Path, "sub"),
		inner: filepath.Join(created.Path, "sub", "inner"), innerSeed: innerSeed}
	if _, serr := os.Stat(filepath.Join(nw.inner, "inner.txt")); serr != nil {
		t.Fatalf("fixture: the nested submodule was not checked out: %v", serr)
	}
	wtConfigRepo(t, nw.sub)
	wtConfigRepo(t, nw.inner)
	return nw
}

func assertKept(t *testing.T, res worktreeRemoveResult, reason, code, path string) {
	t.Helper()
	if res.Removed || !res.Kept || res.KeptReason != reason || res.KeptCode != code {
		t.Fatalf("res = %+v, want kept with %q / %q", res, reason, code)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the worktree was deleted although it was kept: %v", err)
	}
	if res.AdminDir == "" {
		t.Fatal("res.AdminDir is empty")
	}
	if _, err := os.Stat(res.AdminDir); err != nil {
		t.Fatalf("the admin record was deleted although the worktree was kept: %v", err)
	}
}

func hasCheck(res worktreeRemoveResult, check string) bool {
	for _, c := range res.ChecksPassed {
		if c == check {
			return true
		}
	}
	return false
}

// ─── submodules ─────────────────────────────────────────────────────────────

// A submodule nobody touched does not stop a removal: the proof must not make
// every repository with submodules impossible to clean up.
func TestRemoveWorktreeRemovesAPristineSubmoduleCheckout(t *testing.T) {
	sw := newSubmoduleWorktree(t, "feature/pristine-sub")
	res, err := removeWorktree(context.Background(), sw.fx.removeReq(sw.fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if !res.Removed || res.Kept || !res.AdminDirRemoved {
		t.Fatalf("res = %+v, want removed", res)
	}
	if !hasCheck(res, "submodules_pushed_and_clean") || !hasCheck(res, "no_operation_in_progress") {
		t.Fatalf("res.ChecksPassed = %v, want both new proofs reported", res.ChecksPassed)
	}
}

// The superproject's status is clean, because the submodule is back at the
// commit it records, but a branch inside the submodule holds a commit no
// remote has. That repository lives inside the admin record the removal
// deletes.
func TestRemoveWorktreeKeepsASubmoduleCommitOnABranchNotCheckedOut(t *testing.T) {
	sw := newSubmoduleWorktree(t, "feature/sub-side-branch")
	pinned := wtMustGit(t, sw.sub, "rev-parse", "HEAD")
	wtMustGit(t, sw.sub, "switch", "-c", "side")
	work := sw.commitInSubmodule(t, "side.txt")
	wtMustGit(t, sw.sub, "switch", "--detach", pinned)
	if status := wtMustGit(t, sw.path, "status", "--porcelain", "--untracked-files=all"); status != "" {
		t.Fatalf("fixture: the superproject should read clean, got %q", status)
	}

	res, err := removeWorktree(context.Background(), sw.fx.removeReq(sw.fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertKept(t, res, keptReasonUnpushedWork, keptCodeSubmoduleWork, sw.path)
	if !strings.Contains(res.Detail, "sub") || !strings.Contains(res.Detail, shortCommit(work)) {
		t.Fatalf("res.Detail = %q, want it to name the submodule and the commit", res.Detail)
	}
	if got := wtMustGit(t, sw.sub, "rev-parse", "refs/heads/side"); got != work {
		t.Fatalf("the submodule's branch is at %s, want %s", got, work)
	}
}

// The likeliest real loss: a coding agent commits inside the submodule, then
// commits the new pointer in the superproject and pushes the superproject's
// branch. Every superproject proof passes, and the submodule's commit exists
// nowhere but in the admin record.
func TestRemoveWorktreeKeepsASubmoduleCommitThePushedSuperprojectPointsAt(t *testing.T) {
	branch := "feature/sub-pointer-pushed"
	sw := newSubmoduleWorktree(t, branch)
	sw.commitInSubmodule(t, "pointer.txt")
	wtMustGit(t, sw.path, "add", "sub")
	wtMustGit(t, sw.path, "commit", "-m", "bump the submodule")
	wtMustGit(t, sw.path, "push", "-u", "origin", branch)
	if status := wtMustGit(t, sw.path, "status", "--porcelain", "--untracked-files=all"); status != "" {
		t.Fatalf("fixture: the superproject should read clean, got %q", status)
	}

	res, err := removeWorktree(context.Background(), sw.fx.removeReq(sw.fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertKept(t, res, keptReasonUnpushedWork, keptCodeSubmoduleWork, sw.path)
}

// `submodule.<name>.ignore = all` hides a submodule's edits from the
// superproject's status entirely; the submodule's own status still sees them.
func TestRemoveWorktreeKeepsASubmoduleEditTheSuperprojectIgnores(t *testing.T) {
	sw := newSubmoduleWorktree(t, "feature/sub-ignored-edit")
	wtMustGit(t, sw.path, "config", "submodule.sub.ignore", "all")
	wtWrite(t, filepath.Join(sw.sub, "notes.txt"), "uncommitted, inside the submodule\n")
	if status := wtMustGit(t, sw.path, "status", "--porcelain", "--untracked-files=all"); status != "" {
		t.Fatalf("fixture: the superproject should read clean, got %q", status)
	}

	res, err := removeWorktree(context.Background(), sw.fx.removeReq(sw.fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertKept(t, res, keptReasonUncommittedWork, keptCodeSubmoduleWork, sw.path)
	if _, serr := os.Stat(filepath.Join(sw.sub, "notes.txt")); serr != nil {
		t.Fatalf("the submodule's uncommitted file was deleted: %v", serr)
	}
}

// A submodule pinned to a release commit that only a tag reaches is not work
// once the superproject's DEFAULT branch records that pin: the record is what
// counts as published, not the tag. Without it every repository pinned to a
// release tag would be kept for ever.
func TestRemoveWorktreeRemovesATagPinnedSubmoduleTheDefaultBranchRecords(t *testing.T) {
	branch := "feature/sub-tag-pinned"
	sw := newSubmoduleWorktree(t, branch)
	sw.tagPinnedSubmodule(t, branch, true)

	res, err := removeWorktree(context.Background(), sw.fx.removeReq(sw.fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if !res.Removed || res.Kept || !res.AdminDirRemoved {
		t.Fatalf("res = %+v, want removed", res)
	}
}

// A default branch is named as a team likes, and its record counts all the same.
func TestRemoveWorktreeReadsThePinOfADefaultBranchOfAnyName(t *testing.T) {
	branch := "feature/sub-tag-pinned"
	sw := newSubmoduleWorktree(t, branch)
	sw.tagPinnedSubmodule(t, branch, true)
	wtMustGit(t, sw.fx.Remote, "update-ref", "refs/heads/größe+x", "refs/heads/"+sw.fx.Default)
	wtMustGit(t, sw.fx.MainRepo, "fetch", "--no-recurse-submodules", "origin")
	req := sw.fx.removeReq(sw.fx.wtPath("demo"))
	req.DefaultBranch = "größe+x"
	if res := mustRemove(t, req); !res.Removed {
		t.Fatalf("res = %+v, want removed", res)
	}
}

// ...and while only the pushed feature branch records it, the same folder is
// kept: a tag inside the submodule's repository is no proof of a push, and a
// feature branch can record any commit. It is removable once the pin reaches
// the default branch (the card's stated risk). The first form of the proof
// counted the tag and deleted it.
func TestRemoveWorktreeKeepsATagPinnedSubmoduleOnlyAFeatureBranchRecords(t *testing.T) {
	branch := "feature/sub-tag-pinned-unmerged"
	sw := newSubmoduleWorktree(t, branch)
	tagged := sw.tagPinnedSubmodule(t, branch, false)

	res, err := removeWorktree(context.Background(), sw.fx.removeReq(sw.fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertKept(t, res, keptReasonUnpushedWork, keptCodeSubmoduleWork, sw.path)
	if !strings.Contains(res.Detail, shortCommit(tagged)) {
		t.Fatalf("res.Detail = %q, want it to name the tag-only commit %s", res.Detail, shortCommit(tagged))
	}
}

// The default branch moves the pin on, usually to a release this worktree's
// submodule repository never fetched: nothing fetches a worktree's submodules.
// The commit the untouched submodule is checked out at is still a record the
// default branch made, the one at its merge base with the worktree's HEAD.
// Without that second record every tag-pinned submodule's folder was kept for
// good after the first bump, and submodule_work has no Discard.
func TestRemoveWorktreeRemovesATagPinnedSubmoduleAfterTheDefaultBranchMovedToAnUnfetchedRelease(t *testing.T) {
	branch := "feature/sub-tag-pinned-bumped"
	sw := newSubmoduleWorktree(t, branch)
	sw.tagPinnedSubmodule(t, branch, true)
	sw.bumpDefaultToAnotherRelease(t, false)

	res, err := removeWorktree(context.Background(), sw.fx.removeReq(sw.fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if !res.Removed || res.Kept || !res.AdminDirRemoved {
		t.Fatalf("res = %+v, want removed", res)
	}
}

// ...and to a release it does hold, whose history does not reach the commit
// the worktree is pinned to: the current record resolves but leaves that
// commit, so the merge base's record is read too.
func TestRemoveWorktreeRemovesATagPinnedSubmoduleAfterTheDefaultBranchMovedToAnotherRelease(t *testing.T) {
	branch := "feature/sub-tag-pinned-bumped-fetched"
	sw := newSubmoduleWorktree(t, branch)
	sw.tagPinnedSubmodule(t, branch, true)
	sw.bumpDefaultToAnotherRelease(t, true)

	res, err := removeWorktree(context.Background(), sw.fx.removeReq(sw.fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if !res.Removed || res.Kept || !res.AdminDirRemoved {
		t.Fatalf("res = %+v, want removed", res)
	}
}

// The merge base's record is the default branch's, never the feature
// branch's: with the pin recorded only on the pushed feature branch and the
// default branch moved on, the record read at the merge base is the one the
// default branch held when the feature branched off, which does not reach the
// tag-only commit, and the folder is kept.
func TestRemoveWorktreeKeepsATagPinnedSubmoduleOnlyAFeatureBranchRecordsAfterTheDefaultBranchMovedOn(t *testing.T) {
	branch := "feature/sub-tag-pinned-unmerged-bumped"
	sw := newSubmoduleWorktree(t, branch)
	forkRecord := wtMustGit(t, sw.fx.MainRepo, "rev-parse", "refs/remotes/origin/"+sw.fx.Default+":sub")
	tagged := sw.tagPinnedSubmodule(t, branch, false)
	release := sw.bumpDefaultToAnotherRelease(t, false)

	res, err := removeWorktree(context.Background(), sw.fx.removeReq(sw.fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertKept(t, res, keptReasonUnpushedWork, keptCodeSubmoduleWork, sw.path)
	if !strings.Contains(res.Detail, shortCommit(tagged)) || !strings.Contains(res.Detail, shortCommit(forkRecord)) {
		t.Fatalf("res.Detail = %q, want it to name %s and the merge base's record %s",
			res.Detail, shortCommit(tagged), shortCommit(forkRecord))
	}
	if strings.Contains(res.Detail, shortCommit(release)) {
		t.Fatalf("res.Detail = %q names %s, a record this submodule's repository does not hold", res.Detail, shortCommit(release))
	}
}

// A commit on a branch inside the submodule is work even when a tag made there
// reaches it too: the tag lives in the admin record the removal deletes, so it
// proves nothing was pushed. The first form of the proof subtracted every tag
// and deleted this commit with the folder.
func TestRemoveWorktreeKeepsASubmoduleCommitThatALocalTagAlsoReaches(t *testing.T) {
	sw := newSubmoduleWorktree(t, "feature/sub-tagged-side-branch")
	pinned := wtMustGit(t, sw.sub, "rev-parse", "HEAD")
	wtMustGit(t, sw.sub, "switch", "-c", "side")
	work := sw.commitInSubmodule(t, "tagged.txt")
	wtMustGit(t, sw.sub, "tag", "local-only")
	wtMustGit(t, sw.sub, "switch", "--detach", pinned)
	if status := wtMustGit(t, sw.path, "status", "--porcelain", "--untracked-files=all"); status != "" {
		t.Fatalf("fixture: the superproject should read clean, got %q", status)
	}

	res, err := removeWorktree(context.Background(), sw.fx.removeReq(sw.fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertKept(t, res, keptReasonUnpushedWork, keptCodeSubmoduleWork, sw.path)
	if !strings.Contains(res.Detail, shortCommit(work)) {
		t.Fatalf("res.Detail = %q, want it to name the commit %s", res.Detail, shortCommit(work))
	}
	if got := wtMustGit(t, sw.sub, "rev-parse", "refs/tags/local-only"); got != work {
		t.Fatalf("the submodule's tag is at %s, want %s", got, work)
	}
}

// A submodule detached at a commit that no remote ref of the submodule
// reaches (fetched by its id from a pull-request ref) is published once the
// superproject's default branch records it: that pin and its history count as
// pushed. The first form of the proof kept this folder for ever.
func TestRemoveWorktreeRemovesASubmoduleAtACommitTheDefaultBranchRecords(t *testing.T) {
	branch := "feature/sub-pr-pin-merged"
	sw := newSubmoduleWorktree(t, branch)
	pullRequestCommit(t, sw.subSeed, sw.sub)
	sw.recordSubmodulePin(t, branch, true)

	res, err := removeWorktree(context.Background(), sw.fx.removeReq(sw.fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if !res.Removed || res.Kept || !res.AdminDirRemoved {
		t.Fatalf("res = %+v, want removed", res)
	}
	if !hasCheck(res, "submodules_pushed_and_clean") {
		t.Fatalf("res.ChecksPassed = %v, want the submodule proof reported", res.ChecksPassed)
	}
}

// The same commit recorded only on the pushed FEATURE branch is not a pin:
// a feature branch can record any commit, the very one whose only copy the
// folder holds included.
func TestRemoveWorktreeKeepsASubmoduleAtACommitOnlyAFeatureBranchRecords(t *testing.T) {
	branch := "feature/sub-pr-pin-open"
	sw := newSubmoduleWorktree(t, branch)
	commit := pullRequestCommit(t, sw.subSeed, sw.sub)
	sw.recordSubmodulePin(t, branch, false)

	res, err := removeWorktree(context.Background(), sw.fx.removeReq(sw.fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertKept(t, res, keptReasonUnpushedWork, keptCodeSubmoduleWork, sw.path)
	if !strings.Contains(res.Detail, shortCommit(commit)) || !strings.Contains(res.Detail, "origin/"+sw.fx.Default) {
		t.Fatalf("res.Detail = %q, want it to name %s and the default branch whose pin does not hold it",
			res.Detail, shortCommit(commit))
	}
}

// A request that names no default branch has no pin for a submodule of the
// worktree itself, so the record cannot vouch for anything and the folder is
// kept as before pins.
func TestRemoveWorktreeHasNoSubmodulePinWithoutADefaultBranch(t *testing.T) {
	branch := "feature/sub-pr-pin-no-default"
	sw := newSubmoduleWorktree(t, branch)
	pullRequestCommit(t, sw.subSeed, sw.sub)
	sw.recordSubmodulePin(t, branch, true)

	req := sw.fx.removeReq(sw.fx.wtPath("demo"))
	req.DefaultBranch = ""
	res, err := removeWorktree(context.Background(), req)
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertKept(t, res, keptReasonUnpushedWork, keptCodeSubmoduleWork, sw.path)
	if strings.Contains(res.Detail, "records for it") {
		t.Fatalf("res.Detail = %q, want no pin consulted without a default branch", res.Detail)
	}
}

// recordUnfetchedSubmoduleCommitOnDefault gives the submodule's remote a new
// commit on its main branch, which the worktree's clone never fetches, and
// records it on the superproject's default branch; the main repository then
// fetches, as the repository sync does. Returns that commit.
func (sw submoduleWorktree) recordUnfetchedSubmoduleCommitOnDefault(t *testing.T) string {
	t.Helper()
	wtWrite(t, filepath.Join(sw.subSeed, "later.txt"), "later\n")
	wtMustGit(t, sw.subSeed, "add", "-A")
	wtMustGit(t, sw.subSeed, "commit", "-m", "later")
	later := wtMustGit(t, sw.subSeed, "rev-parse", "HEAD")
	wtMustGit(t, sw.subSeed, "push", "origin", "main")
	seed := filepath.Join(sw.fx.Base, "seed")
	wtMustGit(t, seed, "update-index", "--cacheinfo", "160000,"+later+",sub")
	wtMustGit(t, seed, "commit", "-m", "bump the submodule")
	wtMustGit(t, seed, "push", "origin", "main")
	wtMustGit(t, sw.fx.MainRepo, "fetch", "origin")
	if recorded := wtMustGit(t, sw.fx.MainRepo, "rev-parse", "refs/remotes/origin/main:sub"); recorded != later {
		t.Fatalf("fixture: origin/main records %s for sub, want %s", recorded, later)
	}
	if _, err := wtGit(context.Background(), sw.sub, "cat-file", "-e", later+"^{commit}"); err == nil {
		t.Fatalf("fixture: the worktree's submodule already holds %s", later)
	}
	return later
}

// The default branch moves on all the time, usually to a submodule commit
// this clone never fetched. A submodule whose every commit a remote ref
// already reaches is removed without its pins being read at all, so such a
// record never comes into it. What this guards is that order: a pin read
// first, with the missing object turned into a failed proof, would keep every
// untouched submodule's folder. The refusal of that record as a pin is the
// next test, on a submodule that holds work.
func TestRemoveWorktreeRemovesAPristineSubmoduleAfterTheDefaultBranchMovedOn(t *testing.T) {
	sw := newSubmoduleWorktree(t, "feature/default-moved-on")
	sw.recordUnfetchedSubmoduleCommitOnDefault(t)

	res, err := removeWorktree(context.Background(), sw.fx.removeReq(sw.fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if !res.Removed || res.Kept {
		t.Fatalf("res = %+v, want removed", res)
	}
}

// A submodule that holds work, while the default branch records a commit this
// clone never fetched. That record cannot be walked, so it is refused as a pin
// (the `^{commit}` check) rather than handed to rev-list, which fails on an
// object it lacks: the proof runs, finds the work, and names it. A pin that
// turned the missing object into a failed proof would keep this folder too,
// but as "could not prove", which is not what holds it.
func TestRemoveWorktreeKeepsSubmoduleWorkWhenTheDefaultBranchRecordsAnUnfetchedCommit(t *testing.T) {
	sw := newSubmoduleWorktree(t, "feature/sub-work-default-moved-on")
	pinned := wtMustGit(t, sw.sub, "rev-parse", "HEAD")
	wtMustGit(t, sw.sub, "switch", "-c", "side")
	work := sw.commitInSubmodule(t, "side.txt")
	wtMustGit(t, sw.sub, "switch", "--detach", pinned)
	later := sw.recordUnfetchedSubmoduleCommitOnDefault(t)

	res, err := removeWorktree(context.Background(), sw.fx.removeReq(sw.fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertKept(t, res, keptReasonUnpushedWork, keptCodeSubmoduleWork, sw.path)
	if !strings.Contains(res.Detail, "has commits on no remote ("+shortCommit(work)+")") {
		t.Fatalf("res.Detail = %q, want the proof to have run and found %s", res.Detail, shortCommit(work))
	}
	// The unfetched record was refused, not used: it is never named as a
	// pin, and the commit the default branch records now is not claimed.
	if strings.Contains(res.Detail, shortCommit(later)) || strings.Contains(res.Detail, "records for it") {
		t.Fatalf("res.Detail = %q, want the record of %s refused as a pin", res.Detail, shortCommit(later))
	}
	if got := wtMustGit(t, sw.sub, "rev-parse", "refs/heads/side"); got != work {
		t.Fatalf("the submodule's branch is at %s, want %s", got, work)
	}
}

// A submodule inside a submodule has its repository under its parent's
// `modules/`, one more level into the admin record.
func TestRemoveWorktreeKeepsANestedSubmoduleCommit(t *testing.T) {
	nw := newNestedSubmoduleWorktree(t, "feature/nested-sub")
	pinned := wtMustGit(t, nw.inner, "rev-parse", "HEAD")
	wtMustGit(t, nw.inner, "switch", "-c", "side")
	wtWrite(t, filepath.Join(nw.inner, "deep.txt"), "committed two submodules down\n")
	wtMustGit(t, nw.inner, "add", "-A")
	wtMustGit(t, nw.inner, "commit", "-m", "deep work")
	wtMustGit(t, nw.inner, "switch", "--detach", pinned)

	res, err := removeWorktree(context.Background(), nw.fx.removeReq(nw.fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertKept(t, res, keptReasonUnpushedWork, keptCodeSubmoduleWork, nw.path)
	if !strings.Contains(res.Detail, "sub/modules/inner") && !strings.Contains(res.Detail, "inner") {
		t.Fatalf("res.Detail = %q, want it to name the nested submodule", res.Detail)
	}
}

// nestedPullRequestPin checks inner out at a commit its remote holds only
// under a pull-request ref, records it in sub and publishes that commit of
// sub: on sub's default branch when onDefault is set, else on a branch of its
// own. The superproject then records sub's commit on its feature branch,
// pushed. Returns inner's commit.
func (nw nestedSubmoduleWorktree) nestedPullRequestPin(t *testing.T, branch string, onDefault bool) string {
	t.Helper()
	commit := pullRequestCommit(t, nw.innerSeed, nw.inner)
	wtMustGit(t, nw.sub, "add", "inner")
	wtMustGit(t, nw.sub, "commit", "-m", "pin inner to the pull request")
	if onDefault {
		wtMustGit(t, nw.sub, "push", "origin", "HEAD:main")
	} else {
		wtMustGit(t, nw.sub, "push", "origin", "HEAD:refs/heads/bump-inner")
	}
	wtMustGit(t, nw.path, "add", "sub")
	wtMustGit(t, nw.path, "commit", "-m", "bump sub")
	wtMustGit(t, nw.path, "push", "-u", "origin", branch)
	recorded := wtMustGit(t, nw.sub, "rev-parse", "refs/remotes/origin/HEAD:inner")
	if (recorded == commit) != onDefault {
		t.Fatalf("fixture: sub's origin/HEAD records %s for inner, inner is at %s; want them equal = %v",
			recorded, commit, onDefault)
	}
	if status := wtMustGit(t, nw.path, "status", "--porcelain", "--untracked-files=all"); status != "" {
		t.Fatalf("fixture: the superproject should read clean, got %q", status)
	}
	return commit
}

// A nested submodule's parent is the enclosing submodule's repository, whose
// origin/HEAD stands for its default branch: a commit recorded there is a pin.
func TestRemoveWorktreeRemovesANestedSubmoduleAtTheCommitItsParentsDefaultBranchRecords(t *testing.T) {
	branch := "feature/nested-pin-merged"
	nw := newNestedSubmoduleWorktree(t, branch)
	nw.nestedPullRequestPin(t, branch, true)

	res, err := removeWorktree(context.Background(), nw.fx.removeReq(nw.fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if !res.Removed || res.Kept || !res.AdminDirRemoved {
		t.Fatalf("res = %+v, want removed", res)
	}
}

// ...and one recorded only on a branch of the enclosing submodule is not.
func TestRemoveWorktreeKeepsANestedSubmoduleAtACommitOnlyItsParentsFeatureBranchRecords(t *testing.T) {
	branch := "feature/nested-pin-open"
	nw := newNestedSubmoduleWorktree(t, branch)
	commit := nw.nestedPullRequestPin(t, branch, false)

	res, err := removeWorktree(context.Background(), nw.fx.removeReq(nw.fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertKept(t, res, keptReasonUnpushedWork, keptCodeSubmoduleWork, nw.path)
	if !strings.Contains(res.Detail, "inner") || !strings.Contains(res.Detail, shortCommit(commit)) {
		t.Fatalf("res.Detail = %q, want it to name inner and %s", res.Detail, shortCommit(commit))
	}
}

// A confirmed feature delete discards uncommitted changes, because the person
// was told so. It does not discard a submodule's commits: those are not
// uncommitted changes, and they have no branch outside the admin record.
func TestRemoveWorktreeDiscardChangesStillKeepsASubmoduleCommit(t *testing.T) {
	sw := newSubmoduleWorktree(t, "feature/discard-sub-commit")
	pinned := wtMustGit(t, sw.sub, "rev-parse", "HEAD")
	wtMustGit(t, sw.sub, "switch", "-c", "side")
	sw.commitInSubmodule(t, "side.txt")
	wtMustGit(t, sw.sub, "switch", "--detach", pinned)

	req := sw.fx.removeReq(sw.fx.wtPath("demo"))
	req.DiscardChanges = true
	res, err := removeWorktree(context.Background(), req)
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertKept(t, res, keptReasonUnpushedWork, keptCodeSubmoduleWork, sw.path)
}

// ...while an uncommitted edit inside a submodule is one of the uncommitted
// changes the person agreed to lose.
func TestRemoveWorktreeDiscardChangesRemovesAnUncommittedSubmoduleEdit(t *testing.T) {
	sw := newSubmoduleWorktree(t, "feature/discard-sub-edit")
	wtWrite(t, filepath.Join(sw.sub, "notes.txt"), "uncommitted, inside the submodule\n")

	req := sw.fx.removeReq(sw.fx.wtPath("demo"))
	req.DiscardChanges = true
	res, err := removeWorktree(context.Background(), req)
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if !res.Removed || res.Kept || !res.ChangesDiscarded {
		t.Fatalf("res = %+v, want removed with changes discarded", res)
	}
}

// ─── a git operation in progress ────────────────────────────────────────────

// A `rebase --autostash` stopped part-way: `git status` reads clean and the
// person's edits live only in `<admin>/rebase-merge/autostash`, which the
// removal used to delete with the admin record.
func TestRemoveWorktreeKeepsAStoppedAutostashRebase(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	created, err := ensureWorktree(ctx, fx.ensureReq("feature/autostash"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"one.txt", "two.txt"} {
		wtWrite(t, filepath.Join(created.Path, name), name+"\n")
		wtMustGit(t, created.Path, "add", "-A")
		wtMustGit(t, created.Path, "commit", "-m", name)
	}
	// The person's edit to a tracked file, which the autostash takes away.
	wtWrite(t, filepath.Join(created.Path, "README.md"), "demo\nthe person's edit\n")
	// A failing --exec stops the rebase after its first step, the edits
	// stashed. git exits non-zero for the stop, which is the point.
	_, _ = wtGit(ctx, created.Path, "rebase", "--autostash", "--exec", "exit 1", "HEAD~1")
	if status := wtMustGit(t, created.Path, "status", "--porcelain", "--untracked-files=all"); status != "" {
		t.Fatalf("fixture: the stopped rebase should read clean, got %q", status)
	}
	autostash := filepath.Join(wtMustGit(t, created.Path, "rev-parse", "--absolute-git-dir"), "rebase-merge", "autostash")
	if _, serr := os.Stat(autostash); serr != nil {
		t.Fatalf("fixture: no autostash at %s: %v", autostash, serr)
	}

	res, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertKept(t, res, keptReasonUncommittedWork, keptCodeOperationInProgress, created.Path)
	if !strings.Contains(res.Detail, "rebase") {
		t.Fatalf("res.Detail = %q, want it to name the rebase", res.Detail)
	}
	if _, serr := os.Stat(autostash); serr != nil {
		t.Fatalf("the autostashed edits were deleted: %v", serr)
	}
}

// A bisect in progress is state a person is in the middle of using.
func TestRemoveWorktreeKeepsABisectInProgress(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	created, err := ensureWorktree(ctx, fx.ensureReq("feature/bisect"))
	if err != nil {
		t.Fatal(err)
	}
	wtMustGit(t, created.Path, "bisect", "start")

	res, err := removeWorktree(ctx, fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertKept(t, res, keptReasonUncommittedWork, keptCodeOperationInProgress, created.Path)
	if !strings.Contains(res.Detail, "bisect") {
		t.Fatalf("res.Detail = %q, want it to name the bisect", res.Detail)
	}
}

// conflictedStashPop leaves a new worktree the way a `git stash pop` that
// conflicts does: unmerged entries in the index, the stash still listed, and
// none of the operation markers. Returns the worktree's path.
func conflictedStashPop(t *testing.T, fx wtFixture, branch string) string {
	t.Helper()
	ctx := context.Background()
	created, err := ensureWorktree(ctx, fx.ensureReq(branch))
	if err != nil {
		t.Fatal(err)
	}
	wtWrite(t, filepath.Join(created.Path, "README.md"), "demo\nthe person's stashed edit\n")
	wtMustGit(t, created.Path, "stash")
	wtWrite(t, filepath.Join(created.Path, "README.md"), "demo\na committed edit to the same line\n")
	wtMustGit(t, created.Path, "commit", "-am", "a conflicting edit")
	// git exits non-zero for the conflict, which is the point.
	_, _ = wtGit(ctx, created.Path, "stash", "pop")
	if unmerged := wtMustGit(t, created.Path, "ls-files", "-u"); unmerged == "" {
		t.Fatal("fixture: the stash pop left no unmerged entries")
	}
	if operation, oerr := wtOperationInProgress(ctx, created.Path); oerr != nil || operation != "" {
		t.Fatalf("fixture: the stash pop should leave no operation marker, got %q (%v)", operation, oerr)
	}
	if stashes := wtMustGit(t, created.Path, "stash", "list"); stashes == "" {
		t.Fatal("fixture: a conflicted pop keeps the stash, and it is gone")
	}
	return created.Path
}

// A conflicted `git stash pop` is a merge stopped on its conflicts with no
// marker at all, so only the index shows it. It is kept as an operation in
// progress, not merely as dirty files.
func TestRemoveWorktreeKeepsAConflictedStashPop(t *testing.T) {
	fx := newWorktreeFixture(t)
	path := conflictedStashPop(t, fx, "feature/stash-pop")

	res, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertKept(t, res, keptReasonUncommittedWork, keptCodeOperationInProgress, path)
	if res.Detail != "unmerged paths" {
		t.Fatalf("res.Detail = %q, want %q", res.Detail, "unmerged paths")
	}
	if !hasCheck(res, "no_operation_in_progress") || hasCheck(res, "no_unmerged_paths") {
		t.Fatalf("res.ChecksPassed = %v, want the markers passed and the index not", res.ChecksPassed)
	}
	if unmerged := wtMustGit(t, path, "ls-files", "-u"); unmerged == "" {
		t.Fatal("the unmerged entries are gone from the kept worktree's index")
	}
}

// A confirmed feature delete covers the conflicted pop too: what it holds is
// uncommitted changes, and the stash itself is a ref of the main repository,
// which outlives the folder.
func TestRemoveWorktreeDiscardChangesRemovesAConflictedStashPop(t *testing.T) {
	fx := newWorktreeFixture(t)
	conflictedStashPop(t, fx, "feature/discard-stash-pop")

	req := fx.removeReq(fx.wtPath("demo"))
	req.DiscardChanges = true
	res, err := removeWorktree(context.Background(), req)
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if !res.Removed || res.Kept || !res.AdminDirRemoved || !res.ChangesDiscarded {
		t.Fatalf("res = %+v, want removed with changes discarded", res)
	}
	if stashes := wtMustGit(t, fx.MainRepo, "stash", "list"); stashes == "" {
		t.Fatal("the stash went with the folder")
	}
}

// A clean worktree passes the index check and says so.
func TestRemoveWorktreeReportsNoUnmergedPaths(t *testing.T) {
	fx := newWorktreeFixture(t)
	if _, err := ensureWorktree(context.Background(), fx.ensureReq("feature/clean-index")); err != nil {
		t.Fatal(err)
	}
	res, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if !res.Removed || !hasCheck(res, "no_unmerged_paths") {
		t.Fatalf("res = %+v, want removed with no_unmerged_paths reported", res)
	}
}

// A confirmed feature delete covers the stopped rebase's stashed edits: they
// are uncommitted changes, and the person was told those go.
func TestRemoveWorktreeDiscardChangesRemovesAStoppedRebase(t *testing.T) {
	fx := newWorktreeFixture(t)
	ctx := context.Background()
	created, err := ensureWorktree(ctx, fx.ensureReq("feature/discard-rebase"))
	if err != nil {
		t.Fatal(err)
	}
	wtWrite(t, filepath.Join(created.Path, "one.txt"), "one\n")
	wtMustGit(t, created.Path, "add", "-A")
	wtMustGit(t, created.Path, "commit", "-m", "one")
	wtWrite(t, filepath.Join(created.Path, "README.md"), "demo\nedit\n")
	_, _ = wtGit(ctx, created.Path, "rebase", "--autostash", "--exec", "exit 1", "HEAD~1")

	req := fx.removeReq(fx.wtPath("demo"))
	req.DiscardChanges = true
	res, err := removeWorktree(ctx, req)
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if !res.Removed || res.Kept {
		t.Fatalf("res = %+v, want removed", res)
	}
}

// ─── the walk ───────────────────────────────────────────────────────────────

func fakeGitDir(t *testing.T, dir string) {
	t.Helper()
	wtWrite(t, filepath.Join(dir, "HEAD"), "ref: refs/heads/main\n")
	if err := os.MkdirAll(filepath.Join(dir, "objects"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// Slashed names nest without being repositories themselves, nested
// submodules sit under their parent's modules/, and the result is sorted.
// Each repository also carries the name its parent's `.gitmodules` knows it
// by, and that parent's git directory, which is where its pin is read.
func TestFindSubmoduleGitDirsFollowsSlashedNamesAndNesting(t *testing.T) {
	admin := t.TempDir()
	fakeGitDir(t, filepath.Join(admin, "modules", "libs", "a"))
	fakeGitDir(t, filepath.Join(admin, "modules", "b"))
	fakeGitDir(t, filepath.Join(admin, "modules", "b", "modules", "c"))
	fakeGitDir(t, filepath.Join(admin, "modules", "b", "modules", "x", "y"))
	dirs, overflow, err := findSubmoduleGitDirs(admin)
	if err != nil || overflow {
		t.Fatalf("findSubmoduleGitDirs: overflow=%v err=%v", overflow, err)
	}
	var got []string
	for _, d := range dirs {
		parent := "-"
		if d.ParentDir != "" {
			rel, rerr := filepath.Rel(admin, d.ParentDir)
			if rerr != nil {
				t.Fatal(rerr)
			}
			parent = filepath.ToSlash(rel)
		}
		got = append(got, d.Name+"|"+d.ModuleName+"|"+parent)
	}
	want := "b|b|-,b/c|c|modules/b,b/x/y|x/y|modules/b,libs/a|libs/a|-"
	if strings.Join(got, ",") != want {
		t.Fatalf("name|module name|parent = %q, want %q", strings.Join(got, ","), want)
	}
}

// A submodule's path is read from its parent's `.gitmodules` only as a plain
// file inside the worktree, reached through no link, and only a plain relative
// path comes back: anything else names no entry of the parent's tree, so it is
// no pin.
func TestSubmodulePathInParentReadsOnlyAPlainEntry(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not on PATH")
	}
	ctx := context.Background()
	wt := tempRootDir(t)
	wtWrite(t, filepath.Join(wt, ".gitmodules"), "[submodule \"plain\"]\n\tpath = libs/plain\n"+
		"[submodule \"libs/slashed.name\"]\n\tpath = libs/slashed\n"+
		"[submodule \"dot\"]\n\tpath = ./libs/dot\n"+
		"[submodule \"up\"]\n\tpath = ../outside\n"+
		"[submodule \"abs\"]\n\tpath = /etc/x\n"+
		"[submodule \"double\"]\n\tpath = libs//double\n"+
		"[submodule \"empty\"]\n\tpath =\n")
	for name, want := range map[string]string{"plain": "libs/plain", "libs/slashed.name": "libs/slashed"} {
		if got, ok, err := submodulePathInParent(ctx, wt, wt, name); err != nil || !ok || got != want {
			t.Errorf("submodulePathInParent(%q) = %q, %v, %v; want %q", name, got, ok, err, want)
		}
	}
	for _, name := range []string{"dot", "up", "abs", "double", "empty", "missing"} {
		if got, ok, err := submodulePathInParent(ctx, wt, wt, name); ok || err != nil {
			t.Errorf("submodulePathInParent(%q) = %q, %v; want no path and no error", name, got, err)
		}
	}

	// A nested parent checkout is read where it is, never through a link to
	// it, and never outside the worktree.
	real := filepath.Join(wt, "real")
	wtWrite(t, filepath.Join(real, ".gitmodules"), "[submodule \"inner\"]\n\tpath = inner\n")
	if got, ok, err := submodulePathInParent(ctx, wt, real, "inner"); err != nil || !ok || got != "inner" {
		t.Fatalf("submodulePathInParent(real) = %q, %v, %v; want inner", got, ok, err)
	}
	outside := tempRootDir(t)
	wtWrite(t, filepath.Join(outside, ".gitmodules"), "[submodule \"inner\"]\n\tpath = inner\n")
	if got, ok, _ := submodulePathInParent(ctx, wt, outside, "inner"); ok {
		t.Fatalf("a checkout outside the worktree was read: %q", got)
	}
	linked := filepath.Join(wt, "linked")
	makeAbsDirLink(t, linked, real)
	if got, ok, _ := submodulePathInParent(ctx, wt, linked, "inner"); ok {
		t.Fatalf("a checkout reached through a link was read: %q", got)
	}
}

// Only a plain ref name may stand inside `refs/remotes/<remote>/<branch>`:
// revision syntax there would make the pin some other commit than the default
// branch's own record.
func TestPlainRefNameRefusesRevisionSyntax(t *testing.T) {
	for _, ok := range []string{"main", "origin", "release/2.x", "dev-1", "Main_2"} {
		if !plainRefName(ok) {
			t.Errorf("plainRefName(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{"", "main:sub", "main^", "main~1", "main@{1}", "HEAD@{u}", "a..b",
		"-main", ".main", "main/", "a//b", "a/.b", "main.lock", "ma in", "main\n"} {
		if plainRefName(bad) {
			t.Errorf("plainRefName(%q) = true, want false", bad)
		}
	}
}

// No modules directory is no submodules, not an error.
func TestFindSubmoduleGitDirsWithNoModulesDirectory(t *testing.T) {
	dirs, overflow, err := findSubmoduleGitDirs(t.TempDir())
	if err != nil || overflow || len(dirs) != 0 {
		t.Fatalf("dirs=%v overflow=%v err=%v, want none", dirs, overflow, err)
	}
}

// More repositories than the check proves is a reason to keep, never a
// partial proof.
func TestFindSubmoduleGitDirsReportsOverflow(t *testing.T) {
	admin := t.TempDir()
	for i := 0; i <= maxSubmoduleGitDirs; i++ {
		fakeGitDir(t, filepath.Join(admin, "modules", "m"+strings.Repeat("x", i)))
	}
	_, overflow, err := findSubmoduleGitDirs(admin)
	if err != nil || !overflow {
		t.Fatalf("overflow=%v err=%v, want overflow", overflow, err)
	}
	if work := wtSubmoduleWork(context.Background(), t.TempDir(), admin, submodulePinSource{}, true); work == nil || work.KeptReason != keptReasonUnpushedWork {
		t.Fatalf("wtSubmoduleWork = %+v, want the worktree kept", work)
	}
}
