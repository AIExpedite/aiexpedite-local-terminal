package main

import (
	"context"
	"os"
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

func newSubmoduleWorktree(t *testing.T, branch string) submoduleWorktree {
	t.Helper()
	fx := newWorktreeFixture(t)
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
	wtMustGit(t, sw.sub, "commit", "-m", "submodule work "+name)
	return wtMustGit(t, sw.sub, "rev-parse", "HEAD")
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

// A submodule pinned to a commit that only a tag reaches is not work: tags
// are published. Without that rule every repository pinned to a release tag
// would be kept for ever.
func TestRemoveWorktreeTreatsATagPinnedSubmoduleAsPublished(t *testing.T) {
	sw := newSubmoduleWorktree(t, "feature/sub-tag-pinned")
	// A release commit on a branch that is then deleted, so only its tag
	// reaches it.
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
	// The superproject records the new pin, so it reads clean.
	wtMustGit(t, sw.path, "add", "sub")
	wtMustGit(t, sw.path, "commit", "-m", "pin the submodule to v2")
	wtMustGit(t, sw.path, "push", "-u", "origin", "feature/sub-tag-pinned")
	if remoteBranches := wtMustGit(t, sw.sub, "branch", "-r", "--contains", tagged); remoteBranches != "" {
		t.Fatalf("fixture: %s should be reachable only from its tag, remote branches: %q", tagged, remoteBranches)
	}

	res, err := removeWorktree(context.Background(), sw.fx.removeReq(sw.fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	if !res.Removed || res.Kept {
		t.Fatalf("res = %+v, want removed", res)
	}
}

// A submodule inside a submodule has its repository under its parent's
// `modules/`, one more level into the admin record.
func TestRemoveWorktreeKeepsANestedSubmoduleCommit(t *testing.T) {
	fx := newWorktreeFixture(t)
	allowLocalSubmoduleClones(t, fx)
	innerRemote, _, innerHead := newSubmoduleRemote(t, fx, "inner")
	subRemote, subSeed, _ := newSubmoduleRemote(t, fx, "sub")
	// The middle repository carries the inner one as its own submodule.
	wtWrite(t, filepath.Join(subSeed, ".gitmodules"),
		"[submodule \"inner\"]\n\tpath = inner\n\turl = "+filepath.ToSlash(innerRemote)+"\n")
	wtMustGit(t, subSeed, "add", ".gitmodules")
	wtMustGit(t, subSeed, "update-index", "--add", "--cacheinfo", "160000,"+innerHead+",inner")
	wtMustGit(t, subSeed, "commit", "-m", "add inner")
	wtMustGit(t, subSeed, "push", "origin", "main")
	addSubmodule(t, fx, filepath.ToSlash(subRemote), wtMustGit(t, subSeed, "rev-parse", "HEAD"))

	created, err := ensureWorktree(context.Background(), fx.ensureReq("feature/nested-sub"))
	if err != nil {
		t.Fatalf("ensureWorktree: %v", err)
	}
	inner := filepath.Join(created.Path, "sub", "inner")
	if _, serr := os.Stat(filepath.Join(inner, "inner.txt")); serr != nil {
		t.Fatalf("fixture: the nested submodule was not checked out: %v", serr)
	}
	wtConfigRepo(t, inner)
	pinned := wtMustGit(t, inner, "rev-parse", "HEAD")
	wtMustGit(t, inner, "switch", "-c", "side")
	wtWrite(t, filepath.Join(inner, "deep.txt"), "committed two submodules down\n")
	wtMustGit(t, inner, "add", "-A")
	wtMustGit(t, inner, "commit", "-m", "deep work")
	wtMustGit(t, inner, "switch", "--detach", pinned)

	res, err := removeWorktree(context.Background(), fx.removeReq(fx.wtPath("demo")))
	if err != nil {
		t.Fatalf("removeWorktree: %v", err)
	}
	assertKept(t, res, keptReasonUnpushedWork, keptCodeSubmoduleWork, created.Path)
	if !strings.Contains(res.Detail, "sub/modules/inner") && !strings.Contains(res.Detail, "inner") {
		t.Fatalf("res.Detail = %q, want it to name the nested submodule", res.Detail)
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
func TestFindSubmoduleGitDirsFollowsSlashedNamesAndNesting(t *testing.T) {
	admin := t.TempDir()
	fakeGitDir(t, filepath.Join(admin, "modules", "libs", "a"))
	fakeGitDir(t, filepath.Join(admin, "modules", "b"))
	fakeGitDir(t, filepath.Join(admin, "modules", "b", "modules", "c"))
	dirs, overflow, err := findSubmoduleGitDirs(admin)
	if err != nil || overflow {
		t.Fatalf("findSubmoduleGitDirs: overflow=%v err=%v", overflow, err)
	}
	var names []string
	for _, d := range dirs {
		names = append(names, d.Name)
	}
	if got := strings.Join(names, ","); got != "b,b/c,libs/a" {
		t.Fatalf("names = %q, want b,b/c,libs/a", got)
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
	if work := wtSubmoduleWork(context.Background(), t.TempDir(), admin, true); work == nil || work.KeptReason != keptReasonUnpushedWork {
		t.Fatalf("wtSubmoduleWork = %+v, want the worktree kept", work)
	}
}
