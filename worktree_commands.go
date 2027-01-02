// File: worktree_commands.go
// -----------------------------------------------------------------------------
// The desktop app's built-in WORKTREE commands (Phase 1 of
// PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md §4, §9.2):
//
//	__worktree_ensure__       fetch, create or verify a worktree, add companions
//	__worktree_list__         registered worktrees with clean/dirty/ahead/behind
//	__worktree_remove__       remove ONE worktree, link-safe
//	__worktree_evict_deps__   reclaim rebuildable directories, stay resumable
//	__root_restore__          return a root checkout to its default branch
//	__worktree_snapshot_delete__  delete one snapshot ref at its named commit
//
// They are modelled on __env_find_repos__: the app intercepts the command name
// BEFORE exec, so nothing is looked up on PATH, nothing is handed to a shell,
// and there is no approval dialog (§4.4). args[0] is a JSON string and the
// result is one line of JSON on the normal command-result path.
//
// WHY NO APPROVAL DIALOG FOR THE DESTRUCTIVE ONES. Removal and eviction are
// sent by the hourly Computer Maintenance sweep (§9.2) — unattended, on a tick,
// never credit-gated — so a native dialog would simply block them forever. The
// safety boundary is therefore not a prompt. It is, in order:
//
//  1. the HMAC-signed dispatch (the command name and args cannot be forged);
//  2. the path policy, on every destructive call (worktree_path_policy.go);
//  3. a device-side proof per action — registration, provenance, "nothing
//     uncommitted", "nothing unpushed", a baseline diff and a content digest —
//     evaluated ON THE COMPUTER, because the server's evaluation is a
//     pre-filter and never the authority;
//  4. the link-safe delete walk, which never follows a reparse point.
//
// Anything that fails a check is skipped and REPORTED, never deleted.
// -----------------------------------------------------------------------------

package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	worktreeEnsureCommand         = "__worktree_ensure__"
	worktreeListCommand           = "__worktree_list__"
	worktreeRemoveCommand         = "__worktree_remove__"
	worktreeEvictDepsCommand      = "__worktree_evict_deps__"
	rootRestoreCommand            = "__root_restore__"
	worktreeSnapshotDeleteCommand = "__worktree_snapshot_delete__"
)

// Bounds. Every one is FIXED, never derived from an installed enum's length: a
// newer server may send more than this build knows about, and a bound derived
// from what is installed would turn that into a refusal (tolerant readers).
const (
	maxEnsureCompanions = 32
	maxEnsureDepsSpecs  = 32
	maxSeedFiles        = 32
	maxEvictDirs        = 32
	maxListMainRepos    = 64
	maxRecordedBranches = 64
	maxSeedFileBytes    = 1 << 20
)

// Additional policy rules for the inputs that are not worktree paths.
const (
	ruleMainRepoMissing     = "main_repo_missing"
	ruleMainRepoNotAbsolute = "main_repo_not_absolute"
	ruleMainRepoNotCheckout = "main_repo_not_a_checkout"
	ruleMainRepoInsideAixwt = "main_repo_inside_aixwt"
	ruleRescueRefUnsafe     = "rescue_ref_unsafe"
	ruleRefNameUnsafe       = "ref_name_unsafe"
	ruleSeedFileUnsafe      = "seed_file_unsafe"
)

// isWorktreeDeviceCommand reports whether command is one of the worktree
// built-ins.
func isWorktreeDeviceCommand(command string) bool {
	switch command {
	case worktreeEnsureCommand, worktreeListCommand, worktreeRemoveCommand,
		worktreeEvictDepsCommand, rootRestoreCommand, worktreeSnapshotDeleteCommand:
		return true
	}
	return false
}

// runWorktreeDeviceCommand runs one worktree built-in and returns its one-line
// JSON result, redacted value by value like every other device command.
// worktreeCommandWritesRootBookkeeping reports whether a command mutates the
// MAIN repository's git bookkeeping — the `.git/worktrees` admin records and
// the refs a root restore's branch switch runs alongside. `__worktree_list__`
// only reads, and `__worktree_evict_deps__` deletes inside the worktree and
// never touches the root's `.git`, so neither is fenced: refusing a read would
// leave the sweep with no inventory for that tick and buy nothing.
func worktreeCommandWritesRootBookkeeping(command string) bool {
	switch command {
	case worktreeEnsureCommand, worktreeRemoveCommand, worktreeSnapshotDeleteCommand:
		return true
	default:
		return false
	}
}

func runWorktreeDeviceCommand(ctx context.Context, cmd commandMsg) (string, error) {
	// The root-use fence, read side. A root restore holds it across its
	// re-check AND its switch (§4.8), so a command that would write the same
	// repository's bookkeeping in that window is refused.
	//
	// The main repository is peeked out of the raw args rather than read off
	// each request type: one decode cannot drift from the structs, and a
	// request whose own validation will reject it is refused on its own terms
	// below. A restore is exempt because it is the fence's HOLDER.
	if worktreeCommandWritesRootBookkeeping(cmd.Command) {
		var peek struct {
			MainRepo string `json:"mainRepo"`
		}
		if derr := decodeEnvSetupArgs(cmd.Args, &peek); derr == nil {
			if repo := strings.TrimSpace(peek.MainRepo); repo != "" && isRootUseFenced(repo) {
				return "", fmt.Errorf("%s refused: platform work holds the root-use fence for %s", cmd.Command, repo)
			}
		}
	}

	var result any
	var err error
	switch cmd.Command {
	case worktreeEnsureCommand:
		var req worktreeEnsureRequest
		if err = decodeEnvSetupArgs(cmd.Args, &req); err == nil {
			result, err = ensureWorktree(ctx, req)
		}
	case worktreeListCommand:
		var req worktreeListRequest
		if err = decodeEnvSetupArgs(cmd.Args, &req); err == nil {
			result, err = listWorktrees(ctx, req)
		}
	case worktreeRemoveCommand:
		var req worktreeRemoveRequest
		if err = decodeEnvSetupArgs(cmd.Args, &req); err == nil {
			result, err = removeWorktree(ctx, req)
		}
	case worktreeEvictDepsCommand:
		var req worktreeEvictDepsRequest
		if err = decodeEnvSetupArgs(cmd.Args, &req); err == nil {
			result, err = evictWorktreeDeps(ctx, req)
		}
	case rootRestoreCommand:
		var req rootRestoreRequest
		if err = decodeEnvSetupArgs(cmd.Args, &req); err == nil {
			result, err = restoreRootCheckout(ctx, req)
		}
	case worktreeSnapshotDeleteCommand:
		var req worktreeSnapshotDeleteRequest
		if err = decodeEnvSetupArgs(cmd.Args, &req); err == nil {
			result, err = deleteWorktreeSnapshot(ctx, req)
		}
	default:
		err = fmt.Errorf("unknown worktree command %q", cmd.Command)
	}
	if err != nil {
		return "", fmt.Errorf("%s: %s", cmd.Command, redactSensitiveData(err.Error()))
	}
	return encodeRedactedJSON(result)
}

// ─── shared input validation ────────────────────────────────────────────────

// resolveMainRepoPath validates the root checkout a dispatch names. It must be
// absolute, exist, be a git checkout, and NOT sit inside an `aixwt` directory —
// a worktree is never a main repository, and treating one as the main repo
// would aim `.git/worktrees` bookkeeping at the wrong place.
func resolveMainRepoPath(mainRepo string) (string, error) {
	mainRepo = strings.TrimSpace(mainRepo)
	if mainRepo == "" {
		return "", policyRefusal(ruleMainRepoMissing, "the dispatch named no main repository")
	}
	if !filepath.IsAbs(mainRepo) {
		return "", policyRefusal(ruleMainRepoNotAbsolute, fmt.Sprintf("main repository %q is not absolute", mainRepo))
	}
	mainRepo = filepath.Clean(mainRepo)
	if pathHasWorktreeRootSegment(mainRepo) {
		return "", policyRefusal(ruleMainRepoInsideAixwt,
			fmt.Sprintf("%q sits inside an %s directory, so it is a worktree and not a main repository", mainRepo, worktreeRootSegment))
	}
	if !isGitCheckout(mainRepo) {
		return "", policyRefusal(ruleMainRepoNotCheckout, fmt.Sprintf("%q is not a git checkout", mainRepo))
	}
	return mainRepo, nil
}

// openMainRepository looks at the root checkout a dispatch names before git works
// there: that it is one (resolveMainRepoPath, openGitRepository), that this computer
// lets the platform use it (repository_registry.go; mayAsk: a person may be asked),
// and that its settings name no program git would run for us (git_settings.go).
//
// Git calls with the returned context work on that repository. The path is the
// dispatch's own, cleaned.
func openMainRepository(ctx context.Context, named string, mayAsk bool) (context.Context, string, error) {
	mainRepo, err := resolveMainRepoPath(named)
	if err != nil {
		return ctx, "", err
	}
	repo, err := openGitRepository(ctx, mainRepo)
	if err == nil {
		err = admitRepository(ctx, repo, mayAsk)
	}
	if err == nil {
		_, err = repo.settingsOptions(ctx, repo.place(), false)
	}
	if err != nil {
		return ctx, "", err
	}
	return withGitRepository(ctx, repo), mainRepo, nil
}

func remoteOrDefault(remote string) string {
	if r := strings.TrimSpace(remote); r != "" {
		return r
	}
	return "origin"
}

// checkGitNames refuses a name that git does not take for a branch or a remote: the
// rules of `git check-ref-format`, and no leading dash, which would make it an option.
// An absent name is for the caller to refuse.
func checkGitNames(names ...string) error {
	for _, name := range names {
		if name != "" && !isGitName(name) {
			return policyRefusal(ruleRefNameUnsafe, fmt.Sprintf("%q is not a name git takes for a branch or a remote", name))
		}
	}
	return nil
}

func isGitName(name string) bool {
	if name == "@" || strings.HasPrefix(name, "-") || strings.HasSuffix(name, ".") ||
		strings.Contains(name, "..") || strings.Contains(name, "@{") || strings.ContainsAny(name, " ~^:?*[\\") ||
		strings.ContainsFunc(name, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return false
	}
	return !slices.ContainsFunc(strings.Split(name, "/"), func(part string) bool {
		return part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock")
	})
}

// safeRefNamePattern is what a rescue ref may look like. Deliberately narrow:
// a ref name reaches `git push` as an argument, and `..`, a trailing `.lock`, a
// leading or trailing `/` and a leading `-` are all either refused by git or
// change what the command means.
//
// It anchors the first character of the WHOLE ref, which is always the `a` of
// `aix/`, so on its own it says nothing about the later components. Each one is
// checked separately by safeRefComponent below — git's rule is per component,
// and reading this pattern as if it covered them is what let
// `aix/rescue/<feature>/.github-7b3c91` through.
var safeRefNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,159}$`)

// safeRefComponent reports whether one `/`-separated piece of a ref is one git
// will accept: git refuses a component that begins with a dot, and one that
// ends with a dot is the same class of trap as a trailing `.lock`.
//
// A LEADING DASH IS FINE HERE and refusing it was an over-correction. Git
// documents that a dash may begin a ref component, and every ref this
// validator sees starts with `aix/` — the argument reaching git is
// `HEAD:refs/heads/aix/rescue/<feature>/<repo>`, so a dash deeper in it can
// never be read as an option. Refusing it instead blocked every removal of a
// worktree whose folder legitimately begins with `-` (which the path policy
// explicitly permits), rescue push or not. The guard against an
// option-looking ARGUMENT belongs where an argument is built, not here.
// (Codex, PR #230.)
func safeRefComponent(part string) bool {
	if part == "" {
		return false
	}
	return !strings.HasPrefix(part, ".") && !strings.HasSuffix(part, ".")
}

// plainRefName is the ref-name rule that the rescue branch (validateRescueRef)
// and the remote a submodule's pin is read from (submoduleParentOf) share, so
// the two cannot drift apart. s passes when
// safeRefNamePattern matches it (letters, digits, `.`, `_`, `-` and `/`), it
// holds no `..` and has no `.lock` ending, and every component passes
// safeRefComponent, which refuses an empty one (`//`, a trailing `/`) and one
// that starts or ends with a dot. Anything else (`:`, `^`, `~`, `@{`, a space)
// is refused by git or is revision syntax, which would make the name some
// other commit than that ref's tip.
func plainRefName(s string) bool {
	if !safeRefNamePattern.MatchString(s) || strings.Contains(s, "..") || strings.HasSuffix(s, ".lock") {
		return false
	}
	for _, part := range strings.Split(s, "/") {
		if !safeRefComponent(part) {
			return false
		}
	}
	return true
}

// branchNamePattern is every character a branch may have that the server works on:
// letters, marks and digits of any script, and seven signs.
var branchNamePattern = regexp.MustCompile(`^[\p{L}\p{N}_][\p{L}\p{M}\p{N}._/#+@-]*$`)

// isSafeBranchName is the server's own rule for a branch, shared-constants
// isSafeGitBranchName: a team names its default branch as it likes, and a name that is
// taken there and not here proves nothing for ever.
func isSafeBranchName(name string) bool {
	return len(name) <= 240 && utf8.RuneCountInString(name) <= 160 && name != "HEAD" &&
		isGitName(name) && branchNamePattern.MatchString(name) &&
		!slices.ContainsFunc(strings.Split(name, "/"), func(part string) bool {
			return strings.HasPrefix(part, "-") || strings.HasSuffix(part, ".")
		})
}

// refComponentFromFolder turns a repository FOLDER name into something usable
// as a ref component. The only case needing work is a leading dot: `.github`
// is an ordinary repository, its worktree folder is legal, and
// `aix/rescue/<feature>/.github-7b3c91` is not a ref git will create.
//
// Leading dots are stripped rather than escaped, and that stays unique because
// of the discriminator: `.github` and `github` are different repositories, so
// their folders carry different 6-hex suffixes and `github-<a>` can never
// collide with `github-<b>`. Without the discriminator this would have been a
// silent collision between two repositories' rescue branches.
func refComponentFromFolder(folder string) string {
	return strings.TrimLeft(folder, ".")
}

func validateRescueRef(ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", policyRefusal(ruleRescueRefUnsafe, "no rescue branch named")
	}
	if !strings.HasPrefix(ref, "aix/rescue/") {
		return "", policyRefusal(ruleRescueRefUnsafe,
			fmt.Sprintf("rescue branch %q must start with aix/rescue/", ref))
	}
	// The one ref-name rule, per COMPONENT too, because that is how git's rules
	// work and the pattern alone cannot express it: a dot-leading component is
	// refused by `git push`, and a repository folder may legally begin with a
	// dot (`.github`).
	if !plainRefName(ref) {
		return "", policyRefusal(ruleRescueRefUnsafe,
			fmt.Sprintf("rescue branch %q is not a ref name git will accept", ref))
	}
	return ref, nil
}

// ─── __worktree_ensure__ ────────────────────────────────────────────────────

type worktreeCompanionSpec struct {
	MainRepo      string `json:"mainRepo"`
	Path          string `json:"path"`
	DefaultBranch string `json:"defaultBranch"`
	Remote        string `json:"remote"`
}

// worktreeDepsSpec is one ecosystem's per-checkout dependency directory. For
// `go`, `maven`, `gradle` and `nuget` there is nothing per checkout at all, so
// the server sends no spec and preparation is a no-op (§4.3.1).
type worktreeDepsSpec struct {
	Ecosystem      string `json:"ecosystem"`
	Dir            string `json:"dir"`
	Lockfile       string `json:"lockfile"`
	InstallOptions string `json:"installOptions"`
	Method         string `json:"method"`
	// ScanRelocatable asks for the clone gate of §4.3.1. `relocatable` is a
	// property of the TREE ON DISK, never of the ecosystem, and it defaults to
	// false — including for node_modules.
	ScanRelocatable bool `json:"scanRelocatable"`
}

type worktreeEnsureRequest struct {
	Root          string `json:"root"`
	MainRepo      string `json:"mainRepo"`
	Path          string `json:"path"`
	Branch        string `json:"branch"`
	DefaultBranch string `json:"defaultBranch"`
	Remote        string `json:"remote"`
	// Fetch defaults to true. The object store is shared, so one fetch in the
	// main checkout serves every worktree.
	Fetch *bool `json:"fetch"`
	// Detach makes this a COMPANION: detached at <remote>/<default>, never a
	// checkout of the default branch (the root holds that branch, and git
	// refuses one branch in two worktrees).
	Detach bool `json:"detach"`
	// CopyUntracked is the approved allowlist, seeded ONCE at creation. A branch
	// reset takes out what its target would not ignore (worktree_reset_ignored.go).
	CopyUntracked []string `json:"copyUntracked"`
	// UseWorktreeInclude also seeds what the root checkout's `.worktreeinclude`
	// names (worktree_include.go), on the same two occasions.
	UseWorktreeInclude bool `json:"useWorktreeInclude"`
	// Seeded is what the registry entry records having seeded already. Files
	// named here are REPORTED, never re-copied.
	Seeded     []string                `json:"seeded"`
	Deps       []worktreeDepsSpec      `json:"deps"`
	MarkDeps   bool                    `json:"markDeps"`
	Companions []worktreeCompanionSpec `json:"companions"`
	// Submodules is nil for "detect": a NEW worktree whose checkout declares
	// `.gitmodules` gets `git submodule update --init --recursive`. An explicit
	// false skips it, so a repository whose submodules are optional (or whose
	// owner says so in `.aix/worktree.yml`) is not made to clone them.
	Submodules *bool `json:"submodules"`
	// EnforceGitFloor asks this computer to refuse a NEW worktree, and a new
	// companion, while its git is below worktreeMinGitVersion: rule
	// git_too_old, with nothing created (worktreeGitFloorGate). Without it such
	// a worktree is created as before, with a git_too_old note. terminal-service
	// sends it only under TERMINAL_WORKTREE_GIT_FLOOR=enforce, and only to a
	// computer that reports `capabilities.worktree.gitVersion`. An older desktop
	// app ignores it and creates the worktree. The reuse of an existing worktree
	// is never refused.
	//
	// It also decides the submodules of a new worktree on a git that lacks a
	// submodule security fix (gitSubmoduleSafe): with it they are left out,
	// reason git_unpatched; without it they are checked out, with a note.
	EnforceGitFloor bool `json:"enforceGitFloor"`
	// RefuseOtherBranch refuses a worktree that is not on Branch, rule
	// wrong_branch; without it (and without ResetBranchToRemote) that is a note.
	RefuseOtherBranch bool `json:"refuseOtherBranch"`
	// ResetBranchToRemote moves Branch to the remote's own branch, or to its
	// default branch when the remote has no such branch, after a fetch that runs
	// even when Fetch is false (worktree_branch_reset.go). terminal-service sends
	// it only to a computer that reports `capabilities.worktree.branchReset`.
	// Ignored with Detach.
	ResetBranchToRemote bool `json:"resetBranchToRemote"`
	// RestoreSnapshotRef names a snapshot of this folder (worktree_snapshot.go)
	// whose files and staged state are put back, after any reset and before
	// seeding (worktree_restore.go). RestoreSnapshotCommit, when sent, is the
	// commit it must point at. terminal-service sends them only to a computer
	// that reports `capabilities.worktree.restoreSnapshot`.
	RestoreSnapshotRef    string `json:"restoreSnapshotRef"`
	RestoreSnapshotCommit string `json:"restoreSnapshotCommit"`
	// RestoreSnapshotSince, in epoch milliseconds of the server's clock, is when it
	// sent a removal of this folder whose answer it never got. This computer looks
	// for the work that was saved since then, and restores it like one that
	// RestoreSnapshotRef names (worktree_restore_since.go). Never with that field or
	// ResetBranchToRemote, and only to the same computers.
	RestoreSnapshotSince *int64 `json:"restoreSnapshotSince"`
}

type worktreeSeedReport struct {
	File  string `json:"file"`
	State string `json:"state"`
}

type worktreeDepsReport struct {
	Ecosystem          string                 `json:"ecosystem"`
	Dir                string                 `json:"dir"`
	State              string                 `json:"state"`
	LockfileSha256     string                 `json:"lockfileSha256,omitempty"`
	MarkerSha256       string                 `json:"markerSha256,omitempty"`
	Marked             bool                   `json:"marked,omitempty"`
	BaselineEntries    int                    `json:"baselineEntries,omitempty"`
	BaselineComplete   bool                   `json:"baselineComplete,omitempty"`
	TreeDigestComplete bool                   `json:"treeDigestComplete,omitempty"`
	Relocatable        *relocatableScanResult `json:"relocatable,omitempty"`
	Error              string                 `json:"error,omitempty"`
}

type worktreeCompanionResult struct {
	Path     string `json:"path"`
	Created  bool   `json:"created,omitempty"`
	Advanced bool   `json:"advanced,omitempty"`
	Diverged bool   `json:"diverged,omitempty"`
	Dirty    bool   `json:"dirty,omitempty"`
	Head     string `json:"head,omitempty"`
	Target   string `json:"target,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Error    string `json:"error,omitempty"`
	// FetchFailed says this companion's own repository could not be fetched, so
	// Target was resolved against whatever remote ref that checkout already
	// held. Reported rather than fatal: the ref may be current enough, and the
	// server needs to know the difference between "advanced to the newest
	// default branch" and "advanced to the newest one we could see".
	FetchFailed bool   `json:"fetchFailed,omitempty"`
	FetchError  string `json:"fetchError,omitempty"`
	// FetchSkipped says the REQUEST opted out of fetching, so no network call
	// was attempted. Distinct from FetchFailed on purpose: "we chose not to
	// look" and "we looked and could not see" imply different things about how
	// stale Target may be, and collapsing them would make an offline run look
	// like a broken one.
	FetchSkipped bool `json:"fetchSkipped,omitempty"`

	// gitFloorNote is worktreeGitFloorGate's note for a companion this call
	// created on a git below the floor, without enforceGitFloor. Not on the
	// wire: ensureWorktree moves it into the ensure's own notes, once per
	// ensure, beside the one the worktree's own creation adds.
	gitFloorNote string
	// notes go the same way.
	notes []string
}

// worktreeSubmoduleResult is what a NEW worktree's submodules did. Absent
// entirely when the checkout declares none, so a repository without them says
// nothing rather than reporting a zero.
type worktreeSubmoduleResult struct {
	// Present is whether `.gitmodules` exists in the worktree.
	Present bool `json:"present"`
	// Initialised is whether every declared submodule is now checked out.
	Initialised bool `json:"initialised,omitempty"`
	// Count is how many submodule paths git reports as populated.
	Count int `json:"count,omitempty"`
	// Reason names WHY this is not initialised, in the vocabulary the server
	// records: `disabled`, `gitmodules_not_a_file`, `git_unpatched`,
	// `timed_out`, `failed`, `none_registered`.
	Reason string `json:"reason,omitempty"`
	Error  string `json:"error,omitempty"`
}

type worktreeEnsureResult struct {
	Path       string   `json:"path"`
	Rel        string   `json:"rel"`
	Branch     string   `json:"branch"`
	Head       string   `json:"head"`
	Detached   bool     `json:"detached"`
	Dirty      bool     `json:"dirty"`
	DirtyPaths []string `json:"dirtyPaths,omitempty"`
	// Ahead and Behind count against the remote's own branch ("branch"), or
	// against its default branch while the remote has none ("default"):
	// AheadBehindAgainst says which (wtAheadBehind). HasUpstream is git's own
	// upstream, which neither reads.
	Ahead              int    `json:"ahead"`
	Behind             int    `json:"behind"`
	AheadBehindAgainst string `json:"aheadBehindAgainst,omitempty"`

	HasUpstream bool `json:"hasUpstream"`
	Registered  bool `json:"registered"`
	Created     bool `json:"created"`
	Fetched     bool `json:"fetched"`
	DepsReady   bool `json:"depsReady"`

	// What ResetBranchToRemote did. BranchSynced: HEAD is at the target this
	// call fetched, moved there or not. BranchReset: the branch moved, from
	// BranchResetFrom to BranchResetTo, which BranchResetTarget
	// (`<remote>/<branch>`) names. RescueBranch: the local branch that saved the
	// old tip, when no remote ref held it.
	BranchSynced      bool   `json:"branchSynced,omitempty"`
	BranchReset       bool   `json:"branchReset,omitempty"`
	BranchResetFrom   string `json:"branchResetFrom,omitempty"`
	BranchResetTo     string `json:"branchResetTo,omitempty"`
	BranchResetTarget string `json:"branchResetTarget,omitempty"`
	RescueBranch      string `json:"rescueBranch,omitempty"`

	// SnapshotRestore is absent when the request asked for no saved work. Every
	// answer to one with RestoreSnapshotSince has it: without it the server takes
	// this app for one that does not know the field.
	SnapshotRestore *worktreeSnapshotRestoreResult `json:"snapshotRestore,omitempty"`

	Deps        []worktreeDepsReport      `json:"deps,omitempty"`
	Submodules  *worktreeSubmoduleResult  `json:"submodules,omitempty"`
	SeededNow   []string                  `json:"seededNow,omitempty"`
	SeedSources map[string]string         `json:"seedSources,omitempty"` // path to seedSourceOwner or seedSourceWorktreeInclude
	SeedSkipped []worktreeSeedSkip        `json:"seedSkipped,omitempty"`
	SeedReports []worktreeSeedReport      `json:"seedReports,omitempty"`
	Companions  []worktreeCompanionResult `json:"companions,omitempty"`
	Notes       []string                  `json:"notes,omitempty"`
}

// worktreeEnsureBeforeCreationHold runs when an ensure that found its path
// absent is about to take the creation hold (holdWorktreeCreation). A test
// seam: a test lets a removal of the same path move the folder back there.
var worktreeEnsureBeforeCreationHold = func() {}

// ensureWorktreeInTurn is §4.4 steps 1–5, for the ensure that has the worktree's
// turn (ensureWorktree, worktree_ensure_turn.go). ctx ends with the command; the
// making and the reset run on the turn's own.
func ensureWorktreeInTurn(ctx context.Context, req worktreeEnsureRequest, turn *worktreeTurn) (worktreeEnsureResult, error) {
	command := ctx
	branch, defaultBranch := strings.TrimSpace(req.Branch), strings.TrimSpace(req.DefaultBranch)
	onBranch := branch != "" && !req.Detach
	resetting := req.ResetBranchToRemote && onBranch
	fetchDisabled := req.Fetch != nil && !*req.Fetch
	// A reset only ever follows a fetch of this call, so it overrides `fetch`.
	fetch := worktreeFetchOutcome{Skipped: fetchDisabled && !resetting}
	var res worktreeEnsureResult
	if len(req.Companions) > maxEnsureCompanions {
		return res, fmt.Errorf("too many companions (%d, max %d)", len(req.Companions), maxEnsureCompanions)
	}
	if len(req.Deps) > maxEnsureDepsSpecs {
		return res, fmt.Errorf("too many dependency specs (%d, max %d)", len(req.Deps), maxEnsureDepsSpecs)
	}
	if len(req.CopyUntracked) > maxSeedFiles || len(req.Seeded) > maxSeedFiles {
		return res, fmt.Errorf("too many allowlisted untracked files (max %d)", maxSeedFiles)
	}
	wt, err := resolveWorktreePath(req.Root, req.Path)
	if err != nil {
		return res, err
	}
	if err := checkRestoreRequest(wt, req); err != nil {
		return res, err
	}
	remote := remoteOrDefault(req.Remote)
	if err := checkGitNames(remote, branch, defaultBranch); err != nil {
		return res, err
	}
	turn.does("opening its repository, which a person at this computer may first have to allow")
	ctx, mainRepo, err := openMainRepository(ctx, req.MainRepo, true)
	if err != nil {
		return res, err
	}
	turn.does("preparing it")
	res.Path, res.Rel = wt.Abs, wt.Rel

	if wt.Exists {
		notes, jerr := turn.joinMoved(ctx, mainRepo, branch, req.Detach)
		if jerr != nil {
			return res, jerr
		}
		res.Notes = append(res.Notes, notes...)
		cleared, cerr := turn.clearUnfinished(ctx, mainRepo, &req, &res)
		if cerr != nil {
			return res, cerr
		}
		wt.Exists = !cleared
	}
	if wt.Exists {
		notes, lerr := clearLeftLocks(ctx, worktreeRecordOf(mainRepo, wt.Abs), gitLockPatience)
		res.Notes = append(res.Notes, notes...)
		if lerr != nil {
			return res, lerr
		}
	}

	// A NEW worktree needs the remote: without one its branch could never be
	// pushed, even when that branch already exists here. A worktree that stands
	// is reused whatever the remote says, because it may hold work that a run
	// moved to another computer would leave behind.
	remoteIs, noRemote := usableRemote(ctx, mainRepo, remote)
	if !wt.Exists {
		if noRemote != nil {
			return res, noRemote
		}
		// The disk floor, ahead of the fetch: that fills a disk as well.
		if derr := checkWorktreeCreateDiskFloor(wt.Root); derr != nil {
			return res, derr
		}
	}

	// Step 1: one fetch in the main checkout serves every worktree. A failed one
	// is a note while the branch is already here (assertWorktreeBaseRef). A
	// stalled one ends while there is still time to create or to say so.
	if !fetch.Skipped {
		ferr := noRemote
		if ferr == nil {
			_, ferr = wtRunGitIn(ctx, mainRepo, worktreeFetchBudget(ctx), wtFetchArgs([]string{"--prune"}, remote)...)
		}
		if ferr != nil {
			fetch.Err = ferr
			res.Notes = append(res.Notes, "fetch failed: "+ferr.Error()+lockInTheWayOf(ferr, gitRepositoryOf(ctx).shared))
		} else {
			res.Fetched = true
		}
	}
	if noRemote == nil {
		own := branch
		if req.Detach {
			own = ""
		}
		fetch.fetchWhatThePlainOneLeft(ctx, mainRepo, remote, remoteIs, own, defaultBranch)
		res.Notes = append(res.Notes, fetch.notes(ctx)...)
	}
	var resetTarget worktreeResetTarget
	if resetting {
		if resetTarget, err = freshWorktreeResetTarget(ctx, mainRepo, remote, branch, defaultBranch, fetch); err != nil {
			return res, err
		}
	}

	entries, err := wtListWorktrees(ctx, mainRepo)
	if err != nil {
		return res, err
	}
	_, registered := wtFindWorktree(entries, wt.Abs)
	res.Registered = registered

	// A root inside a git checkout (WORKTREE_CONFIG_AND_PORTABILITY.md §7
	// invariant 2). Computed ONCE and used two different ways on purpose:
	// creation is REFUSED, while a worktree that already exists is only
	// REPORTED.
	//
	// Retro-refusing an existing worktree would strand it rather than fix
	// anything — the run would fall back to the root checkout, which is the very
	// sharing worktrees exist to stop, and `__worktree_remove__` has to keep
	// working so the sweep can still clean the directory up. So the rule stops
	// the hole growing and the note tells the owner it is there.
	//
	// THE CONTRACT, in full:
	//   - creating a worktree under such a root is refused, and so is
	//     RECREATING a registered one whose directory is gone — that would build
	//     exactly the nested tree the rule exists to stop;
	//   - the refusal returns BEFORE the stale admin record is cleared, so a
	//     nested root never loses git's bookkeeping either;
	//   - a registered worktree that already exists is reused and reported;
	//   - neither the refusal nor the note carries a path. Both travel to the
	//     server; the paths go only to the local agent.log.
	parentErr := assertWorktreeParentOutsideRepository(wt.Root)

	var names branchNames
	switch {
	case wt.Exists && !registered:
		// Never clobber a directory git does not know about: it may be a
		// person's folder that happens to sit at this path.
		return res, policyRefusal(rulePathNotRegistered,
			fmt.Sprintf("%s exists but git has no worktree registered there; refusing to touch it", wt.Abs))
	case !wt.Exists:
		if parentErr != nil {
			return res, parentErr
		}
		// The git floor (D34), for a NEW worktree only, and BEFORE the stale
		// admin record is cleared: a refusal changes nothing on disk or in
		// git's bookkeeping. Reuse, listing and removal never read the version.
		gitNote, gerr := worktreeGitFloorGate(req.EnforceGitFloor)
		if gerr != nil {
			return res, gerr
		}
		if gitNote != "" {
			res.Notes = append(res.Notes, gitNote)
		}
		// The branch's name beside the others, and the ref it is cut from, also
		// BEFORE anything changes: past this point `git worktree add` would answer
		// its raw "invalid reference".
		if onBranch {
			if names, err = lookAtBranchNames(ctx, mainRepo, remote, branch, entries, fetch); err != nil {
				return res, err
			}
			res.Notes = append(res.Notes, names.notes...)
		}
		if names.stored.name == "" {
			// A reset without a default branch has its own refusal, below.
			berr := assertWorktreeBaseRef(ctx, mainRepo, remote, req, fetch)
			if berr != nil && !(resetting && worktreePolicyRuleOf(berr) == ruleDefaultBranchUnknown) {
				return res, berr
			}
		}
		// Nor is a worktree created for a reset that has nothing to reset to.
		if resetting && resetTarget.Sha == "" {
			return res, noWorktreeResetTargetError(remote, branch, defaultBranch)
		}
		// Not while a removal holds this feature folder (worktree_trash.go),
		// also BEFORE the stale admin record is cleared: a removal that has
		// moved this very path into the trash still reads that record, and
		// may put the folder back. Held until the turn's work ends, so no
		// removal takes the folder while the record is cleared and the
		// worktree made.
		worktreeEnsureBeforeCreationHold()
		if ctx, err = turn.work(ctx, "checking git's records"); err != nil {
			return res, err
		}
		// What was read before the hold may be stale by now: a removal of this
		// path that had it in the trash (so it read as absent, and git still
		// listed it) may have found a write there and moved it back, then let
		// go of the folder, just before the hold. With the hold taken no
		// removal can move it again, so the path is read once more here, and
		// a folder standing there now refuses the creation with nothing
		// changed: clearing the "stale" record would take the record of a
		// worktree that is back on disk, with a write in it, and
		// `git worktree add` would then fail on the path that exists.
		if _, lerr := os.Lstat(wt.Abs); !errors.Is(lerr, fs.ErrNotExist) {
			if lerr != nil {
				return res, fmt.Errorf("not creating the worktree %s: whether something stands at its path cannot be read (%v); nothing was changed", wt.Abs, lerr)
			}
			return res, fmt.Errorf("not creating the worktree %s: it is on disk again (a removal of it moved it back while this ensure started); nothing was changed, so ensure it again", wt.Abs)
		}
		// Pointers left in the trash (worktree_trash.go), over every root the
		// reaper knows and this one, also BEFORE the stale admin record is
		// cleared and before createWorktree's `git worktree add`: git gives a
		// freed admin name to the next worktree of the same repository folder
		// name, so while one cannot be unlinked nothing is created, and nothing
		// of git's bookkeeping is removed either.
		if perr := trashPointersPendingError(ctx, wt.Root); perr != nil {
			return res, perr
		}
		if registered {
			res.Notes = append(res.Notes,
				"git had a registered worktree at this path with no directory on disk; recreating")
			// The record cleared below is the last that says where a write an
			// earlier removal kept for its owner is (worktree_trash.go).
			if held := heldTrashEntriesOf(wt); len(held) > 0 {
				res.Notes = append(res.Notes, fmt.Sprintf(
					"an earlier removal of this path kept a folder in this root's worktree trash for its owner, because a write landed in it while it was being removed (%s); it is never deleted automatically",
					strings.Join(held, ", ")))
				logLocalOnly("[worktree-trash] recreating %s; its earlier removal kept %s in %s for its owner",
					wt.Abs, strings.Join(held, ", "), trashDirOf(wt.Root))
			}
			if adminDir, aerr := findAdminDirForPath(mainRepo, wt.Abs); aerr == nil && adminDir != "" {
				cleared := false
				if since := req.RestoreSnapshotSince; since != nil {
					if cleared, err = clearRecordOfSavedWork(ctx, mainRepo, wt, adminDir, *since); err != nil {
						return res, err
					}
				}
				if !cleared {
					if cerr := clearStaleAdminRecord(ctx, mainRepo, adminDir, wt.Abs); cerr != nil {
						return res, cerr
					}
				}
			}
		}
		// git's records are read AGAIN now: the list read before the clear
		// above still names this very path as holding the branch, and
		// createWorktree would refuse the recreation on it.
		if entries, err = wtListWorktrees(ctx, mainRepo); err != nil {
			return res, err
		}
		// A record of another platform worktree whose folder is gone, still
		// holding the branch, is cleared under the same safeguards. Never for
		// a companion, which is detached and holds no branch.
		if !req.Detach {
			cleared, notes, herr := clearVanishedBranchHolder(ctx, mainRepo, wt, req.Branch, entries)
			res.Notes = append(res.Notes, notes...)
			if herr != nil {
				return res, herr
			}
			if cleared {
				if entries, err = wtListWorktrees(ctx, mainRepo); err != nil {
					return res, err
				}
			}
		}
		if cerr := createWorktree(ctx, mainRepo, wt, req, remote, entries, names, fetch, &res); cerr != nil {
			return res, cerr
		}
		res.Created = true
		res.Registered = true
	}

	looking := req.RestoreSnapshotSince != nil
	if looking {
		// Before anything is read of it, so that no removal saves or takes the folder
		// between the look and what follows from it.
		if ctx, err = turn.work(ctx, "looking for the work that was saved before it was removed"); err != nil {
			return res, err
		}
	}

	// Step 3 / 5: report state. Read strictly: a branch read that ran out of time is
	// not a detached HEAD.
	branchDecides := onBranch && (req.RefuseOtherBranch || resetting)
	state, serr := readBranchState(ctx, wt.Abs)
	if serr != nil {
		return res, serr
	}
	state, back, err := withLostBranchBack(ctx, mainRepo, wt, worktreeRecordOf(mainRepo, wt.Abs), state, readBranchState)
	if err != nil {
		return res, err
	}
	if back != "" {
		res.Notes = append(res.Notes, back)
	}
	if branchDecides && state.Branch != branch {
		return res, wrongBranchError(state, branch)
	}
	if state.Head == "" {
		return res, branchWithoutCommitError(state.Branch)
	}
	// Before seeding and the submodules, so both start from the tree it leaves.
	if resetting {
		if resetTarget.Sha == "" {
			return res, noWorktreeResetTargetError(remote, branch, defaultBranch)
		}
		if ctx, err = turn.work(ctx, "resetting its branch to "+resetTarget.Ref); err != nil {
			return res, err
		}
		if state, err = resetWorktreeBranchToRemote(ctx, mainRepo, wt, req, resetTarget, state, &res); err != nil {
			return res, err
		}
	}
	// A making that goes on has found it already (goOnRestoring).
	if looking && req.RestoreSnapshotRef == "" {
		if res.SnapshotRestore, err = findUnheardSnapshot(ctx, mainRepo, wt, &req, turn.making != nil); err != nil {
			return res, err
		}
	}
	checkOutSubmodules := func() {
		turn.does("checking out its submodules")
		_, unpatched := submoduleGitVersion()
		res.Submodules = initSubmodules(ctx, wt, req.Submodules, unpatched && req.EnforceGitFloor)
		if res.Submodules.attempted() {
			noteUnpatchedSubmoduleGit(&res)
		}
	}
	// Before the saved work, when there is some: a restore that is cut off is finished
	// by the next ensure, and no submodule is half checked out then.
	restoring := req.RestoreSnapshotRef != ""
	if restoring && res.Created {
		checkOutSubmodules()
	} else if turn.making != nil && !res.Created {
		// The next ensure, which answers for the whole making.
		res.Created, res.Submodules = true, submodulesNow(ctx, wt, req)
	}
	// Before seeding, which never replaces a file: a saved `.env` wins over the
	// root checkout's copy.
	if restoring {
		if ctx, err = turn.work(ctx, "putting its saved work back"); err != nil {
			return res, err
		}
		restored, detail, rerr := restoreParkedSnapshot(ctx, mainRepo, wt, req, state, turn)
		if rerr == nil && restored.Outcome == snapshotRestoreRestored {
			state, rerr = readBranchState(ctx, wt.Abs)
		}
		if rerr != nil {
			return res, rerr
		}
		if restored.Reason != "" {
			res.Notes = append(res.Notes, fmt.Sprintf("%s was not restored (%s): %s", restored.Ref, restored.Reason, detail))
		}
		res.SnapshotRestore = restored
	}
	res.Branch, res.Head, res.Detached = state.Branch, state.Head, state.Detached
	res.Dirty, res.DirtyPaths = state.Dirty, state.DirtyPaths
	if state.unopened != nil {
		res.Notes = append(res.Notes, state.unopened.Error()+"; it counts as uncommitted work")
	}
	res.HasUpstream = state.HasUpstream
	if state.Branch != "" {
		own := state.Branch
		if fetch.named[own].answer == branchAbsent {
			own = "" // what is left of it here is not on the remote any more
		}
		res.Ahead, res.Behind, res.AheadBehindAgainst = wtAheadBehind(ctx, wt.Abs, remote, own, defaultBranch)
	}
	if onBranch && state.Branch != branch {
		res.Notes = append(res.Notes,
			fmt.Sprintf("worktree is on %q, not the expected %q", state.Branch, branch))
	}

	if parentErr != nil {
		res.Notes = append(res.Notes, parentInsideRepositoryNote())
	}

	// Step 4: seeding — ONCE, at creation only. Every further step of a making
	// belongs in this block, or, when seeding must find what it wrote, before it as
	// the restore does, and always before the block's last line: until finishMaking the
	// worktree counts as unfinished, and an error takes it away again. A step that
	// writes files names them first (willPutInto), and says when they are whole
	// (didPutInto).
	if res.Created {
		turn.does("copying the approved files")
		if err := seedNewWorktree(ctx, mainRepo, wt, req, turn, &res); err != nil {
			return res, err
		}
		worktreeMakingStep("seeded")
		if !restoring {
			checkOutSubmodules()
		}
		if err := turn.finishMaking(); err != nil {
			return res, err
		}
	} else {
		res.Submodules = submodulesNow(ctx, wt, req)
	}
	res.SeedReports = reportSeededFiles(ctx, mainRepo, wt, req.Seeded)

	// Step 4: companions.
	for _, c := range req.Companions {
		if own, cerr := resolveWorktreePath(req.Root, c.Path); cerr == nil && sameWorktreePath(own, wt) {
			res.Notes = append(res.Notes, "a companion was skipped: its path is this worktree's own")
			continue
		}
		// The same switch the top-level fetch above honours (a reset overrides
		// it there only), and the same git floor.
		turn.does("the companion worktree " + filepath.ToSlash(c.Path))
		companion := ensureCompanion(command, req.Root, c, turn, !fetchDisabled, req.EnforceGitFloor)
		// The note is about this computer's git, not about one worktree, so an
		// ensure that created several below the floor carries it once.
		if companion.gitFloorNote != "" && !slices.Contains(res.Notes, companion.gitFloorNote) {
			res.Notes = append(res.Notes, companion.gitFloorNote)
		}
		for _, note := range companion.notes {
			res.Notes = append(res.Notes, "companion "+filepath.ToSlash(c.Path)+": "+note)
		}
		res.Companions = append(res.Companions, companion)
	}

	// Step 4: reconcile (and optionally record) dependency provenance.
	res.Deps, res.DepsReady = reconcileDeps(wt, req.Deps, req.MarkDeps)
	return res, nil
}

// wrongBranchError is the refusal of a worktree that is not on the branch the
// request names.
func wrongBranchError(state wtWorktreeState, want string) error {
	return policyRefusal(ruleWrongBranch, wrongBranchDetail(state, want))
}

func wrongBranchDetail(state wtWorktreeState, want string) string {
	if state.Branch != "" {
		return fmt.Sprintf("worktree is on %q, expected %q", state.Branch, want)
	}
	return fmt.Sprintf("worktree is on a detached HEAD at %s, expected %q", state.Head[:min(7, len(state.Head))], want)
}

// branchHeldByRootError is the refusal of a branch the root checkout has checked
// out. Switching a person's checkout is theirs to do, so it names the command.
func branchHeldByRootError(mainRepo, branch, defaultBranch string) error {
	remedy := "switch it to its default branch"
	if defaultBranch != "" {
		remedy = fmt.Sprintf(`clear it with: git -C "%s" switch %s`, mainRepo, defaultBranch)
	}
	return policyRefusal(ruleBranchHeldByRoot, fmt.Sprintf("the root checkout %s holds %q; %s", mainRepo, branch, remedy))
}

// createWorktree is §4.4 step 2. It NEVER resets a ref.
//
// `git worktree add -B` is documented as "create or reset a branch": on a local
// branch holding unpushed commits it MOVES the ref and discards the only named
// reference to those commits. That is not hypothetical during the Phase 1
// transition — today's author creates the feature branch in the root checkout,
// so an unpushed local branch of exactly this name is the EXPECTED inherited
// state. So the three cases are: attach an existing local branch unchanged,
// track a remote-only one into a new local branch, or branch from the default
// without tracking it: an upstream of <remote>/<default> would make a plain
// push aim there, and commits already on <remote>/<branch> read as unpushed.
// The ahead/behind report then tells the run what to reconcile.
//
// Its one caller, ensureWorktreeInTurn, has already refused the creation while a
// removal holds the feature folder (holdWorktreeCreation, which it holds until
// this returns, so no removal takes the folder meanwhile) or a `.git` pointer
// in the trash could not be unlinked (trashPointersPendingError,
// worktree_trash.go): the `git worktree add` below would take the admin name
// such a removal, or such a pointer, may still name.
//
// entries must be git's records as read AFTER every record the ensure cleared
// (its own path's stale one, and any vanished holder of the branch,
// clearVanishedBranchHolder). A list read before a clear still names the
// cleared path as holding the branch, and refused every recreation of a
// worktree whose folder had been deleted ("already holds", the incident behind
// branch_held_by_worktree). The check below stays as the last guard.
func createWorktree(ctx context.Context, mainRepo string, wt resolvedWorktreePath,
	req worktreeEnsureRequest, remote string, entries []gitWorktreeEntry, names branchNames, fetch worktreeFetchOutcome, res *worktreeEnsureResult) error {
	defaultBranch := strings.TrimSpace(req.DefaultBranch)
	branch := strings.TrimSpace(req.Branch)

	if runtime.GOOS == "windows" {
		// Deep node_modules under a worktree path easily passes MAX_PATH 260.
		if err := allowLongPathsInClone(ctx, mainRepo); err != nil {
			res.Notes = append(res.Notes, "could not set core.longpaths: "+err.Error())
		}
	}
	if err := makeFeatureFolder(wt); err != nil {
		return fmt.Errorf("creating the feature folder %s: %w", filepath.Dir(wt.Abs), err)
	}

	if req.Detach {
		if defaultBranch == "" {
			return defaultBranchUnknownError(false)
		}
		target := remote + "/" + defaultBranch
		return runWorktreeAdd(ctx, mainRepo, wt, target, "--detach")
	}
	if branch == "" {
		return errors.New("branch is required unless detach is set")
	}

	// A ref held elsewhere: refuse with the REASON rather than git's raw
	// `fatal: '<branch>' is already used by worktree at …`.
	for _, e := range entries {
		if e.Branch != branch {
			continue
		}
		if sameFolder(e.Path, mainRepo) {
			return branchHeldByRootError(mainRepo, branch, defaultBranch)
		}
		return branchHeldByLiveWorktreeError(branch, e.Path)
	}

	local, err := wtRevParse(ctx, mainRepo, "refs/heads/"+branch)
	if err != nil {
		return err
	}
	if names.stored.name != "" && local != names.stored.sha {
		if _, err := wtGit(ctx, mainRepo, "update-ref", "-m", putBackMessage, "refs/heads/"+branch,
			names.stored.sha, cmp.Or(local, strings.Repeat("0", len(names.stored.sha)))); err != nil {
			return err
		}
		local = names.stored.sha
		res.Notes = append(res.Notes, fmt.Sprintf("git had stored the branch %q as %q. It was put back; no commit was lost.",
			branch, names.stored.name))
	}
	if local != "" {
		// Attach it UNCHANGED. No -b, no -B, no reset.
		return runWorktreeAdd(ctx, mainRepo, wt, branch)
	}
	remoteExists, err := fetch.onRemote(ctx, mainRepo, remote, branch)
	if err != nil {
		return err
	}
	if remoteExists {
		return runWorktreeAdd(ctx, mainRepo, wt, remote+"/"+branch, fetch.trackOption(remote, branch), "-b", branch)
	}
	if defaultBranch == "" {
		return defaultBranchUnknownError(true)
	}
	return runWorktreeAdd(ctx, mainRepo, wt, remote+"/"+defaultBranch, "--no-track", "-b", branch)
}

// allowLongPathsInClone turns core.longpaths on in the clone's own settings, unless they
// say so already: git writes the whole file anew for every setting, also for one it holds,
// and a power cut in that moment can damage it. A clone in which somebody turned the
// setting off gets it turned on, because git could not check a deep folder out without it.
func allowLongPathsInClone(ctx context.Context, mainRepo string) error {
	// Settings that cannot be read are written to: git then says what is wrong.
	if on, err := wtGitRead(ctx, mainRepo, "config", "--local", "--type=bool", "--get", "core.longpaths"); err == nil && on == "true" {
		return nil
	}
	_, err := wtGit(ctx, mainRepo, "config", "core.longpaths", "true")
	return err
}

// makeFeatureFolder makes `<root>/aixwt/<feature>` when it is absent. Below the
// root it goes through no link.
func makeFeatureFolder(wt resolvedWorktreePath) error {
	if err := os.MkdirAll(wt.Root, 0o755); err != nil {
		return err
	}
	folder, err := makeDirsWithin(wt.Root, filepath.Dir(wt.Abs), 0o755)
	folder.Close()
	return err
}

// ensureCompanion adds a missing companion detached at <remote>/<default>, and
// ADVANCES an existing one only when both hold: its working tree is clean, AND
// its HEAD is an ancestor of the newly fetched ref.
//
// "Clean" alone is not enough. A detached HEAD can hold commits an earlier run
// made while the working tree looks pristine, and re-detaching would leave them
// reachable only through the reflog. A companion that has diverged, or that has
// local modifications, is left EXACTLY as it is and reported — nothing in the
// platform should ever have committed in a companion, so this is a signal, not
// a case to resolve silently.
//
// A MISSING companion passes the git floor first, as the worktree itself does
// (worktreeGitFloorGate): with enforceGitFloor, a git below it refuses the
// companion with its rule as the Reason and nothing created; without it, the
// companion is created and the note goes to the ensure's notes.
//
// holding is the turn of the worktree whose companion it is.
func ensureCompanion(
	ctx context.Context,
	root string,
	c worktreeCompanionSpec,
	holding *worktreeTurn,
	fetchRemotes bool,
	enforceGitFloor bool,
) worktreeCompanionResult {
	out := worktreeCompanionResult{Path: c.Path}
	wt, err := resolveWorktreePath(root, c.Path)
	if err != nil {
		out.Error = err.Error()
		out.Reason = worktreePolicyRuleOf(err)
		return out
	}
	out.Path = wt.Abs
	remote := remoteOrDefault(c.Remote)
	defaultBranch := strings.TrimSpace(c.DefaultBranch)
	mainRepo := ""
	if err = checkGitNames(remote, defaultBranch); err == nil {
		ctx, mainRepo, err = openMainRepository(ctx, c.MainRepo, true)
	}
	if err != nil {
		out.Error = err.Error()
		out.Reason = worktreePolicyRuleOf(err)
		return out
	}
	// A companion is a worktree like any other: one ensure at a time, and complete
	// or not there (worktree_ensure_turn.go, worktree_unfinished.go).
	turn, err := takeWorktreeTurn(ctx, wt, holding)
	if err != nil {
		out.Error = err.Error()
		out.Reason = worktreePolicyRuleOf(err)
		return out
	}
	defer turn.giveBack()
	defer turn.stop()
	// Read again: the turn may have been waited for.
	_, lerr := os.Lstat(wt.Abs)
	if wt.Exists = lerr == nil; wt.Exists {
		if out.notes, err = turn.joinMoved(ctx, mainRepo, "", true); err != nil {
			out.Error = err.Error()
			out.Reason = worktreePolicyRuleOf(err)
			return out
		}
		cleared, cerr := turn.clearUnfinished(ctx, mainRepo, &worktreeEnsureRequest{}, &worktreeEnsureResult{})
		if cerr != nil {
			out.Error = cerr.Error()
			out.Reason = worktreePolicyRuleOf(cerr)
			return out
		}
		wt.Exists = !cleared
	}
	if wt.Exists {
		// Only a companion that has to move needs its locks, and git says so then.
		notes, _ := clearLeftLocks(ctx, worktreeRecordOf(mainRepo, wt.Abs), 0)
		out.notes = append(out.notes, notes...)
	}
	if defaultBranch == "" {
		err := defaultBranchUnknownError(false)
		out.Error = err.Error()
		out.Reason = worktreePolicyRuleOf(err)
		return out
	}
	// The disk floor of a missing companion, ahead of its fetch, as above.
	if !wt.Exists {
		if derr := checkWorktreeCreateDiskFloor(wt.Root); derr != nil {
			out.Error = derr.Error()
			out.Reason = worktreePolicyRuleOf(derr)
			return out
		}
	}
	// FETCH THIS COMPANION'S OWN REPOSITORY FIRST. Step 1 of the ensure
	// sequence fetches the top-level repository, and a companion is usually a
	// different checkout with its own object store — so without this the target
	// below resolves against whatever stale
	// `refs/remotes/<remote>/<defaultBranch>` that checkout happens to hold.
	//
	// That is the exact failure §4.4 step 4 exists to prevent: a companion
	// created weeks ago, or advanced against a stale ref, has the feature
	// building and testing against default-branch code that moved. Fetching per
	// companion is the only way to know, because the object store is per
	// checkout. (Codex, PR #229.)
	//
	// wtGitNetwork, NOT wtGit: this is a network call, and the ordinary local
	// timeout would cancel a slow fetch and let the code proceed against the
	// very stale ref the fetch exists to refresh — a silent version of the bug
	// rather than a fix for it. The top-level fetch already uses this wrapper.
	//
	// Skipped when the request opts out of fetching. `fetch` is the one network
	// switch an ensure has, so a caller using it for an offline or
	// deterministic run must not be made to reach every companion's remote.
	// `fetchSkipped` keeps that distinguishable from a fetch that was tried and
	// failed, because the two mean different things about how stale the target
	// below may be. (Both: Codex, PR #230.)
	fetch := worktreeFetchOutcome{Skipped: !fetchRemotes}
	if fetchRemotes {
		// A failed fetch is NOT fatal: the ref may still be good enough, and
		// refusing a whole refresh because one companion's network call failed
		// is worse than proceeding and reporting. The staleness is then bounded
		// by whatever the last successful fetch left, and `fetchFailed` says so.
		remoteIs, ferr := usableRemote(ctx, mainRepo, remote)
		if ferr == nil {
			_, fetch.Err = wtGitNetwork(ctx, mainRepo, wtFetchArgs([]string{"--prune"}, remote)...)
			fetch.fetchWhatThePlainOneLeft(ctx, mainRepo, remote, remoteIs, defaultBranch)
			ferr = fetch.failureOf(defaultBranch)
		}
		if ferr != nil {
			out.FetchFailed = true
			out.FetchError = redactSensitiveData(ferr.Error())
		}
	} else {
		out.FetchSkipped = true
	}
	target, err := wtRevParse(ctx, mainRepo, "refs/remotes/"+remote+"/"+defaultBranch)
	if err != nil || target == "" || fetch.named[defaultBranch].answer == branchAbsent {
		out.Error = fmt.Sprintf("%s/%s does not exist locally", remote, defaultBranch)
		out.Reason = "default_branch_missing"
		return out
	}
	out.Target = target

	if !wt.Exists {
		// Before the feature folder is made, so a refusal creates nothing.
		gitNote, gerr := worktreeGitFloorGate(enforceGitFloor)
		if gerr != nil {
			out.Error = gerr.Error()
			out.Reason = worktreePolicyRuleOf(gerr)
			return out
		}
		// No new companion while a removal holds its feature folder, or while
		// a pointer in the trash cannot be unlinked (worktree_trash.go), as for
		// the worktree itself; and no removal of the folder while it is added.
		if ctx, err = turn.work(ctx, "checking git's records"); err != nil {
			out.Error = err.Error()
			return out
		}
		if perr := trashPointersPendingError(ctx, wt.Root); perr != nil {
			out.Error = perr.Error()
			return out
		}
		if err := makeFeatureFolder(wt); err != nil {
			out.Error = err.Error()
			return out
		}
		aerr := runWorktreeAdd(ctx, mainRepo, wt, target, "--detach")
		if aerr == nil {
			aerr = turn.finishMaking()
		}
		if aerr != nil {
			out.Error = aerr.Error()
			out.Reason = "add_failed"
			return out
		}
		out.Created = true
		out.Head = target
		out.gitFloorNote = gitNote
		return out
	}
	state, serr := wtReadState(ctx, wt.Abs)
	if serr != nil {
		out.Error = serr.Error()
		return out
	}
	out.Head, out.Dirty = state.Head, state.Dirty
	if state.Head == target {
		out.Reason = "already_current"
		return out
	}
	if state.Dirty || len(state.foreign) > 0 {
		// A repository inside it that was not looked into may hold edits too.
		out.Reason = "left_alone_dirty"
		return out
	}
	ancestor, aerr := wtIsAncestor(ctx, wt.Abs, state.Head, target)
	if aerr != nil {
		out.Error = aerr.Error()
		out.Reason = "ancestry_unknown"
		return out
	}
	if !ancestor {
		// It carries something of its own. Leave it and report; a rescue push
		// of those commits is the removal path's job (§9.2), not this one's.
		out.Diverged = true
		out.Reason = "left_alone_diverged"
		return out
	}
	// Work, like a reset: a git stopped in the middle leaves it half moved.
	if ctx, err = turn.work(ctx, "moving it to "+remote+"/"+defaultBranch); err != nil {
		out.Error = err.Error()
		return out
	}
	// --quiet: git ends a checkout with a list of what is changed, and looks into every
	// submodule for it (git_submodules.go).
	if _, cerr := wtRunGitIn(notingGit(ctx), wt.Abs, worktreeWorkLimit, "checkout", "--quiet", "--detach", target); cerr != nil {
		out.Error = cerr.Error()
		out.Reason = "advance_failed"
		return out
	}
	out.Advanced = true
	out.Head = target
	return out
}

// seedAllowlistedFiles copies the approved untracked files from the root
// checkout into a NEWLY CREATED worktree.
//
// Seeding happens ONCE, at creation, and never on a later refresh. §4.4 step 4
// runs on every refresh and these files are untracked, so re-copying the root's
// version would destroy work git cannot recover. "Copy when the destination is
// absent" is not enough either: an agent that deliberately DELETED an
// allowlisted file would have it silently restored, and the feature would run
// with configuration it had explicitly removed.
//
// A file is copied only when git ignores it in the NEW worktree, whose branch
// has a `.gitignore` of its own: one it does not ignore is an ordinary untracked
// file there, which a coding agent's `git add -A` commits and pushes. rulesHold is what
// a copied .gitignore must leave true (restoredStayIgnored).
func seedAllowlistedFiles(ctx context.Context, mainRepo string, wt resolvedWorktreePath, files []worktreeSeedFile, rulesHold seedRulesCheck, res *worktreeEnsureResult) {
	// A .gitignore that is copied counts for what is below it. So those go first, and the one
	// of a folder before those further down: each file is checked against the rules that it
	// will have here. core.excludesFile needs no such place, because every other rule goes
	// before what it says: it takes nothing out of what is ignored.
	files = slices.Clone(files)
	slices.SortStableFunc(files, func(a, b worktreeSeedFile) int { return cmp.Compare(seedRank(a.File), seedRank(b.File)) })
	for _, f := range files {
		rel, err := seedPathOf(f.File)
		if err != nil {
			res.skipSeed(f, seedSkipUnsafePath, err.Error())
			continue
		}
		if reason, err := copySeedFile(ctx, mainRepo, wt, rel, rulesHold); err != nil {
			res.skipSeed(f, reason, err.Error())
			continue
		}
		res.SeededNow = append(res.SeededNow, rel)
		if res.SeedSources == nil {
			res.SeedSources = map[string]string{}
		}
		res.SeedSources[rel] = f.Source
	}
}

// seedRank is a file's place in the order in which files are copied.
func seedRank(file string) int {
	if isGitignore(filepath.ToSlash(file)) {
		return strings.Count(filepath.ToSlash(file), "/")
	}
	return math.MaxInt
}

// copySeedFile copies the file at rel from the root checkout to the same path in
// the worktree, where it must be absent and ignored. A file that was not copied is an
// error, with its seedSkip reason.
//
// A coding agent reads what lands in the worktree, and one that worked in the root
// checkout, or a branch it pushed, decides what is on both sides. So neither side is
// reached through a link, nor is a hard link read: `config` -> `/etc` would copy a
// file from outside the checkout into the agent's hands, and a link in the worktree
// would write one outside it. Both are refused by the open itself (strict_dir.go).
func copySeedFile(ctx context.Context, mainRepo string, wt resolvedWorktreePath, rel string, rulesHold seedRulesCheck) (reason string, err error) {
	const inRoot, inWorktree = "in the root checkout", "in the worktree"
	// git answers for no path behind a link, so a link there is said first.
	if refuseLinkedComponents(wt.Abs, rel) != nil {
		return seedSkipLinkOrDirectory, fmt.Errorf("%s %s: it %w", rel, inWorktree, errStrictLink)
	}
	raw, info, err := readSeedFile(mainRepo, rel)
	if err != nil {
		var refusal *strictRefusal
		var large *strictTooLargeError
		reason = seedSkipReadFailed
		switch {
		case errors.Is(err, errStrictNotFolder):
			reason, err = seedSkipNotInRoot, fs.ErrNotExist
		case errors.Is(err, fs.ErrNotExist):
			reason = seedSkipNotInRoot
		case errors.As(err, &refusal):
			reason = seedSkipLinkOrDirectory
		case errors.As(err, &large):
			reason = seedSkipTooLarge
		}
		return reason, seedFileError(rel, inRoot, err)
	}
	if there, err := isOnDisk(wt.Abs, rel); err == nil && there {
		return seedSkipAlreadyExists, seedFileError(rel, inWorktree, fs.ErrExist)
	}
	mustBeIgnored := func() (reason string, err error) {
		ignored, err := wtPathIsIgnored(ctx, wt.Abs, rel)
		if err != nil {
			return seedSkipIgnoreCheckFailed, fmt.Errorf("whether git ignores %s in the worktree could not be read: %s", rel, worktreeGitDetail(mainRepo, err))
		}
		if !ignored {
			return seedSkipNotIgnored, fmt.Errorf("git does not ignore %s in the worktree", rel)
		}
		return "", nil
	}
	if reason, err := mustBeIgnored(); err != nil {
		return reason, err
	}
	dst := filepath.Join(wt.Abs, filepath.FromSlash(rel))
	if err := writeFileBelow(wt.Root, dst, raw, info.Mode()); err != nil {
		reason = seedSkipWriteFailed
		switch {
		case errors.Is(err, fs.ErrExist):
			reason = seedSkipAlreadyExists
		case errors.Is(err, errStrictLink):
			reason = seedSkipLinkOrDirectory
		}
		return reason, seedFileError(rel, inWorktree, err)
	}
	if !isGitignore(rel) {
		return "", nil
	}
	// Its rules count now, for itself too: `*` and then `!.gitignore` leaves it in the open.
	if reason, err = mustBeIgnored(); err == nil && rulesHold != nil {
		reason, err = rulesHold(rel)
	}
	if err != nil {
		if left := tryWorktreeMark(worktreeMarkPatience, func() error { return removeOneWithin(wt.Root, dst) }); left != nil {
			err = fmt.Errorf("%w, and it could not be taken out again: %s", err, withoutPaths(left))
		}
	}
	return reason, err
}

// seedFileError says why the file at rel was not copied, without the paths of this
// computer.
func seedFileError(rel, where string, err error) error {
	var large *strictTooLargeError
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("%s is not %s", rel, where)
	case errors.Is(err, fs.ErrExist):
		return fmt.Errorf("%s already exists %s", rel, where)
	case errors.As(err, &large):
		return fmt.Errorf("%s is %d bytes", rel, large.size)
	}
	return fmt.Errorf("%s %s: %s", rel, where, withoutPaths(err))
}

// reportSeededFiles says what became of the files the registry records having
// seeded: present, missing (an agent removed it on purpose — "absent because
// removed" must stay distinguishable from "never seeded"), differing,
// unreadable, or unsafe to read (a link). Reported only. Synchronising one is an
// explicit act.
//
// The two copies are compared by the blob git would store, and not only by bytes: a
// line ending the repository's own attributes convert is not a difference.
func reportSeededFiles(ctx context.Context, mainRepo string, wt resolvedWorktreePath, seeded []string) []worktreeSeedReport {
	var reports []worktreeSeedReport
	for _, file := range seeded {
		state := "unsafe"
		if rel, err := seedPathOf(file); err == nil {
			state, file = seededFileState(ctx, mainRepo, wt, rel), rel
		}
		reports = append(reports, worktreeSeedReport{File: file, State: state})
	}
	return reports
}

func seededFileState(ctx context.Context, mainRepo string, wt resolvedWorktreePath, rel string) string {
	have, _, err := readSeedFile(wt.Root, filepath.Join(wt.Rel, filepath.FromSlash(rel)))
	var refusal *strictRefusal
	var large *strictTooLargeError
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "missing"
	case errors.As(err, &refusal):
		return "unsafe"
	case errors.As(err, &large):
		return "differs" // a file this large was never seeded
	case err != nil:
		return "unreadable"
	}
	want, _, err := readSeedFile(mainRepo, rel)
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, errStrictNotFolder):
		return "present"
	case errors.As(err, &large):
		return "differs"
	case err != nil:
		return "unreadable"
	}
	same, err := sameBlob(ctx, mainRepo, filesOf(wt), rel, have, want)
	switch {
	case err != nil:
		return "unreadable"
	case !same:
		return "differs"
	}
	return "present"
}

// readSeedFile reads the file at rel under base, reached through no link.
func readSeedFile(base, rel string) ([]byte, fs.FileInfo, error) {
	folder, name, err := openStrictParent(base, rel)
	if err != nil {
		return nil, nil, err
	}
	defer folder.Close()
	return folder.readFile(name, maxSeedFileBytes)
}

// reconcileDeps compares each dependency directory's recorded lockfile digest
// with the worktree's current one, and records a marker when markDeps is set
// (which the server passes right after an install has run).
//
// Equal → ready. Different or MARKER ABSENT → install. Never trust the
// ecosystem's own record: a virtualenv, `vendor/bundle` and Mix's `deps` keep
// no portable one, so a check built on it would silently accept stale
// dependencies in exactly the ecosystems it cannot read.
func reconcileDeps(wt resolvedWorktreePath, specs []worktreeDepsSpec, markDeps bool) ([]worktreeDepsReport, bool) {
	ready := true
	var reports []worktreeDepsReport
	for _, spec := range specs {
		rep := worktreeDepsReport{Ecosystem: spec.Ecosystem, Dir: spec.Dir}
		cand, err := resolveInsideWorktree(wt, spec.Dir)
		if err != nil {
			rep.State, rep.Error = "unsafe", err.Error()
			ready = false
			reports = append(reports, rep)
			continue
		}
		abs := cand.Abs
		digest, derr := lockfileDigestFor(wt.Abs, spec.Lockfile)
		if derr != nil {
			rep.State, rep.Error = "unknown", derr.Error()
			ready = false
			reports = append(reports, rep)
			continue
		}
		rep.LockfileSha256 = digest
		info, serr := os.Lstat(abs)
		exists := serr == nil && info.IsDir() && !isWorktreeLink(info, abs)

		if markDeps && exists {
			marker, merr := recordDepsMarker(wt, spec, abs, digest)
			if merr != nil {
				rep.State, rep.Error = "unknown", merr.Error()
				ready = false
				reports = append(reports, rep)
				continue
			}
			rep.Marked = true
			rep.BaselineEntries = len(marker.Baseline)
			rep.BaselineComplete = marker.BaselineComplete
			rep.TreeDigestComplete = marker.TreeDigestComplete
			if spec.ScanRelocatable {
				if scan, scanErr := scanRelocatable(abs); scanErr == nil {
					rep.Relocatable = &scan
				}
			}
		}

		marker, merr := readDepsMarker(abs)
		switch {
		case !exists:
			rep.State = "absent"
			ready = false
		case merr != nil:
			rep.State, rep.Error = "unknown", merr.Error()
			ready = false
		case marker == nil:
			rep.State = "missing_marker"
			ready = false
		default:
			rep.MarkerSha256 = marker.LockfileSha256
			rep.BaselineEntries = len(marker.Baseline)
			rep.BaselineComplete = marker.BaselineComplete
			rep.TreeDigestComplete = marker.TreeDigestComplete
			if digest != "" && marker.LockfileSha256 == digest && marker.InstallOptions == spec.InstallOptions {
				rep.State = "ready"
			} else {
				rep.State = "stale"
				ready = false
			}
		}
		reports = append(reports, rep)
	}
	return reports, ready
}

// recordDepsMarker is the device half of `prepare`: it writes the provenance
// marker, its baseline manifest and its content digest for a directory the
// platform has just created or cloned.
func recordDepsMarker(wt resolvedWorktreePath, spec worktreeDepsSpec, abs, lockDigest string) (*depsProvenanceMarker, error) {
	baseline, complete, err := scanBaseline(abs)
	if err != nil {
		return nil, err
	}
	treeDigest, digestComplete, err := digestTree(abs)
	if err != nil {
		return nil, err
	}
	method := spec.Method
	if method == "" {
		method = "install"
	}
	marker := &depsProvenanceMarker{
		Version:            depsMarkerVersion,
		Ecosystem:          spec.Ecosystem,
		Dir:                filepath.Clean(abs),
		Worktree:           wt.Abs,
		LockfilePath:       spec.Lockfile,
		LockfileSha256:     lockDigest,
		InstallOptions:     spec.InstallOptions,
		Method:             method,
		Baseline:           baseline,
		BaselineComplete:   complete,
		TreeSha256:         treeDigest,
		TreeDigestComplete: digestComplete && complete,
	}
	marker.CreatedAt = time.Now().UTC()
	if err := writeDepsMarker(marker); err != nil {
		return nil, err
	}
	return marker, nil
}

// ─── __worktree_list__ ──────────────────────────────────────────────────────

type worktreeListRequest struct {
	Root      string   `json:"root"`
	MainRepos []string `json:"mainRepos"`
}

type worktreeListEntry struct {
	Path          string   `json:"path"`
	Rel           string   `json:"rel"`
	FeatureFolder string   `json:"featureFolder"`
	RepoFolder    string   `json:"repoFolder"`
	MainRepo      string   `json:"mainRepo"`
	Branch        string   `json:"branch,omitempty"`
	Head          string   `json:"head,omitempty"`
	Detached      bool     `json:"detached,omitempty"`
	Dirty         bool     `json:"dirty"`
	DirtyPaths    []string `json:"dirtyPaths,omitempty"`
	Ahead         int      `json:"ahead"`
	Behind        int      `json:"behind"`
	HasUpstream   bool     `json:"hasUpstream"`
	Locked        bool     `json:"locked,omitempty"`
	Prunable      bool     `json:"prunable,omitempty"`
	// Missing is a registered worktree whose directory is gone. Reported, never
	// pruned: `git worktree prune` would drop EVERY such record, including a
	// person's own worktree on an unmounted drive.
	Missing bool `json:"missing,omitempty"`
	// Unfinished is a worktree that is being made, or whose making was cut off
	// (worktree_unfinished.go). Its files are not looked at: git reads every one
	// that is not there yet as a deletion.
	Unfinished bool   `json:"unfinished,omitempty"`
	Error      string `json:"error,omitempty"`
}

type worktreeListResult struct {
	Root      string              `json:"root"`
	Worktrees []worktreeListEntry `json:"worktrees"`
	// OtherWorktreeCount counts registered worktrees that are NOT ours (they
	// do not match the path policy under this root). A count, never a path:
	// unknown worktrees are never touched at any level, and listing their
	// paths would invite a registry row that targets one.
	OtherWorktreeCount int      `json:"otherWorktreeCount"`
	Errors             []string `json:"errors,omitempty"`
}

func listWorktrees(ctx context.Context, req worktreeListRequest) (worktreeListResult, error) {
	res := worktreeListResult{Worktrees: []worktreeListEntry{}}
	if len(req.MainRepos) > maxListMainRepos {
		return res, fmt.Errorf("too many main repositories (%d, max %d)", len(req.MainRepos), maxListMainRepos)
	}
	root := strings.TrimSpace(req.Root)
	if root == "" || !filepath.IsAbs(root) {
		return res, policyRefusal(rulePathRootNotAbsolute, fmt.Sprintf("root %q must be absolute", req.Root))
	}
	res.Root = filepath.Clean(root)

	seen := map[string]bool{}
	for _, raw := range req.MainRepos {
		ctx, mainRepo, err := openMainRepository(ctx, raw, false)
		if err != nil {
			res.Errors = append(res.Errors, err.Error())
			continue
		}
		entries, lerr := wtListWorktrees(ctx, mainRepo)
		if lerr != nil {
			res.Errors = append(res.Errors, lerr.Error())
			continue
		}
		for i, e := range entries {
			if (i == 0 || sameName(e.Path, mainRepo)) && sameFolder(e.Path, mainRepo) {
				continue // the root checkout itself
			}
			wt, perr := resolveWorktreePath(res.Root, worktreeUnderRoot(res.Root, e.Path))
			if perr != nil {
				res.OtherWorktreeCount++
				continue
			}
			if seen[pathIdentityKey(wt.Abs)] {
				continue
			}
			seen[pathIdentityKey(wt.Abs)] = true
			row := worktreeListEntry{
				Path:          wt.Abs,
				Rel:           wt.Rel,
				FeatureFolder: wt.FeatureFolder,
				RepoFolder:    wt.RepoFolder,
				MainRepo:      mainRepo,
				Branch:        e.Branch,
				Head:          e.Head,
				Detached:      e.Detached,
				Locked:        e.Locked,
				Prunable:      e.Prunable,
			}
			if !wt.Exists {
				row.Missing = true
				res.Worktrees = append(res.Worktrees, row)
				continue
			}
			if u, unfinished := unfinishedWorktreeAt(mainRepo, wt); unfinished {
				if u.mark != nil && u.mark.unreadable != nil {
					row.Error = u.gitWorks()
				} else {
					row.Unfinished = true
				}
				res.Worktrees = append(res.Worktrees, row)
				continue
			}
			state, serr := wtReadState(ctx, wt.Abs)
			if serr != nil {
				row.Error = serr.Error()
				res.Worktrees = append(res.Worktrees, row)
				continue
			}
			row.Branch, row.Head, row.Detached = state.Branch, state.Head, state.Detached
			row.Dirty, row.DirtyPaths = state.Dirty, state.DirtyPaths
			row.Ahead, row.Behind, row.HasUpstream = state.Ahead, state.Behind, state.HasUpstream
			res.Worktrees = append(res.Worktrees, row)
		}
	}
	return res, nil
}
