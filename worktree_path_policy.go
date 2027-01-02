// File: worktree_path_policy.go
// -----------------------------------------------------------------------------
// The path policy every worktree built-in passes BEFORE it reads, writes or
// deletes anything (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md §4.2, §9.2).
//
// A worktree path is only ever `aixwt/<slug>-<key>/<repoFolder>` relative to the
// root the SERVER named on the dispatch, and it must sit under that root on
// disk. Three layers, because each catches what the others cannot:
//
//  1. the PATTERN — identical, character for character, to shared-constants
//     WORKTREE_RELATIVE_PATH_PATTERN. Written without a lookahead on purpose:
//     Go's RE2 engine has none, so anything unrepresentable here would drift
//     into two different rules on the two sides;
//  2. per-rule DIAGNOSTICS, so a refusal names the rule that failed rather than
//     saying "did not match". A test pins diagnostics and pattern to the same
//     verdict over a corpus, so they cannot disagree;
//  3. the LINK check. The pattern is lexical, so it cannot see that
//     `aixwt/<folder>` is itself a junction into a sibling checkout. Every
//     component is lstat'd, and the deepest existing ancestor's real path must
//     still resolve under the root's real path.
//
// Why the repository segment must END in `-<6 hex>`: a plain `[A-Za-z0-9._-]+`
// admits `.` and `..`, and `aixwt/<folder>/..` would then satisfy the boundary
// while naming the SHARED `aixwt` directory — one registry row aimed at every
// worktree on the computer instead of one repository. A trailing dot is the same
// class, because Windows strips it, so `repo.` and `repo` are one directory
// under two distinct registry paths. A segment that must end in `-<6 hex>`
// cannot be either, so both are closed by construction.
//
// The suffix is the repository discriminator (the server appends 6 hex of the
// repository id, because two checkouts can share a folder name), and its other
// job is this one. An earlier version instead required the segment to START
// alphanumeric, which closed the same two holes and silently locked out
// `.github`, `_repo` and `-repo` — all legal checkout folder names, `.github`
// being an ordinary repository in many organisations. Since this agent refuses
// to write a path that does not match, those repositories could not use
// worktree mode at all and nothing said why.
// -----------------------------------------------------------------------------

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

// worktreeRootSegment mirrors shared-constants WORKTREE_ROOT_SEGMENT.
const worktreeRootSegment = "aixwt"

// worktreeRepoSegmentMaxLength is the longest repository folder the pattern
// admits (57 name + 1 hyphen + 6 hex). A FIXED bound, never derived from
// anything installed.
const worktreeRepoSegmentMaxLength = 64

// worktreeRelativePathPattern is shared-constants WORKTREE_RELATIVE_PATH_PATTERN
// verbatim. Keep the two literally identical: the server derives the path from
// it and this agent refuses to write anywhere that does not match.
var worktreeRelativePathPattern = regexp.MustCompile(
	`^aixwt/[a-z0-9-]{1,24}-[0-9a-f]{12}/[A-Za-z0-9._-]{1,57}-[0-9a-f]{6}$`)

// worktreeFeatureFolderPattern is the `<slug>-<key>` half, split out for
// diagnostics only. The authority is worktreeRelativePathPattern.
var worktreeFeatureFolderPattern = regexp.MustCompile(`^[a-z0-9-]{1,24}-[0-9a-f]{12}$`)

// Policy rule names. They travel to the server in a refusal, so they are
// persisted vocabulary: renaming one is a contract change.
const (
	rulePathRootMissing       = "root_missing"
	rulePathRootNotAbsolute   = "root_not_absolute"
	rulePathMissing           = "path_missing"
	rulePathNotUnderRoot      = "path_not_under_root"
	rulePathSegmentCount      = "segment_count"
	rulePathRootSegment       = "root_segment"
	rulePathFeatureFolder     = "feature_folder"
	rulePathRepoEmpty         = "repo_segment_empty"
	rulePathRepoTraversal     = "repo_segment_traversal"
	rulePathRepoDiscriminator = "repo_segment_discriminator"
	rulePathRepoCharset       = "repo_segment_charset"
	rulePathRepoTooLong       = "repo_segment_too_long"
	rulePathPatternMismatch   = "pattern_mismatch"
	rulePathComponentIsLink   = "component_is_link"
	rulePathPathspecMagic     = "pathspec_magic"
	rulePathEscapesRootByLink = "escapes_root_by_link"
	rulePathRootUnreadable    = "root_unreadable"
	// The root does not exist, and the drive it was on is connected: its owner moved or
	// deleted it, and it does not come back by itself (worktree_moved_folder.go).
	rulePathRootGone = "root_gone"
	// A root INSIDE a git checkout. Refused on creation, reported on a worktree
	// that already exists — see assertWorktreeParentOutsideRepository.
	ruleParentInsideRepository = "parent_inside_repository"
	// An ensure whose branch git records in ANOTHER worktree that it may not
	// clear: one on disk, one that is not a platform path, a locked one, one of
	// ANOTHER feature (a different feature key), or one whose admin record
	// cannot be matched or keeps work (clearVanishedBranchHolder). A branch
	// the ROOT checkout holds is branch_held_by_root
	// (worktree_ensure_refusals.go).
	ruleBranchHeldByWorktree = "branch_held_by_worktree"
	// An ensure recreating a worktree whose folder is gone, while that path's
	// own stale admin record keeps work found nowhere else: submodule
	// repositories, a stopped operation's state, a ref of its own, staged
	// changes or a commit on no branch (adminRecordKeepsWorkError). The record
	// is left for a person.
	ruleStaleRecordKeepsWork = "stale_record_keeps_work"
	// An ensure that would CREATE a worktree this checkout's remote cannot give a
	// base (worktree_origin_check.go). The same words as shared-constants
	// WORKTREE_ENSURE_REFUSAL_RULES: terminal-service reads them and the run is
	// moved, retried or stopped on them, so renaming one is a wire change.
	//
	// The checkout has no URL for the remote.
	ruleRemoteMissing = "remote_missing"
	// The base ref is absent and the remote could not be asked for it: the fetch
	// failed, timed out or was disabled.
	ruleFetchFailed = "fetch_failed"
	// The remote answered that it has no such base branch.
	ruleBaseBranchMissing = "base_branch_missing"
	// An ensure that would CREATE a worktree on a volume below the hard floor
	// (worktree_disk_floor.go). The same wire word as the server's wait reason
	// and its runtime-readiness code, in a vocabulary of its own: none of the
	// three is derived from another.
	ruleDiskLow = "disk_low"
	// The two refusals of an owner's Discard by its binding to a review
	// (worktree_discard.go). terminal-service reads the word from the error text
	// and has the owner review again: a request without the review's digest or
	// head, and a HEAD that can be read where the review could not read it.
	ruleDiscardReviewMissing = "discard_review_missing"
	ruleDiscardReviewStale   = "discard_review_stale"
)

// worktreePolicyError is a refusal naming the rule that failed. Every
// destructive built-in returns one unchanged, so the server and the Computers
// tab can say WHICH rule refused rather than "invalid path".
type worktreePolicyError struct {
	Rule   string
	Detail string
}

func (e *worktreePolicyError) Error() string {
	if e.Detail == "" {
		return "path policy refused: " + e.Rule
	}
	return fmt.Sprintf("path policy refused (%s): %s", e.Rule, e.Detail)
}

func policyRefusal(rule, detail string) *worktreePolicyError {
	return &worktreePolicyError{Rule: rule, Detail: detail}
}

// worktreePolicyRuleOf returns the rule a refusal names, or "" for any other
// error. Callers report it without having to type-switch.
func worktreePolicyRuleOf(err error) string {
	for err != nil {
		if pe, ok := err.(*worktreePolicyError); ok {
			return pe.Rule
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return ""
		}
		err = u.Unwrap()
	}
	return ""
}

// resolvedWorktreePath is a path that passed every layer of the policy.
type resolvedWorktreePath struct {
	// Root is the cleaned absolute root the server named.
	Root string
	// Abs is the cleaned absolute worktree path.
	Abs string
	// Rel is the slash-separated path relative to Root (what the pattern matched).
	Rel string
	// FeatureFolder and RepoFolder are Rel's second and third segments.
	FeatureFolder string
	RepoFolder    string
	// Exists is whether Abs existed when the policy ran.
	Exists bool
}

// diagnoseWorktreeRelativePath names the first rule a candidate relative path
// breaks, or returns nil. Purely lexical and purely for the MESSAGE: the
// verdict must agree with worktreeRelativePathPattern, which
// TestWorktreeRelativePathDiagnosticsMatchPattern pins over a corpus.
func diagnoseWorktreeRelativePath(rel string) *worktreePolicyError {
	if rel == "" {
		return policyRefusal(rulePathMissing, "empty relative path")
	}
	segments := strings.Split(rel, "/")
	if len(segments) != 3 {
		return policyRefusal(rulePathSegmentCount,
			fmt.Sprintf("want aixwt/<feature>/<repo> (3 segments), got %d in %q", len(segments), rel))
	}
	if segments[0] != worktreeRootSegment {
		return policyRefusal(rulePathRootSegment,
			fmt.Sprintf("first segment must be %q, got %q", worktreeRootSegment, segments[0]))
	}
	if !worktreeFeatureFolderPattern.MatchString(segments[1]) {
		return policyRefusal(rulePathFeatureFolder,
			fmt.Sprintf("feature folder must be <=24 chars of [a-z0-9-] then -<12 hex>, got %q", segments[1]))
	}
	return diagnoseWorktreeRepoSegment(segments[2])
}

// diagnoseWorktreeRepoSegment names the rule a repository folder breaks. The
// order matters for the message only; the verdict is the pattern's.
func diagnoseWorktreeRepoSegment(seg string) *worktreePolicyError {
	if seg == "" {
		return policyRefusal(rulePathRepoEmpty, "repository segment is empty")
	}
	// `.`, `..`, `...`: an all-dot segment names the feature folder or the
	// shared aixwt directory, never a repository.
	if strings.Trim(seg, ".") == "" {
		return policyRefusal(rulePathRepoTraversal,
			fmt.Sprintf("repository segment %q names a directory above the repository", seg))
	}
	if len(seg) > worktreeRepoSegmentMaxLength {
		return policyRefusal(rulePathRepoTooLong,
			fmt.Sprintf("repository segment is %d characters, max %d", len(seg), worktreeRepoSegmentMaxLength))
	}
	for i := 0; i < len(seg); i++ {
		if !isWorktreeRepoChar(seg[i]) {
			return policyRefusal(rulePathRepoCharset,
				fmt.Sprintf("repository segment %q holds a character outside [A-Za-z0-9._-]", seg))
		}
	}
	// NO leading-character rule. The segment may start with a dot, an
	// underscore or a hyphen, because `.github`, `_repo` and `-repo` are legal
	// checkout folder names and `.github` is an ordinary repository in many
	// organisations. The safety an earlier leading-alphanumeric rule provided —
	// no `.`, no `..`, no trailing dot — now comes from the mandatory
	// discriminator below, which gives it without excluding anyone.
	if !hasWorktreeRepoDiscriminator(seg) {
		return policyRefusal(rulePathRepoDiscriminator,
			fmt.Sprintf("repository segment %q must end in -<%d hex>: the server appends a discriminator of the repository id, because two checkouts can share a folder name",
				seg, worktreeRepoDiscriminatorLength))
	}
	return nil
}

// worktreeRepoDiscriminatorLength mirrors the `[0-9a-f]{6}` in
// worktreeRelativePathPattern. A FIXED value, never derived.
const worktreeRepoDiscriminatorLength = 6

// hasWorktreeRepoDiscriminator reports whether seg ends in `-` followed by
// exactly worktreeRepoDiscriminatorLength lowercase hex characters, with at
// least one character of name before the hyphen.
//
// This is also what makes `.`, `..` and a trailing dot impossible, so it is not
// merely a naming convention: it is the deletion boundary's first half.
func hasWorktreeRepoDiscriminator(seg string) bool {
	if len(seg) < worktreeRepoDiscriminatorLength+2 {
		return false
	}
	hyphen := len(seg) - worktreeRepoDiscriminatorLength - 1
	if seg[hyphen] != '-' {
		return false
	}
	for i := hyphen + 1; i < len(seg); i++ {
		c := seg[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func isWorktreeAlnum(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

func isWorktreeRepoChar(c byte) bool {
	return isWorktreeAlnum(c) || c == '.' || c == '_' || c == '-'
}

// resolveWorktreePath is THE gate. Every built-in that reads, writes or deletes
// a worktree calls it first and uses only the paths it returns.
//
// root must be the absolute root recorded on the registry entry (never the
// current Default working directory setting — §4.5 "the recorded root wins").
// path may be absolute or relative to root; either way the CLEANED result has
// to be the three-segment pattern, which is what makes `..` unrepresentable.
func resolveWorktreePath(root, path string) (resolvedWorktreePath, error) {
	var out resolvedWorktreePath
	root = strings.TrimSpace(root)
	if root == "" {
		return out, policyRefusal(rulePathRootMissing, "the dispatch named no root")
	}
	if !filepath.IsAbs(root) {
		return out, policyRefusal(rulePathRootNotAbsolute, fmt.Sprintf("root %q is not absolute", root))
	}
	root = filepath.Clean(root)

	path = strings.TrimSpace(path)
	if path == "" {
		return out, policyRefusal(rulePathMissing, "the dispatch named no path")
	}

	abs := path
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(root, abs)
	}
	abs = filepath.Clean(abs)

	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return out, policyRefusal(rulePathNotUnderRoot,
			fmt.Sprintf("%q is not expressible under root %q", abs, root))
	}
	relSlash := filepath.ToSlash(rel)
	if relSlash == "." || relSlash == ".." || strings.HasPrefix(relSlash, "../") {
		return out, policyRefusal(rulePathNotUnderRoot,
			fmt.Sprintf("%q resolves to %q, outside root %q", path, relSlash, root))
	}

	if d := diagnoseWorktreeRelativePath(relSlash); d != nil {
		return out, d
	}
	// Belt and braces: the shared pattern is the authority. Reaching here with
	// a non-match would mean the diagnostics drifted from it, which is a bug in
	// this file rather than a bad dispatch — so it refuses loudly.
	if !worktreeRelativePathPattern.MatchString(relSlash) {
		return out, policyRefusal(rulePathPatternMismatch,
			fmt.Sprintf("%q passed the per-rule checks but not WORKTREE_RELATIVE_PATH_PATTERN", relSlash))
	}

	segments := strings.Split(relSlash, "/")
	out = resolvedWorktreePath{
		Root:          root,
		Abs:           abs,
		Rel:           relSlash,
		FeatureFolder: segments[1],
		RepoFolder:    segments[2],
	}
	if err := checkWorktreePathLinkFree(root, segments); err != nil {
		return resolvedWorktreePath{}, err
	}
	if _, statErr := os.Lstat(abs); statErr == nil {
		out.Exists = true
	}
	return out, nil
}

// checkWorktreePathLinkFree refuses when any component between the root and the
// worktree is a symlink or a Windows junction, and when the deepest existing
// component's real path leaves the root.
//
// The pattern cannot see this: `aixwt` or `aixwt/<folder>` can be a junction
// into a sibling checkout, and a lexically perfect path would then name
// somebody else's tree. A dependency directory is exactly where such a junction
// lives — following one emptied `local/node_modules` and two whole sibling
// repositories on 2026-09-17.
func checkWorktreePathLinkFree(root string, segments []string) error {
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		if gone := rootGoneError(root); gone != nil && errors.Is(err, fs.ErrNotExist) {
			return gone
		}
		// A root that cannot be resolved is not a root we delete under.
		return policyRefusal(rulePathRootUnreadable,
			fmt.Sprintf("root %q cannot be resolved: %v", root, err))
	}
	cur := root
	deepest := realRoot
	for _, seg := range segments {
		cur = filepath.Join(cur, seg)
		info, statErr := os.Lstat(cur)
		if statErr != nil {
			break // not created yet: nothing below it can be a link either
		}
		if isWorktreeLink(info, cur) {
			return policyRefusal(rulePathComponentIsLink,
				fmt.Sprintf("%q is a symlink or junction; the policy never writes or deletes through one", cur))
		}
		if resolved, rerr := filepath.EvalSymlinks(cur); rerr == nil {
			deepest = resolved
		}
	}
	if !isPathWithin(realRoot, deepest) {
		return policyRefusal(rulePathEscapesRootByLink,
			fmt.Sprintf("%q resolves to %q, outside root %q", cur, deepest, realRoot))
	}
	return nil
}

// worktreeParentWalkMaxDepth bounds the walk up from a root. A FIXED bound: a
// directory nested deeper than this is pathological, and a platform whose
// filepath.Dir failed to converge would otherwise spin for ever.
const worktreeParentWalkMaxDepth = 64

// enclosingRepositoryOf returns the deepest directory AT OR ABOVE dir that
// holds a `.git` entry, or "" when none does.
//
// `.git` as a FILE counts, because that is how git marks a LINKED worktree: a
// root inside somebody else's worktree is inside a repository just as surely as
// one inside its main checkout. Nothing is followed — a `.git` that is itself a
// symlink or a junction is still a repository marker, and lstat reads it
// without walking through it.
//
// A BARE repository has no `.git` and is deliberately not detected. It has no
// working tree, so nobody sets a working directory inside one, and a second
// heuristic (HEAD + objects + refs) would start refusing directories that
// merely resemble one.
//
// The walk is bounded by worktreeParentWalkCeiling, which is empty — and so
// bounds nothing — in production.
func enclosingRepositoryOf(dir string) string {
	return enclosingRepositoryWithin(dir, worktreeParentWalkCeiling)
}

// worktreeParentWalkCeiling stops the walk up from a root once it leaves this
// directory. EMPTY IN PRODUCTION, and set only by TestMain (to the suite's
// sandbox), so a `.git` that encloses the sandbox — a coding agent's temp
// folder inside its own worktree, a home folder that is a dotfiles repository —
// cannot turn every test into a parent_inside_repository refusal. It bounds
// pathHasWorktreeRootSegment the same way, for an `aixwt` folder above the
// sandbox.
//
// Deliberately NOT read from GIT_CEILING_DIRECTORIES. The rule protects the
// owner's data from their own later `git clean -ffdx`, which runs in THEIR shell,
// not in the agent's environment; an inherited variable must not be able to
// switch that protection off.
var worktreeParentWalkCeiling string

// pathHasWorktreeRootSegment reports whether any component of p is an `aixwt`
// directory, i.e. whether p is (inside) a worktree rather than a root checkout.
//
// Under the same test-only ceiling as the parent walk, the components p SHARES
// with the ceiling do not count: they belong to the host the suite runs on.
// A coding agent's own worktree lives under an `aixwt` folder, so a suite whose
// TEMP sits inside it would otherwise see every fixture repository as a
// worktree. Production leaves the ceiling empty, so every component counts
// there.
func pathHasWorktreeRootSegment(p string) bool {
	p = filepath.Clean(p)
	if ceiling := strings.TrimSpace(worktreeParentWalkCeiling); ceiling != "" {
		shared := filepath.Clean(ceiling)
		for i := 0; i < worktreeParentWalkMaxDepth && !isPathWithin(shared, p); i++ {
			parent := filepath.Dir(shared)
			if parent == shared {
				break
			}
			shared = parent
		}
		if isPathWithin(shared, p) {
			if rel, err := filepath.Rel(shared, p); err == nil {
				p = rel
			}
		}
	}
	for _, seg := range strings.Split(filepath.ToSlash(p), "/") {
		if strings.EqualFold(seg, worktreeRootSegment) {
			return true
		}
	}
	return false
}

// enclosingRepositoryWithin is enclosingRepositoryOf with an explicit ceiling.
// A walk is bounded only when it STARTS within its ceiling: it then stops as
// soon as it leaves it, before lstat-ing anything above. A walk that starts
// outside its ceiling, or has none, goes to the volume root as before (capped by
// worktreeParentWalkMaxDepth).
func enclosingRepositoryWithin(dir, ceiling string) string {
	cur := strings.TrimSpace(dir)
	if cur == "" {
		return ""
	}
	cur = filepath.Clean(cur)
	bounded := false
	if ceiling = strings.TrimSpace(ceiling); ceiling != "" {
		ceiling = filepath.Clean(ceiling)
		bounded = isPathWithin(ceiling, cur)
	}
	for i := 0; i < worktreeParentWalkMaxDepth; i++ {
		if bounded && !isPathWithin(ceiling, cur) {
			return ""
		}
		if _, err := os.Lstat(filepath.Join(cur, ".git")); err == nil {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
	return ""
}

// resolveWorktreeRootLinks resolves a root to where it PHYSICALLY is, component
// by component, following symlinks and Windows junctions alike.
//
// NOT filepath.EvalSymlinks, and this is measured rather than assumed: on
// Windows, EvalSymlinks returns a JUNCTION's own path unchanged — a junction is
// not reported as ModeSymlink since Go 1.23, which is the same fact
// `isWorktreeLink` exists for. So an EvalSymlinks-based check would have missed
// the aliasing shape that matters most here: a junction is what the 2026-09-17
// data loss was made of, and `mklink /J` needs no privilege, so it is the one a
// Windows developer actually creates.
//
// os.Readlink reads both. The walk starts at the volume root so a link in the
// MIDDLE of the path counts too, and each component is followed a bounded
// number of times so a link cycle cannot spin.
func resolveWorktreeRootLinks(root string) string {
	cleaned := filepath.Clean(root)
	if !filepath.IsAbs(cleaned) {
		return cleaned
	}
	vol := filepath.VolumeName(cleaned)
	parts := strings.FieldsFunc(
		filepath.ToSlash(strings.TrimPrefix(cleaned, vol)),
		func(r rune) bool { return r == '/' },
	)
	cur := vol + string(filepath.Separator)
	for _, part := range parts {
		cur = filepath.Join(cur, part)
		for i := 0; i < worktreeLinkHops; i++ {
			target, err := os.Readlink(cur)
			if err != nil || target == "" {
				break
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(cur), target)
			}
			cur = filepath.Clean(target)
		}
	}
	return cur
}

// worktreeLinkHops bounds how many links one component may chain through. A
// FIXED bound: a cycle would otherwise never return.
const worktreeLinkHops = 8

// assertWorktreeParentOutsideRepository refuses a root that sits inside a git
// checkout (WORKTREE_CONFIG_AND_PORTABILITY.md §7 invariant 2).
//
// WHY THIS IS A RULE AND NOT A PREFERENCE. Worktrees live at
// `<root>/aixwt/<feature>/<repo>`, so a root inside a repository puts every
// worktree we make inside that repository's WORKING TREE. Three things then go
// wrong at once, and all three happen to somebody else's data:
//
//  1. `git clean -ffdx` in the enclosing checkout deletes every worktree we
//     made (with one `-f` git skips a nested repository) — and that command
//     is in many repositories' own scripts;
//  2. the enclosing repository's `git status` lists our directories as
//     untracked, so the owner's tooling reads our scaffolding as their
//     uncommitted work;
//  3. a worktree of the same repository nested inside its own checkout is a
//     shape git itself does not expect, and the link-safe delete walk would be
//     recursing through a tree that holds a live `.git`.
//
// Our own layout never meets this case: the Default working directory sits
// ABOVE the root checkouts. A developer with ONE repository meets it
// immediately, by pointing the Default working directory at that repository —
// which is the obvious thing to do and is exactly who this rule is for.
//
// The remedy is in the message, because the owner is the only one who can
// apply it: the setting is theirs. THE PATHS ARE NOT: the refusal travels to
// the server as command output, so the root and the enclosing checkout go only
// to the local agent.log (logLocalOnly). The owner already knows which Default
// working directory they set.
func assertWorktreeParentOutsideRepository(root string) error {
	// BOTH SPELLINGS OF THE ROOT ARE CHECKED, because they fail in two different
	// ways and the policy deliberately ALLOWS an aliased root (see
	// checkWorktreePathLinkFree, which resolves it rather than refusing it).
	//
	//   - the path as recorded: a `.git` above it means `git clean -ffdx` in that
	//     repository deletes the alias, and every worktree we made becomes
	//     unreachable at the path the registry holds, even though the files are
	//     still somewhere;
	//   - the path RESOLVED: `/work/alias -> /repos/project/scratch` has no
	//     `.git` above `/work/alias`, yet the directories physically land inside
	//     `/repos/project`, where that same `git clean` deletes the files
	//     themselves. A lexical walk alone misses this entirely. (Codex P2, #263.)
	ceiling := worktreeParentWalkCeiling
	repo := enclosingRepositoryWithin(root, ceiling)
	if repo == "" {
		if resolved := resolveWorktreeRootLinks(root); resolved != filepath.Clean(root) {
			repo = enclosingRepositoryWithin(resolved, resolvedWalkCeiling(resolved, ceiling))
		}
	}
	if repo == "" {
		return nil
	}
	logLocalOnly("[worktree] path policy %s: the worktree root %q is inside the git checkout at %q",
		ruleParentInsideRepository, root, repo)
	return policyRefusal(ruleParentInsideRepository, parentInsideRepositoryRemedy)
}

// resolvedWalkCeiling is the ceiling for the walk over a root's RESOLVED
// spelling: the ceiling itself when the resolved root is still within it,
// otherwise the ceiling's own resolved spelling — the case where the ceiling is
// itself reached through a junction. Empty stays empty (production).
func resolvedWalkCeiling(resolvedRoot, ceiling string) string {
	if ceiling == "" || isPathWithin(ceiling, resolvedRoot) {
		return ceiling
	}
	return resolveWorktreeRootLinks(ceiling)
}

// parentInsideRepositoryRemedy is the whole server-bound text of a
// parent_inside_repository refusal: the rule's consequence and the remedy, and
// never a path (see assertWorktreeParentOutsideRepository).
const parentInsideRepositoryRemedy = "the worktree root is inside a git checkout, so worktrees would be created inside that repository's working tree, where `git clean -ffdx` deletes them and `git status` lists them as untracked. Point the Default working directory at a folder ABOVE your checkouts."

// parentInsideRepositoryNote is the note ensureWorktree attaches when it REUSES
// an existing worktree under such a root. Path-free for the same reason as the
// refusal.
func parentInsideRepositoryNote() string {
	return ruleParentInsideRepository +
		": reused; no new worktree will be created under this root, because " + parentInsideRepositoryRemedy
}

// isWorktreeLink reports whether an lstat'd path is a symlink or, on Windows, a
// junction. Since Go 1.23 a junction is not reported as ModeSymlink, so
// os.Readlink decides — the same rule isLinkEntry uses for npm's workspace
// links.
func isWorktreeLink(info os.FileInfo, full string) bool {
	if info.Mode()&os.ModeSymlink != 0 {
		return true
	}
	if runtime.GOOS == "windows" && (info.IsDir() || info.Mode()&os.ModeIrregular != 0) {
		if _, err := os.Readlink(full); err == nil {
			return true
		}
	}
	return false
}

// isPathWithin reports whether candidate is base or sits under it, comparing
// case-insensitively where the file system is.
func isPathWithin(base, candidate string) bool {
	rel, err := filepath.Rel(base, candidate)
	if err != nil {
		return false
	}
	rel = filepath.ToSlash(rel)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		rel = strings.ToLower(rel)
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, "../"))
}

// refuseLinkedComponents walks rel's directory components under base and
// refuses if any of them is a symlink or junction. Used where a path is READ
// through rather than resolved by resolveInsideWorktree, which walks only the
// worktree side.
//
// The final component is included: a linked file is as unwelcome as a linked
// directory above it, and a caller that wants to allow one can lstat it itself.
func refuseLinkedComponents(base, rel string) error {
	segments := strings.FieldsFunc(filepath.ToSlash(rel), func(r rune) bool { return r == '/' })
	cur := filepath.Clean(base)
	for _, seg := range segments {
		cur = filepath.Join(cur, seg)
		info, err := os.Lstat(cur)
		if err != nil {
			// Absent is not unsafe. The caller's own lstat reports it, with a
			// message about the file rather than about links.
			return nil
		}
		if isWorktreeLink(info, cur) {
			return policyRefusal(rulePathComponentIsLink,
				fmt.Sprintf("%s is a symlink or junction, so %s is not read through it", cur, rel))
		}
	}
	return nil
}

// resolvedCandidate is one path inside a worktree, resolved ONCE into the two
// forms its checks need: Abs for everything that touches the filesystem
// (lstat, baseline scan, digest, delete) and GitPath for everything asked of
// git (ls-files, status, check-ignore).
//
// They are returned together, and built from the same validated segments,
// because a proof is only a proof of the thing being deleted if both halves
// denote the same directory. Taking the git half straight from the server's
// string instead let the two drift: git reads its argument as a PATHSPEC, so
// `:(glob)x` or `node_modules/*` asks about a different set of paths than the
// one the delete targets, and `git ls-files -- <that>` coming back empty would
// read as "holds no tracked file".
type resolvedCandidate struct {
	Abs     string
	GitPath string
}

// resolveInsideWorktree validates a path the server named INSIDE a worktree —
// a dependency or build directory for eviction. Relative, no `..`, no
// component that is a link, and it must stay under the worktree.
//
// Separate from resolveWorktreePath because the shapes differ: a dependency
// directory may be nested (`packages/web/node_modules`), so it has no fixed
// segment count. What it shares is that nothing may traverse upward and nothing
// may be reached through a link.
func resolveInsideWorktree(wt resolvedWorktreePath, rel string) (resolvedCandidate, error) {
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return resolvedCandidate{}, policyRefusal(rulePathMissing, "no directory named inside the worktree")
	}
	if filepath.IsAbs(rel) || strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, `\`) {
		return resolvedCandidate{}, policyRefusal(rulePathNotUnderRoot,
			fmt.Sprintf("%q must be relative to the worktree", rel))
	}
	segments := strings.FieldsFunc(filepath.ToSlash(rel), func(r rune) bool { return r == '/' })
	if len(segments) == 0 {
		return resolvedCandidate{}, policyRefusal(rulePathMissing, "no directory named inside the worktree")
	}
	for _, seg := range segments {
		if strings.Trim(seg, ".") == "" {
			return resolvedCandidate{}, policyRefusal(rulePathRepoTraversal,
				fmt.Sprintf("%q holds the segment %q, which names a directory above it", rel, seg))
		}
		// A segment has to be a plain NAME, because the same segments become a
		// git pathspec below. A leading `:` opens pathspec magic (`:(glob)`,
		// `:!`, `:(icase)`), `*?[]` are wildcards, and `\` escapes inside git's
		// glob matching — each one would make git answer about something other
		// than the directory being deleted.
		//
		// Refusing costs nothing real: Windows forbids `*?:\` in a filename
		// outright, and no dependency or build directory on any platform is
		// named this way. A dispatch carrying one is malformed, so it is
		// refused loudly rather than normalised into something plausible.
		if strings.HasPrefix(seg, ":") || strings.ContainsAny(seg, "*?[]\\") {
			return resolvedCandidate{}, policyRefusal(rulePathPathspecMagic,
				fmt.Sprintf("%q holds the segment %q, which is a git pattern rather than a directory name", rel, seg))
		}
	}
	abs := filepath.Clean(filepath.Join(wt.Abs, filepath.Join(segments...)))
	if !isPathWithin(wt.Abs, abs) || abs == wt.Abs {
		return resolvedCandidate{}, policyRefusal(rulePathNotUnderRoot,
			fmt.Sprintf("%q resolves to %q, which is not inside the worktree", rel, abs))
	}
	cur := wt.Abs
	for _, seg := range segments {
		cur = filepath.Join(cur, seg)
		info, err := os.Lstat(cur)
		if err != nil {
			break
		}
		if isWorktreeLink(info, cur) {
			return resolvedCandidate{}, policyRefusal(rulePathComponentIsLink,
				fmt.Sprintf("%q is a symlink or junction; eviction never deletes through one", cur))
		}
	}
	// One list of segments, two forms. GitPath is slash-joined regardless of
	// platform because a pathspec always uses `/`, while Abs went through
	// filepath.Join and carries the OS separator.
	return resolvedCandidate{Abs: abs, GitPath: strings.Join(segments, "/")}, nil
}
