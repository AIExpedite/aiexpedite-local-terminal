// File: worktree_trash.go
// -----------------------------------------------------------------------------
// The two-phase delete of `__worktree_remove__`: rename the worktree into the
// trash, answer, and free the bytes in the background
// (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md §9.2.5 steps 10 to 12, "Rename
// before the record" and "The trash and the reaper"; build plan card T1.12).
//
// WHY. A removal used to delete the tree where it stood, one unlink per file,
// before it answered. Measured removal times reached 23.7 s on a Windows
// computer and 59.4 s on a Mac, against the 60 s the server waits. And the walk
// reads entries in name order, so `.git` went within the first few entries: an
// interrupted walk left a folder that the registration proof refuses
// (`not_registered`) and ensure will not recreate.
//
// NOW, after every proof and the second busy check, with the feature-folder
// fence still held (removeThroughTrash):
//
//  1. the worktree is RENAMED to `<root>/aixwt/.aix-trash/<entry>`: one rename
//     on the same volume, tried three times 200 ms apart. A rename refused
//     because something holds the folder answers busy `rename_denied`; on
//     Windows that is the probe, as the process scan is on Linux and macOS.
//     There is no in-place fallback;
//  2. `git status` of the entry against the admin record must find nothing: a
//     clean tree was proved, so anything there was written after the proofs.
//     Anything, or a check that cannot run, puts the folder back and answers
//     busy `changing`;
//  3. the entry's `.git` pointer, and each checked-out submodule's, is
//     unlinked BEFORE the admin record goes: git gives a freed admin directory
//     name to the next worktree of the same repository folder name, in any
//     feature, and a late git command in the entry would then act on that
//     worktree;
//  4. the one admin record (read again at that moment: still this worktree's),
//     the dependency markers and the emptied feature folder go, as they always
//     did;
//  5. the answer is `removed`, with `reclaim: "deferred"` and the entry's
//     name, and the reaper frees the bytes after it.
//
// RENAME BEFORE THE RECORD, NEVER THE REVERSE. A crash between the rename and
// the record leaves "registered, folder missing", which the next removal (its
// folder-already-gone branch) and the next ensure both heal. A crash between
// the rename and the pointer unlink leaves a pointer in the trash, so the
// reaper (the boot reap included), the folder-already-gone branch and every
// worktree creation unlink pending pointers first; one that cannot be
// unlinked refuses the creation. Such an entry's check after the rename may
// not have finished, so the sweep runs it first, and keeps the entry as
// `.held` when it finds a write. The root is remembered before the rename, so
// the boot reap finds it. While a removal runs, no worktree is created in its
// feature folder (worktreeCreationFencedError).
//
// THE REAPER DELETES THE CHILDREN OF A DIRECTORY, so it is narrow by
// construction. It deletes only a real directory whose name is its own pattern
// (`<12 hex>-<6 hex>-<base36 nanoseconds>`), under an `aixwt` and a
// `.aix-trash` that are not links, whose `.git` is not a directory or a link,
// proved again at the moment of each deletion, and it deletes with the
// link-safe walk. Everything else under `.aix-trash` (a name of another shape,
// a link, a `.held` entry) is counted and never deleted. `.aix-trash` starts
// with a dot and the feature-folder pattern admits none, so no worktree path
// can ever name it.
//
// The trash is IN MEMORY ONLY for what a removal is doing now (trashActive);
// what must outlive a restart is on disk: the entries themselves, a `.held`
// entry or marker, and the list of roots the reaper returns to 60 seconds after
// the desktop app starts (worktree-trash-roots.json).
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// worktreeTrashSegment mirrors shared-constants WORKTREE_TRASH_SEGMENT, word
// for word: the folder under `aixwt` a removed worktree is renamed into. A path
// the desktop app finds again after a restart, so renaming it orphans every
// entry left in the old folder.
const worktreeTrashSegment = ".aix-trash"

// ruleTrashUnavailable refuses a removal whose `aixwt` or `.aix-trash` is a
// link or not a directory, with nothing changed. A policy rule, so persisted
// vocabulary (worktree_path_policy.go): renaming it is a contract change.
const ruleTrashUnavailable = "trash_unavailable"

// trashReclaimDeferred is the answer's `reclaim`: the folder is in the trash,
// and the reaper frees its bytes after the answer.
const trashReclaimDeferred = "deferred"

// trashHeldSuffix marks an entry the reaper never deletes: `<entry>.held` is a
// folder a removal could not put back after a write landed in it, or, beside a
// pattern-named entry, a marker file that says the same of that entry
// (keepTrashEntryInPlace). The reaper's pattern is anchored, so it never
// matches a `.held` name.
const trashHeldSuffix = ".held"

// trashEntryPattern is every name the reaper deletes, and the only one.
var trashEntryPattern = regexp.MustCompile(`^[0-9a-f]{12}-[0-9a-f]{6}-[0-9a-z]{8,14}$`)

const (
	// trashRenameTries and trashRenameRetryDelay: a rename refused because
	// something holds the folder is tried again, because antivirus opens files
	// briefly (trap 11 of the build plan's removal notes).
	trashRenameTries      = 3
	trashRenameRetryDelay = 200 * time.Millisecond

	// trashReapPaceEvery and trashReapPaceSleep: while a session or command
	// runs, the reaper sleeps 5 ms per 512 unlinks, so a delete of a large
	// node_modules never competes with the person's work for the disk.
	trashReapPaceEvery = 512
	trashReapPaceSleep = 5 * time.Millisecond

	// trashRootsFileName is the list of roots the reaper returns to after a
	// restart, at most maxTrashRoots of them.
	trashRootsFileName = "worktree-trash-roots.json"
	maxTrashRoots      = 16

	// trashReapRetryDelay and trashReapMaxRetries: a pass that leaves an entry
	// behind (a delete that failed part-way, a process inside it, a process
	// scan that could not run, a pointer it could not unlink) sends the reaper
	// back to that root after trashReapRetryDelay, at most trashReapMaxRetries
	// times per kick, so a removal's trash is gone within minutes even when no
	// other removal follows it, and an entry that always fails never spins.
	trashReapRetryDelay = 2 * time.Minute
	trashReapMaxRetries = 3
)

// trashBootReapDelay is how long after the desktop app starts the boot reap
// runs. A variable only so a test can run it at once.
var trashBootReapDelay = 60 * time.Second

// trashDirMu is held from ensureTrashDir through a rename into, within or out
// of `.aix-trash`, and by the reaper while it removes an empty `.aix-trash`, so
// the folder can never be removed between a removal's check of it and its
// rename. One mutex for every root: a rename is milliseconds.
var trashDirMu sync.Mutex

// ─── seams ──────────────────────────────────────────────────────────────────

// trashRename is every rename the trash makes. A test seam.
var trashRename = os.Rename

// trashRenamePause waits between two tries of a rename. A test seam, so no
// test sleeps.
var trashRenamePause = func() { time.Sleep(trashRenameRetryDelay) }

// trashPointerUnlink unlinks one `.git` pointer in the trash. A test seam: a
// test makes it fail.
var trashPointerUnlink = removeOne

// trashEntryStatus runs one `git status` of the check after the rename: a read
// (wtGitReadRaw: no optional locks, no fsmonitor), untrimmed. A test seam: a
// test makes it fail.
var trashEntryStatus wtGitRunner = wtGitReadRaw

// worktreeRemoveAfterTrashRename runs right after a removal renamed the
// worktree into the trash, before the check after the rename. A test seam: a
// test writes into the entry there, or ends the command's context.
var worktreeRemoveAfterTrashRename = func(entry string) {}

// worktreeRemoveBeforeRecordRemoval runs immediately before a removal removes
// the one admin record. A test seam: a test proves the pointer is gone by then.
var worktreeRemoveBeforeRecordRemoval = func(adminDir string) {}

// trashReapLiveWork and trashReapSleep are the reaper's pace (newTrashReapPace).
// Test seams.
var (
	trashReapLiveWork = liveWorkDirCount
	trashReapSleep    = time.Sleep
)

// trashListDir lists a trash folder for the pointer sweep. A test seam: a test
// makes the folder vanish between the sweep's check of it and its listing, as
// the reaper removing an empty trash does.
var trashListDir = os.ReadDir

// trashReapRetryAfter runs a retry of the reaper after a delay
// (afterTrashReapPass). A test seam: the suite records the retries rather than
// let a timer fire into a later test.
var trashReapRetryAfter = func(after time.Duration, retry func()) { time.AfterFunc(after, retry) }

// ─── the trash folder ───────────────────────────────────────────────────────

// trashDirOf is `<root>/aixwt/.aix-trash`.
func trashDirOf(root string) string {
	return filepath.Join(root, worktreeRootSegment, worktreeTrashSegment)
}

// realDirectoryError says why path is not a real directory: it cannot be read,
// it is a link (a symlink, or on Windows a junction: isWorktreeLink, because
// os.Lstat no longer reports a junction as a symlink since Go 1.23), or it is
// something other than a directory. nil when it is a real directory.
func realDirectoryError(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("%s cannot be read: %w", path, err)
	}
	if isWorktreeLink(info, path) {
		return fmt.Errorf("%s is a symlink or junction", path)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", path)
	}
	return nil
}

// ensureTrashDir returns `<root>/aixwt/.aix-trash`, creating it (0o700) when it
// is absent. `aixwt` and the trash must both be real directories: a link or
// anything else at either is a policy refusal, trash_unavailable, and nothing
// has changed. created says this call made the folder. The caller holds
// trashDirMu through the rename.
func ensureTrashDir(root string) (trash string, created bool, err error) {
	aixwt := filepath.Join(root, worktreeRootSegment)
	if derr := realDirectoryError(aixwt); derr != nil {
		return "", false, policyRefusal(ruleTrashUnavailable, derr.Error())
	}
	trash = filepath.Join(aixwt, worktreeTrashSegment)
	if _, lerr := os.Lstat(trash); errors.Is(lerr, fs.ErrNotExist) {
		if merr := os.Mkdir(trash, 0o700); merr != nil && !errors.Is(merr, fs.ErrExist) {
			return "", false, fmt.Errorf("creating the trash folder %s: %w", trash, merr)
		} else if merr == nil {
			created = true
		}
	}
	if derr := realDirectoryError(trash); derr != nil {
		return "", created, policyRefusal(ruleTrashUnavailable, derr.Error())
	}
	return trash, created, nil
}

// trashEntryName is the name a removal of wt renames it to: the last 12
// characters of its feature folder (the feature's key), the last 6 of its
// repository folder (the repository's discriminator), and nanos in base 36.
// The path policy guarantees the first two are lowercase hex. A name that is
// not the reaper's own pattern is refused, so no removal can put an entry into
// the trash that the reaper would not recognise.
func trashEntryName(wt resolvedWorktreePath, nanos int64) (string, error) {
	feature, repo := wt.FeatureFolder, wt.RepoFolder
	if len(feature) < 12 || len(repo) < worktreeRepoDiscriminatorLength {
		return "", fmt.Errorf("%s is not a worktree path the trash can name", wt.Rel)
	}
	name := feature[len(feature)-12:] + "-" + repo[len(repo)-worktreeRepoDiscriminatorLength:] +
		"-" + strconv.FormatInt(nanos, 36)
	if !trashEntryPattern.MatchString(name) {
		return "", fmt.Errorf("the trash entry name %q is not the reaper's pattern", name)
	}
	return name, nil
}

// freshTrashEntry is a path in trash that nothing holds yet, neither as an
// entry nor as its `.held` name. A rename onto an existing empty directory
// replaces it on Linux and macOS, so the name is proved free first.
func freshTrashEntry(trash string, wt resolvedWorktreePath) (string, error) {
	nanos := time.Now().UnixNano()
	for i := int64(0); i < 16; i++ {
		name, err := trashEntryName(wt, nanos+i)
		if err != nil {
			return "", err
		}
		entry := filepath.Join(trash, name)
		_, eerr := os.Lstat(entry)
		_, herr := os.Lstat(entry + trashHeldSuffix)
		if errors.Is(eerr, fs.ErrNotExist) && errors.Is(herr, fs.ErrNotExist) {
			return entry, nil
		}
	}
	return "", fmt.Errorf("no free entry name in the trash folder %s", trash)
}

// removeEmptyTrashDirLocked removes `<root>/aixwt/.aix-trash` when it is empty,
// with a non-recursive delete. The caller holds trashDirMu.
func removeEmptyTrashDirLocked(root string) bool {
	trash := trashDirOf(root)
	if realDirectoryError(filepath.Dir(trash)) != nil || realDirectoryError(trash) != nil {
		return false
	}
	entries, err := os.ReadDir(trash)
	if err != nil || len(entries) > 0 {
		return false
	}
	return removeOne(trash) == nil
}

// renameWithTries renames from to to, up to trashRenameTries times,
// trashRenameRetryDelay apart, while the error is one isRenameBusyError reads
// as something holding the folder. Any other error is returned at once. The
// error is the last try's.
func renameWithTries(from, to string) error {
	var err error
	for try := 1; try <= trashRenameTries; try++ {
		if err = trashRename(from, to); err == nil {
			return nil
		}
		if !isRenameBusyError(err) || try == trashRenameTries {
			return err
		}
		trashRenamePause()
	}
	return err
}

// ─── what a removal is doing now ────────────────────────────────────────────

// trashActive is the entries a removal has renamed into the trash and not yet
// finished with. Neither the reaper nor a pointer unlink touches one: the
// removal reads it for its check and may still put it back.
var trashActive = struct {
	mu      sync.Mutex
	entries map[string]bool
}{entries: map[string]bool{}}

func markTrashEntryActive(entry string) {
	trashActive.mu.Lock()
	trashActive.entries[pathIdentityKey(entry)] = true
	trashActive.mu.Unlock()
}

func releaseTrashEntryActive(entry string) {
	trashActive.mu.Lock()
	delete(trashActive.entries, pathIdentityKey(entry))
	trashActive.mu.Unlock()
}

func isTrashEntryActive(entry string) bool {
	trashActive.mu.Lock()
	defer trashActive.mu.Unlock()
	return trashActive.entries[pathIdentityKey(entry)]
}

// trashKept is the entries this process never deletes, whatever their name: a
// write landed in one after the proofs and it could be neither put back nor
// renamed to `.held` (keepTrashEntryInPlace). Its marker file says the same to
// a later process; this covers a marker that could not be written.
var trashKept = struct {
	mu      sync.Mutex
	entries map[string]bool
}{entries: map[string]bool{}}

func isTrashEntryKept(entry string) bool {
	trashKept.mu.Lock()
	defer trashKept.mu.Unlock()
	return trashKept.entries[pathIdentityKey(entry)]
}

// keepTrashEntryInPlace keeps entry from the reaper where it stands: in
// memory for this process, and with an empty marker file `<entry>.held` beside
// it for every later one. It returns the marker's error, if any.
func keepTrashEntryInPlace(entry string) error {
	trashKept.mu.Lock()
	trashKept.entries[pathIdentityKey(entry)] = true
	trashKept.mu.Unlock()
	f, err := os.OpenFile(entry+trashHeldSuffix, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return nil
		}
		return err
	}
	_, werr := f.WriteString("kept by AI Expedite: a write landed in this folder while it was being removed\n")
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

// ─── the removal ────────────────────────────────────────────────────────────

// removeThroughTrash is steps 10 to 12 of a removal, from the rename on (plan
// §9.2.5), for a worktree every proof and the second busy check passed, with
// the feature-folder fence held by the caller. checkClean is true when the
// removal proved the tree clean (every removal without discardChanges): the
// check after the rename then runs. Every refusal before the rename changed
// nothing; after it, the folder is put back, or is removed.
func removeThroughTrash(ctx context.Context, wt resolvedWorktreePath, adminDir string, checkClean bool,
	res worktreeRemoveResult) (worktreeRemoveResult, error) {
	entry, busyErr, err := renameWorktreeIntoTrash(wt)
	if err != nil {
		return res, err
	}
	if busyErr != nil {
		res.setBusy(worktreeBusyRenameDenied, 0, fmt.Sprintf(
			"%s could not be moved into the trash after %d tries, so something on this computer has a file or folder in it open: %v",
			wt.Abs, trashRenameTries, busyErr))
		return res, nil
	}
	name := filepath.Base(entry)
	res.ChecksPassed = append(res.ChecksPassed, "renamed_to_trash")
	worktreeRemoveAfterTrashRename(entry)

	// What the rename moved must be the real directory every proof read, on
	// every removal, a discard included: a worktree path swapped for a link
	// moves the LINK, and a pointer unlink through it would unlink whatever
	// `.git` the link reaches. Anything else goes back where it came from.
	if derr := realDirectoryError(entry); derr != nil {
		return putTrashEntryBack(wt, entry, fmt.Sprintf(
			"%s was not removed: what was moved into the trash is not the folder its checks read (%v)", wt.Abs, derr), res)
	}

	// The check after the rename. A clean tree was proved, so anything git
	// shows now was written after the proofs, and a check that cannot run (the
	// command's context ended, git failed) proves nothing either way: both put
	// the folder back.
	if checkClean {
		if why, changed := trashEntryChanged(ctx, wt.Abs, adminDir, entry); changed {
			return putTrashEntryBack(wt, entry, why, res)
		}
		res.ChecksPassed = append(res.ChecksPassed, "unchanged_after_rename")
	}

	// The pointers, BEFORE the record (see the file comment): each checked-out
	// submodule's first, because its git directory lives under the admin
	// record's `modules/` and git reuses that name too, then the worktree's
	// own. If one cannot be unlinked the record stays, so no admin name is
	// freed while a pointer still names it, and the reaper tries again (the
	// worktree's own pointer is left for it, so no worktree is created in the
	// meantime).
	perr := unlinkEntrySubmodulePointers(ctx, adminDir, wt.Abs, entry)
	if perr == nil {
		perr = unlinkEntryPointer(entry)
	}
	if perr != nil {
		res.Removed = true
		res.Reclaim, res.TrashEntry, res.TrashPointerLeft = trashReclaimDeferred, name, true
		res.Detail = fmt.Sprintf("moved into the trash, but its git pointer could not be unlinked (%v), so its admin record %s is kept; the trash reaper unlinks it",
			perr, adminDir)
		releaseTrashEntryActive(entry)
		kickTrashReaper(wt.Root)
		return res, nil
	}
	res.ChecksPassed = append(res.ChecksPassed, "trash_pointer_unlinked")

	// The record must still be this worktree's, read at the moment of its
	// removal: git gives a freed admin name to the next `git worktree add` of
	// the same repository folder name, so a record that names another folder,
	// or this path while a folder stands there again, belongs to that
	// worktree now. It is kept, and the folder this removal moved is in the
	// trash with no pointer, so the answer is still removed.
	if why := adminRecordNotOursError(adminDir, wt.Abs); why != nil {
		res.Removed = true
		res.Reclaim, res.TrashEntry = trashReclaimDeferred, name
		res.Detail = fmt.Sprintf("moved into the trash; its admin record %s was not removed: %v", adminDir, why)
		res.FeatureDirRemoved = pruneEmptyFeatureDir(wt)
		releaseTrashEntryActive(entry)
		kickTrashReaper(wt.Root)
		return res, nil
	}

	// Exactly ONE admin record, by path. NOT `git worktree prune`.
	worktreeRemoveBeforeRecordRemoval(adminDir)
	if _, aerr := linkSafeRemoveAll(adminDir); aerr != nil {
		releaseTrashEntryActive(entry)
		kickTrashReaper(wt.Root)
		return res, fmt.Errorf("removing the admin record %s: %w", adminDir, aerr)
	}
	res.AdminDirRemoved = true
	res.ChecksPassed = append(res.ChecksPassed, "one_admin_record_removed")
	// Drop the dependency markers whose directories have just gone.
	_ = removeMarkersUnder(wt.Abs)
	// The FEATURE directory, if this was the last thing in it.
	//
	// Nothing used to remove it: the removal took
	// `<root>/aixwt/<feature>/<repo>` and left `<feature>` standing, so even a
	// PERFECT retirement grew `aixwt/` by one dead directory, per retired
	// feature, per computer, for ever. The emptiness proof is the removal
	// itself (pruneEmptyFeatureDir).
	res.FeatureDirRemoved = pruneEmptyFeatureDir(wt)
	if res.FeatureDirRemoved {
		res.ChecksPassed = append(res.ChecksPassed, "feature_dir_removed")
	}

	res.Removed = true
	res.Reclaim, res.TrashEntry = trashReclaimDeferred, name
	releaseTrashEntryActive(entry)
	kickTrashReaper(wt.Root)
	return res, nil
}

// renameWorktreeIntoTrash renames wt into a fresh entry of its root's trash.
// It returns the entry, or busyErr when the rename was refused
// trashRenameTries times because something holds the folder, or err for a
// refusal (trash_unavailable, component_is_link) or any other failure.
// Whenever it does not return the entry, nothing has changed in the worktree:
// a trash folder this call created is removed again when it is still empty.
//
// The root is remembered BEFORE the rename (worktree-trash-roots.json): an
// app that stops at any point after it, before the removal finishes, still
// finds the entry at its next start, and every later pointer sweep reaches it
// wherever the next worktree is created.
func renameWorktreeIntoTrash(wt resolvedWorktreePath) (entry string, busyErr, err error) {
	trashDirMu.Lock()
	defer trashDirMu.Unlock()
	trash, created, err := ensureTrashDir(wt.Root)
	if err != nil {
		return "", nil, err
	}
	undo := func() {
		if created {
			removeEmptyTrashDirLocked(wt.Root)
		}
	}
	entry, err = freshTrashEntry(trash, wt)
	if err != nil {
		undo()
		return "", nil, err
	}
	rememberTrashRoot(wt.Root)
	// The folders the rename moves, proved again at its moment (aixwt and the
	// trash were, by ensureTrashDir): the path policy proved them link-free
	// seconds of proofs ago, and a feature folder or worktree swapped for a
	// link since would move somebody else's folder into this trash.
	if ferr := worktreeFoldersRealError(wt); ferr != nil {
		undo()
		return "", nil, ferr
	}
	markTrashEntryActive(entry)
	if rerr := renameWithTries(wt.Abs, entry); rerr != nil {
		releaseTrashEntryActive(entry)
		undo()
		if isRenameBusyError(rerr) {
			return "", rerr, nil
		}
		return "", nil, fmt.Errorf("moving %s into the trash: %w", wt.Abs, rerr)
	}
	return entry, nil, nil
}

// worktreeFoldersRealError says why wt's feature folder or wt itself is no
// longer the real directory the path policy proved, or nil: a link is the
// policy's own refusal (component_is_link); anything else that is not a
// directory, or cannot be read, is a command error. Either way nothing has
// been moved.
func worktreeFoldersRealError(wt resolvedWorktreePath) error {
	for _, dir := range []string{filepath.Dir(wt.Abs), wt.Abs} {
		info, err := os.Lstat(dir)
		if err != nil {
			return fmt.Errorf("%s cannot be read before its move into the trash, so nothing was moved: %w", dir, err)
		}
		if isWorktreeLink(info, dir) {
			return policyRefusal(rulePathComponentIsLink,
				fmt.Sprintf("%q is a symlink or junction; the policy never moves or deletes through one", dir))
		}
		if !info.IsDir() {
			return fmt.Errorf("%s is not a directory, so nothing was moved into the trash", dir)
		}
	}
	return nil
}

// adminRecordNotOursError says why adminDir is no longer the admin record of
// the worktree that stood at path, or nil when it still is: its back-pointer
// still names `<path>/.git` and no folder stands at path. Read at the moment
// of the record's removal, because git gives a freed admin name to the next
// `git worktree add` of the same repository folder name.
func adminRecordNotOursError(adminDir, path string) error {
	raw, err := os.ReadFile(filepath.Join(adminDir, "gitdir"))
	if err != nil {
		return fmt.Errorf("its back-pointer cannot be read: %w", err)
	}
	back := filepath.Clean(strings.TrimSpace(string(raw)))
	if pathIdentityKey(back) != pathIdentityKey(filepath.Join(path, ".git")) {
		return fmt.Errorf("it now names %s, another worktree's", back)
	}
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("a folder stands at %s again, and the record is its", path)
	}
	return nil
}

// trashEntryStatusArgs is the status of the check after the rename, for the
// repository whose git directory is gitDir and whose files are now at workTree.
//
// `--ignore-submodules=dirty`, measured on git 2.49: a submodule's own
// `core.worktree` names the folder by its OLD path, which the rename just
// emptied, so a status that looks inside a submodule fails ("cannot chdir"),
// and every worktree with a checked-out submodule would read as changed for
// ever. With `dirty` the superproject still reports a submodule whose commit
// moved; each submodule's own files are checked at their new path instead
// (trashEntryChanged).
func trashEntryStatusArgs(gitDir, workTree string) []string {
	return []string{"--git-dir=" + gitDir, "--work-tree=" + workTree,
		"status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=dirty"}
}

// trashEntryChanged is the check after the rename (plan §9.2.5 step 10): `git
// status` of the entry, the worktree that stood at oldAbs, against the
// worktree's own admin record, and of each checked-out submodule against its
// own git directory, must print nothing. It returns a sentence and true when
// one printed something, or when any of it could not run (git failed, ran out
// of time, or the command's context had ended), which counts the same. The
// pointer sweep runs it too, on an entry a stopped removal left with its
// pointer (settleTrashEntryPointer).
func trashEntryChanged(ctx context.Context, oldAbs, adminDir, entry string) (string, bool) {
	changedWhy := func(format string, args ...any) (string, bool) {
		return fmt.Sprintf("%s was not removed: "+format, append([]any{oldAbs}, args...)...), true
	}
	out, err := trashEntryStatus(ctx, entry, trashEntryStatusArgs(adminDir, entry)...)
	if err != nil {
		return changedWhy("its check after the move into the trash could not run: %v", err)
	}
	if out != "" {
		return changedWhy("something was written into it between its checks and its move into the trash")
	}
	subs, overflow, err := findSubmoduleGitDirs(adminDir)
	if err != nil || overflow {
		return changedWhy("its submodules could not be listed for the check after the move into the trash")
	}
	for _, sub := range subs {
		files, ok, serr := movedSubmoduleWorkTree(ctx, sub, oldAbs, entry)
		if serr != nil {
			return changedWhy("its submodule %s could not be found after the move into the trash: %v", sub.Name, serr)
		}
		if !ok {
			continue
		}
		subOut, err := trashEntryStatus(ctx, files, trashEntryStatusArgs(sub.Dir, files)...)
		if err != nil {
			return changedWhy("the check of its submodule %s after the move into the trash could not run: %v", sub.Name, err)
		}
		if subOut != "" {
			return changedWhy("something was written into its submodule %s between its checks and its move into the trash", sub.Name)
		}
	}
	return "", false
}

// movedSubmoduleWorkTree is where a submodule repository's files are now that
// the worktree at oldWorktree was renamed to newWorktree: its own core.worktree
// names a folder inside the old path, and the same relative path under the new
// one holds it. ok is false when the submodule has no checkout, as the removal's
// proof reads it (submoduleWorkTree): nothing set, nothing on disk, or not a
// real directory. A work tree outside the old worktree is an error.
func movedSubmoduleWorkTree(ctx context.Context, sub submoduleGitDir, oldWorktree, newWorktree string) (string, bool, error) {
	old, set, err := movedSubmoduleWorkTreeSetting(ctx, sub, newWorktree)
	if err != nil || !set {
		return "", false, err
	}
	if !isPathWithin(oldWorktree, old) || pathIdentityKey(old) == pathIdentityKey(oldWorktree) {
		return "", false, fmt.Errorf("its work tree %s is not inside the worktree %s", old, oldWorktree)
	}
	rel, err := filepath.Rel(oldWorktree, old)
	if err != nil {
		return "", false, err
	}
	moved := filepath.Join(newWorktree, rel)
	info, lerr := os.Lstat(moved)
	if lerr != nil {
		if errors.Is(lerr, fs.ErrNotExist) {
			return "", false, nil
		}
		return "", false, lerr
	}
	if !info.IsDir() || isWorktreeLink(info, moved) {
		return "", false, nil
	}
	return moved, true, nil
}

// movedSubmoduleWorkTreeSetting is a submodule repository's own
// `core.worktree`, absolute (a relative one is read from its git directory) and
// cleaned; set is false when it is unset.
//
// Read from the file, with `--file <git dir>/config`, by a git run in runIn (an
// existing folder, the trash entry): measured on git 2.49, any git command run
// with that repository as its git directory first enters its work tree, which
// the rename just took away, and fails ("cannot chdir"), `git config --local`
// included. That is why the removal's own proof (submoduleWorkTree) cannot be
// reused after the rename. A `--file` read never sets up a repository.
func movedSubmoduleWorkTreeSetting(ctx context.Context, sub submoduleGitDir, runIn string) (string, bool, error) {
	out, err := wtGit(ctx, runIn, "config", "--file", filepath.Join(sub.Dir, "config"), "--get", "core.worktree")
	if err != nil {
		// Exit 1 is "unset". Never so for a call that ran out of time: a
		// process killed at its deadline exits 1 on Windows too.
		var ge *wtGitError
		var ee *exec.ExitError
		if !wtGitTimedOut(err) && errors.As(err, &ge) && errors.As(ge.Err, &ee) && ee.ExitCode() == 1 {
			return "", false, nil
		}
		return "", false, err
	}
	workTree := strings.TrimSpace(out)
	if workTree == "" {
		return "", false, nil
	}
	if !filepath.IsAbs(workTree) {
		workTree = filepath.Join(sub.Dir, workTree)
	}
	return filepath.Clean(workTree), true, nil
}

// putTrashEntryBack undoes the rename after the check found a write, and
// answers busy `changing`. When the folder cannot go back to its path, the
// entry becomes `<entry>.held`, which the reaper never deletes, the admin
// record is kept, and the answer is a command error naming both paths. When
// even that rename fails, the entry is kept where it is (keepTrashEntryInPlace).
func putTrashEntryBack(wt resolvedWorktreePath, entry, why string, res worktreeRemoveResult) (worktreeRemoveResult, error) {
	held := entry + trashHeldSuffix
	backErr, heldErr, markerErr := moveTrashEntryBackOrHold(wt, entry, held)
	if backErr == nil {
		res.setBusy(worktreeBusyChanging, 0, why+"; it was moved back and is asked about again later")
		return res, nil
	}
	// The root is remembered, so every later pointer sweep reaches the held
	// entry wherever the next worktree is created.
	rememberTrashRoot(wt.Root)
	if heldErr == nil {
		logLocalOnly("[worktree-trash] %s could not be moved back to %s (%v); it is kept as %s", entry, wt.Abs, backErr, held)
		return res, fmt.Errorf("%s; moving it back to %s failed (%v), so it is kept at %s, and its admin record is kept",
			why, wt.Abs, backErr, held)
	}
	logLocalOnly("[worktree-trash] %s could not be moved back to %s (%v) nor kept as %s (%v); it is kept where it is (marker: %v)",
		entry, wt.Abs, backErr, held, heldErr, markerErr)
	return res, fmt.Errorf("%s; moving it back to %s failed (%v) and so did keeping it as %s (%v), so it is kept at %s, and its admin record is kept",
		why, wt.Abs, backErr, held, heldErr, entry)
}

// moveTrashEntryBackOrHold is putTrashEntryBack's renames, under trashDirMu:
// back to the worktree's path, else to held, else the entry is kept where it
// is. Whichever happens, the entry is released from trashActive only once it
// is back, renamed, or kept.
func moveTrashEntryBackOrHold(wt resolvedWorktreePath, entry, held string) (backErr, heldErr, markerErr error) {
	trashDirMu.Lock()
	defer trashDirMu.Unlock()
	defer releaseTrashEntryActive(entry)
	// Back only into the folders the path policy proved: if the feature folder
	// or aixwt became a link meanwhile, moving back would put the worktree
	// somewhere else.
	backErr = realDirectoryError(filepath.Join(wt.Root, worktreeRootSegment))
	if backErr == nil {
		backErr = realDirectoryError(filepath.Dir(wt.Abs))
	}
	if backErr == nil {
		backErr = renameWithTries(entry, wt.Abs)
	}
	if backErr == nil {
		// Back where it was, so a trash folder left empty goes too.
		removeEmptyTrashDirLocked(wt.Root)
		return nil, nil, nil
	}
	if heldErr = renameWithTries(entry, held); heldErr == nil {
		return backErr, nil, nil
	}
	return backErr, heldErr, keepTrashEntryInPlace(entry)
}

// unlinkEntryPointer unlinks `<entry>/.git` unless it is a real directory: a
// regular file, and a link too (git follows a `.git` symlink to a file holding
// `gitdir:`, and so does the removal's registration proof), which is unlinked
// itself, never its target. nil when no pointer is left: unlinked, absent, or
// a real directory (a repository of its own, which is no worktree's pointer
// and an entry the reaper never deletes). An error when anything else is
// still there, or cannot be read.
//
// entry must itself be a real directory, proved here: through a link, the
// `.git` below it would be somebody else's. An entry that is gone holds no
// pointer.
func unlinkEntryPointer(entry string) error {
	info, err := os.Lstat(entry)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if isWorktreeLink(info, entry) || !info.IsDir() {
		return fmt.Errorf("%s is not a real directory, so no pointer is unlinked through it", entry)
	}
	ptr := filepath.Join(entry, ".git")
	info, err = os.Lstat(ptr)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.IsDir() && !isWorktreeLink(info, ptr) {
		return nil
	}
	return trashPointerUnlink(ptr)
}

// unlinkEntrySubmodulePointers unlinks the `.git` pointer of every checked-out
// submodule in entry, the worktree that stood at oldAbs. A linked worktree's
// submodules keep their git directories under its admin record's `modules/`,
// and git writes each submodule's pointer as a relative path; aixwt/<feature>
// and aixwt/.aix-trash are at the same depth, so after the rename each still
// reaches `<adminDir>/modules/<name>`, which the next worktree given the freed
// admin name recreates when it checks the same submodule out. Found the way
// the check after the rename finds them (findSubmoduleGitDirs,
// movedSubmoduleWorkTree), through no link. An error, and nothing more
// unlinked, when they cannot all be found or one cannot be unlinked.
func unlinkEntrySubmodulePointers(ctx context.Context, adminDir, oldAbs, entry string) error {
	subs, overflow, err := findSubmoduleGitDirs(adminDir)
	if err != nil {
		return fmt.Errorf("listing its submodules: %w", err)
	}
	if overflow {
		return errors.New("it has more submodule repositories than can be listed")
	}
	for _, sub := range subs {
		files, ok, serr := movedSubmoduleWorkTree(ctx, sub, oldAbs, entry)
		if serr != nil {
			return fmt.Errorf("finding its submodule %s: %w", sub.Name, serr)
		}
		if !ok {
			continue
		}
		rel, rerr := filepath.Rel(entry, files)
		if rerr != nil {
			return fmt.Errorf("its submodule %s: %w", sub.Name, rerr)
		}
		if lerr := refuseLinkedComponents(entry, rel); lerr != nil {
			return fmt.Errorf("its submodule %s: %w", sub.Name, lerr)
		}
		if uerr := unlinkEntryPointer(files); uerr != nil {
			return fmt.Errorf("its submodule %s: %w", sub.Name, uerr)
		}
	}
	return nil
}

// ─── pointers left in the trash ─────────────────────────────────────────────

// isTrashEntryName reports whether name is one of the reaper's own entries, or
// such an entry renamed to `.held`.
func isTrashEntryName(name string) bool {
	return trashEntryPattern.MatchString(strings.TrimSuffix(name, trashHeldSuffix))
}

// unlinkTrashPointers unlinks `<entry>/.git`, when it is a regular file, in
// every entry of the trash of each root, and returns the entries where that
// failed (plan §9.2.5 steps 2 and 11). It runs first in every reaper pass, in
// the folder-already-gone branch of a removal before the admin record goes, and
// before every worktree creation.
//
// "Every entry" is every real directory whose name is the reaper's pattern,
// and every `<entry>.held` folder too: a held folder keeps its files, never its
// pointer, because the next removal of the same path frees the admin record
// that pointer names. Nothing is followed: a root whose `aixwt` or
// `.aix-trash` is a link or not a directory is not looked into, and an entry
// that is a link is skipped. An entry a removal is still working on is
// skipped, not pending: that removal unlinks it, or puts it back, and no
// creation in its feature folder runs meanwhile (worktreeCreationFencedError).
//
// A pattern entry whose pointer still names an admin record that exists was
// left by a removal that stopped before its check after the rename finished
// (an app killed or updated in those seconds), so that check runs here first:
// one that finds a write, or cannot run, keeps the entry as `<entry>.held`
// (settleTrashEntryPointer).
//
// A trash that cannot be read is reported as pending too: no pointer in it can
// be proved gone. A trash that is gone (the reaper removed it once it was
// empty) holds none.
func unlinkTrashPointers(roots []string) []string {
	pending, _ := sweepTrashPointers(roots)
	return pending
}

// sweepTrashPointers is unlinkTrashPointers, also returning the roots that
// hold a pending pointer, for the reaper to be sent to.
func sweepTrashPointers(roots []string) (pending, pendingRoots []string) {
	for _, root := range roots {
		before := len(pending)
		pending = appendPendingTrashPointers(pending, root)
		if len(pending) > before {
			pendingRoots = append(pendingRoots, root)
		}
	}
	return pending, pendingRoots
}

func appendPendingTrashPointers(pending []string, root string) []string {
	if !filepath.IsAbs(root) {
		return pending
	}
	trash := trashDirOf(root)
	aixwt := filepath.Dir(trash)
	if _, err := os.Lstat(trash); errors.Is(err, fs.ErrNotExist) {
		return pending
	}
	if realDirectoryError(aixwt) != nil || realDirectoryError(trash) != nil {
		// Never looked into through a link. No entry of ours is there: a
		// removal renames into a trash only after proving it is real.
		return pending
	}
	// The sweep does not hold trashDirMu, so the reaper can remove an empty
	// trash between the checks above and this listing: a trash that is gone
	// holds no pointer.
	entries, err := trashListDir(trash)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return pending
		}
		return append(pending, trash)
	}
	for _, e := range entries {
		if !isTrashEntryName(e.Name()) {
			continue
		}
		entry := filepath.Join(trash, e.Name())
		info, lerr := os.Lstat(entry)
		if lerr != nil {
			if !errors.Is(lerr, fs.ErrNotExist) {
				pending = append(pending, entry)
			}
			continue
		}
		if isWorktreeLink(info, entry) || !info.IsDir() || isTrashEntryActive(entry) {
			continue
		}
		// Proved again at the moment of the unlink: the folders above it are
		// still real.
		if realDirectoryError(aixwt) != nil || realDirectoryError(trash) != nil {
			return pending
		}
		if uerr := settleTrashEntryPointer(trash, entry); uerr != nil {
			logLocalOnly("[worktree-trash] could not unlink the git pointer of %s: %v", entry, uerr)
			pending = append(pending, entry)
		}
	}
	return pending
}

// settleTrashEntryPointer unlinks the pointer of entry, a real directory in
// trash. An entry that is kept (`.held`, by its marker, or in this process)
// keeps its files and loses only its pointer. A pattern entry whose pointer
// still names an admin record that exists was left by a removal that stopped
// before its check after the rename finished, so nothing proved its files
// unchanged since the removal's proofs: that check runs first, against the
// record and the worktree path the record names. Clean, the pointer goes and
// the reaper may delete the entry; a write, or a check that cannot run, keeps
// the entry as `<entry>.held` (or in place, by a marker, when that rename
// fails), and then its pointer goes. An entry whose pointer names no record
// (dangling) or that has none was past its check, and is not checked again.
func settleTrashEntryPointer(trash, entry string) error {
	name := filepath.Base(entry)
	if strings.HasSuffix(name, trashHeldSuffix) || isTrashEntryKept(entry) {
		return unlinkEntryPointer(entry)
	}
	if _, err := os.Lstat(entry + trashHeldSuffix); !errors.Is(err, fs.ErrNotExist) {
		return unlinkEntryPointer(entry)
	}
	adminDir, live := entryPointerRecord(entry)
	if !live {
		return unlinkEntryPointer(entry)
	}
	why, changed := trashLeftoverChanged(adminDir, entry)
	if !changed {
		return unlinkEntryPointer(entry)
	}
	kept, herr := holdTrashLeftover(trash, entry)
	if herr != nil {
		return fmt.Errorf("%s; it could not be kept (%w), so its pointer is left", why, herr)
	}
	logLocalOnly("[worktree-trash] %s; it is kept as %s", why, kept)
	return unlinkEntryPointer(kept)
}

// entryPointerRecord is the admin record entry's `.git` pointer names, and
// true, when the pointer is a file (or a link to one) whose `gitdir:` names a
// directory that exists. False for no pointer, a real `.git` directory, and a
// pointer that names nothing.
func entryPointerRecord(entry string) (string, bool) {
	ptr := filepath.Join(entry, ".git")
	info, err := os.Lstat(ptr)
	if err != nil || (info.IsDir() && !isWorktreeLink(info, ptr)) {
		return "", false
	}
	gitDir, _, ok := resolveGitDirs(entry)
	if !ok || pathIdentityKey(gitDir) == pathIdentityKey(ptr) {
		return "", false
	}
	if dinfo, derr := os.Stat(gitDir); derr != nil || !dinfo.IsDir() {
		return "", false
	}
	return gitDir, true
}

// trashLeftoverChanged is the check after the rename for an entry a stopped
// removal left: trashEntryChanged against adminDir, with the worktree path the
// record's back-pointer names. A back-pointer that cannot be read is a check
// that cannot run.
func trashLeftoverChanged(adminDir, entry string) (string, bool) {
	raw, err := os.ReadFile(filepath.Join(adminDir, "gitdir"))
	if err != nil {
		return fmt.Sprintf("%s was not deleted: the admin record %s its pointer names cannot be read (%v)", entry, adminDir, err), true
	}
	back := strings.TrimSpace(string(raw))
	if !filepath.IsAbs(back) {
		back = filepath.Join(adminDir, back)
	}
	return trashEntryChanged(context.Background(), filepath.Dir(filepath.Clean(back)), adminDir, entry)
}

// holdTrashLeftover keeps entry from the reaper, under trashDirMu: renamed to
// `<entry>.held` when that name is free, else kept in place
// (keepTrashEntryInPlace: in this process, and by a marker, which the reaper
// writes again while it is missing). It returns where the entry now is.
// Nothing is renamed or written while `aixwt` or the trash is not a real
// directory.
func holdTrashLeftover(trash, entry string) (string, error) {
	trashDirMu.Lock()
	defer trashDirMu.Unlock()
	if err := realDirectoryError(filepath.Dir(trash)); err != nil {
		return "", err
	}
	if err := realDirectoryError(trash); err != nil {
		return "", err
	}
	held := entry + trashHeldSuffix
	if _, err := os.Lstat(held); errors.Is(err, fs.ErrNotExist) {
		if rerr := renameWithTries(entry, held); rerr == nil {
			return held, nil
		}
	}
	if merr := keepTrashEntryInPlace(entry); merr != nil {
		logLocalOnly("[worktree-trash] %s is kept where it is, but its marker %s could not be written (%v); the reaper writes it again",
			entry, held, merr)
	}
	return entry, nil
}

// trashPointersPendingError refuses a new worktree while a pointer in the trash
// of any persisted root, or of root, could not be unlinked: git would give the
// new worktree an admin name that pointer may still name. Nothing has been
// created when it returns an error, and the reaper is sent to each root that
// holds one.
func trashPointersPendingError(root string) error {
	pending, pendingRoots := sweepTrashPointers(trashRootsWith(root))
	if len(pending) == 0 {
		return nil
	}
	for _, r := range pendingRoots {
		enqueueTrashReap(r)
	}
	return fmt.Errorf("not creating a worktree while a worktree's git pointer in the trash could not be unlinked (%s): git could give the new worktree the admin record that pointer names; the trash reaper unlinks it",
		strings.Join(pending, ", "))
}

// worktreeCreationFencedError refuses a new worktree (or companion) at wt while
// a removal holds wt's feature folder (fenceFeatureFolder), with nothing
// created and nothing of git's bookkeeping removed. A removal that has renamed
// this very path into the trash still reads its admin record for the check
// after the rename and may put the folder back; an ensure that cleared that
// "stale" record and ran `git worktree add` would hand the freed admin name to
// the new worktree, and the removal would then check, and remove, the new
// worktree's record. The fence's own check, recording nothing
// (registerLiveWorkDir with no key).
func worktreeCreationFencedError(wt resolvedWorktreePath) error {
	if err := registerLiveWorkDir("", filepath.Dir(wt.Abs)); err != nil {
		return fmt.Errorf("not creating the worktree %s while a removal is working in its feature folder; ensure it again once the removal has answered: %w",
			wt.Abs, err)
	}
	return nil
}

// ─── the reaper ─────────────────────────────────────────────────────────────

// trashReapStats is what one reaper pass over one root did.
type trashReapStats struct {
	// Reaped is the entries deleted, and Deleted what their deletes did.
	Reaped  int
	Deleted linkSafeDeleteStats
	// Foreign is everything under the trash that is not the reaper's to delete:
	// a name of another shape, a link, a `.held` folder or marker and the entry
	// it keeps, an entry whose `.git` is a directory or a link.
	Foreign int
	// Skipped is entries left for a later pass: one a removal is working on,
	// one a process's current directory is inside (Linux, macOS), or every
	// candidate of a pass whose process scan failed.
	Skipped int
	// Failed is entries whose delete failed. Logged; the next one continues.
	Failed int
	// PointersLeft is the pointers unlinkTrashPointers could not unlink.
	PointersLeft int
}

// trashEntryDeletableError says why the entry at path under root's trash is not
// the reaper's to delete right now, or nil. Run at the moment of each delete:
// `aixwt` and `.aix-trash` are real directories, the entry is a real
// directory with the reaper's own name, no removal is working on it, nothing
// keeps it, and its `.git` is not a directory or a link.
func trashEntryDeletableError(root, path string) error {
	trash := trashDirOf(root)
	if err := realDirectoryError(filepath.Dir(trash)); err != nil {
		return err
	}
	if err := realDirectoryError(trash); err != nil {
		return err
	}
	if pathIdentityKey(filepath.Dir(path)) != pathIdentityKey(trash) || !trashEntryPattern.MatchString(filepath.Base(path)) {
		return fmt.Errorf("%s is not one of the trash's own entries", path)
	}
	if err := realDirectoryError(path); err != nil {
		return err
	}
	if isTrashEntryActive(path) {
		return fmt.Errorf("a removal is still working on %s", path)
	}
	if isTrashEntryKept(path) {
		return fmt.Errorf("%s is kept", path)
	}
	if _, err := os.Lstat(path + trashHeldSuffix); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s is kept by %s", path, path+trashHeldSuffix)
	}
	gitInfo, err := os.Lstat(filepath.Join(path, ".git"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err == nil && (gitInfo.IsDir() || isWorktreeLink(gitInfo, filepath.Join(path, ".git"))) {
		return fmt.Errorf("%s holds a git repository of its own", path)
	}
	return nil
}

// newTrashReapPace is the reaper's pace for one pass: called after every
// unlink, it sleeps trashReapPaceSleep per trashReapPaceEvery unlinks while a
// session or command holds a registration (liveWorkDirCount).
func newTrashReapPace() func() {
	unlinks := 0
	return func() {
		unlinks++
		if unlinks%trashReapPaceEvery == 0 && trashReapLiveWork() > 0 {
			trashReapSleep(trashReapPaceSleep)
		}
	}
}

// trashScanDirs is what the reaper's process scan looks at: every candidate in
// both its forms, as written and with its symlinks resolved (workDirFormsOf,
// as the busy check does for the feature folder). A process's current
// directory is reported resolved (/proc/<pid>/cwd on Linux, gopsutil on
// macOS), while the root the reaper was given can reach its trash through a
// link (a home folder on another volume; on macOS, /var is /private/var), so
// matching only the written form would miss a person's terminal inside the
// entry and delete under it. candidateOf maps each form's identity key back to
// the candidate it stands for.
func trashScanDirs(candidates []string) (dirs []string, candidateOf map[string]string) {
	candidateOf = map[string]string{}
	add := func(dir, candidate string) {
		key := pathIdentityKey(dir)
		if _, seen := candidateOf[key]; seen {
			return
		}
		candidateOf[key] = candidate
		dirs = append(dirs, dir)
	}
	for _, c := range candidates {
		forms, ok := workDirFormsOf(c)
		if !ok {
			add(c, c)
			continue
		}
		for _, f := range forms.list() {
			add(f, c)
		}
	}
	return dirs, candidateOf
}

// reapWorktreeTrash is one reaper pass over the trash of root: the pending
// pointers first, then a delete of every entry that is the reaper's own, then
// an empty trash folder, and one line in agent.log (local only: it names the
// root). Synchronous; the reaper goroutine calls it per root.
func reapWorktreeTrash(root string) trashReapStats {
	var st trashReapStats
	root = filepath.Clean(root)
	if !filepath.IsAbs(root) {
		return st
	}
	trash := trashDirOf(root)
	if _, err := os.Lstat(trash); errors.Is(err, fs.ErrNotExist) {
		return st
	}
	if err := realDirectoryError(filepath.Dir(trash)); err != nil {
		logLocalOnly("[worktree-trash] %s: not reaped: %v", root, err)
		return st
	}
	if err := realDirectoryError(trash); err != nil {
		logLocalOnly("[worktree-trash] %s: not reaped: %v", root, err)
		return st
	}
	st.PointersLeft = len(unlinkTrashPointers([]string{root}))

	entries, err := os.ReadDir(trash)
	if err != nil {
		logLocalOnly("[worktree-trash] %s: not reaped: listing %s: %v", root, trash, err)
		return st
	}
	held := map[string]bool{}
	for _, e := range entries {
		if n := e.Name(); strings.HasSuffix(n, trashHeldSuffix) {
			held[strings.TrimSuffix(n, trashHeldSuffix)] = true
		}
	}
	var candidates []string
	for _, e := range entries {
		name := e.Name()
		path := filepath.Join(trash, name)
		if !trashEntryPattern.MatchString(name) || held[name] || isTrashEntryKept(path) {
			if isTrashEntryKept(path) && !held[name] {
				// Kept by this process only: its marker could not be written.
				// Written again here, so the entry stays kept after a restart.
				if merr := keepTrashEntryInPlace(path); merr != nil {
					logLocalOnly("[worktree-trash] the marker that keeps %s could still not be written: %v", path, merr)
				}
			}
			st.Foreign++
			continue
		}
		if isTrashEntryActive(path) {
			st.Skipped++
			continue
		}
		// os.ReadDir's IsDir is true for a Windows junction, so every entry is
		// lstat'd and read with isWorktreeLink.
		info, lerr := os.Lstat(path)
		if lerr != nil {
			if !errors.Is(lerr, fs.ErrNotExist) {
				st.Failed++
			}
			continue
		}
		if isWorktreeLink(info, path) || !info.IsDir() {
			st.Foreign++
			continue
		}
		gitPath := filepath.Join(path, ".git")
		if gitInfo, gerr := os.Lstat(gitPath); gerr == nil && (gitInfo.IsDir() || isWorktreeLink(gitInfo, gitPath)) {
			st.Foreign++
			continue
		}
		candidates = append(candidates, path)
	}

	// One process scan per pass over every candidate (Linux, macOS): an entry
	// a process's current directory is inside waits for a later pass. A scan
	// that cannot run skips every entry this pass; a build with no scan
	// (Windows) deletes, and a folder something holds there fails its delete.
	inUse := map[string]bool{}
	if len(candidates) > 0 {
		dirs, candidateOf := trashScanDirs(candidates)
		hits, serr := processCwdsWithinFn(context.Background(), dirs)
		switch {
		case errors.Is(serr, errProcessScanUnsupported):
		case serr != nil:
			logLocalOnly("[worktree-trash] %s: the process scan failed, nothing deleted this pass: %v", root, serr)
			st.Skipped += len(candidates)
			candidates = nil
		default:
			for _, h := range hits {
				if c, ok := candidateOf[pathIdentityKey(h)]; ok {
					inUse[pathIdentityKey(c)] = true
				}
			}
		}
	}

	pace := newTrashReapPace()
	for i, path := range candidates {
		if inUse[pathIdentityKey(path)] {
			st.Skipped++
			continue
		}
		// The folders above it, again at the moment of the delete: if either
		// became a link mid-pass, nothing more is deleted under it.
		if err := realDirectoryError(filepath.Dir(trash)); err != nil {
			logLocalOnly("[worktree-trash] %s: stopped: %v", root, err)
			st.Skipped += len(candidates) - i
			break
		}
		if err := realDirectoryError(trash); err != nil {
			logLocalOnly("[worktree-trash] %s: stopped: %v", root, err)
			st.Skipped += len(candidates) - i
			break
		}
		if derr := trashEntryDeletableError(root, path); derr != nil {
			if isTrashEntryActive(path) {
				st.Skipped++
			} else {
				st.Foreign++
			}
			continue
		}
		stats, rerr := linkSafeRemoveAllPaced(path, pace)
		st.Deleted.add(stats)
		if rerr != nil {
			st.Failed++
			logLocalOnly("[worktree-trash] could not delete %s: %v", path, rerr)
			continue
		}
		st.Reaped++
	}

	trashDirMu.Lock()
	trashRemoved := removeEmptyTrashDirLocked(root)
	trashDirMu.Unlock()
	logLocalOnly("[worktree-trash] %s: reaped %d (%d bytes), foreign %d, skipped %d, failed %d, pointers left %d, trash folder removed %v",
		root, st.Reaped, st.Deleted.Bytes, st.Foreign, st.Skipped, st.Failed, st.PointersLeft, trashRemoved)
	return st
}

// trashReaper is the one reaper goroutine and the roots waiting for it.
var trashReaper = struct {
	mu      sync.Mutex
	pending map[string]string
	running bool
	// autoStart is whether a kick starts the goroutine. True in production.
	// The test suite turns it off (worktree_trash_test.go), so a removal in
	// one test never reaps in the background during another; a test drives
	// reapWorktreeTrash or drainTrashReaper itself.
	autoStart bool
	// retries counts, per root (pathIdentityKey), the passes the reaper was
	// sent back for since the root's last kick (afterTrashReapPass).
	retries map[string]int
	// wg counts running reaper goroutines, so a test can wait for one.
	wg sync.WaitGroup
}{pending: map[string]string{}, retries: map[string]int{}, autoStart: true}

// kickTrashReaper sends the reaper to root's trash and remembers root for the
// reaper to return to after a restart. A kick starts the root's retries
// afresh.
func kickTrashReaper(root string) {
	root = filepath.Clean(root)
	rememberTrashRoot(root)
	trashReaper.mu.Lock()
	delete(trashReaper.retries, pathIdentityKey(root))
	trashReaper.mu.Unlock()
	enqueueTrashReap(root)
}

// afterTrashReapPass sends the reaper back to root after trashReapRetryDelay
// when the pass left something it may delete later (Skipped, Failed or
// PointersLeft), at most trashReapMaxRetries times since the root's last kick;
// a pass that left nothing ends the count. What is never the reaper's (Foreign)
// is no reason to come back.
func afterTrashReapPass(root string, st trashReapStats) {
	key := pathIdentityKey(root)
	trashReaper.mu.Lock()
	if st.Skipped+st.Failed+st.PointersLeft == 0 {
		delete(trashReaper.retries, key)
		trashReaper.mu.Unlock()
		return
	}
	n := trashReaper.retries[key]
	if n >= trashReapMaxRetries {
		trashReaper.mu.Unlock()
		logLocalOnly("[worktree-trash] %s: entries are still left after %d passes; the next removal on this root, or the next start, reaps it again",
			root, n+1)
		return
	}
	trashReaper.retries[key] = n + 1
	trashReaper.mu.Unlock()
	trashReapRetryAfter(trashReapRetryDelay, func() { enqueueTrashReap(root) })
}

// enqueueTrashReap adds root to the reaper's pending set and starts the one
// reaper goroutine when it is not running; the goroutine drains the set.
func enqueueTrashReap(root string) {
	root = filepath.Clean(root)
	trashReaper.mu.Lock()
	trashReaper.pending[pathIdentityKey(root)] = root
	start := trashReaper.autoStart && !trashReaper.running
	if start {
		trashReaper.running = true
		trashReaper.wg.Add(1)
	}
	trashReaper.mu.Unlock()
	if start {
		go func() {
			defer trashReaper.wg.Done()
			drainTrashReaper()
		}()
	}
}

// drainTrashReaper reaps pending roots until none is left. A panic in a pass
// is logged and ends the drain, never the desktop app; the next kick starts a
// new one.
func drainTrashReaper() {
	defer func() {
		if r := recover(); r != nil {
			logLocalOnly("[worktree-trash] the reaper stopped: %v", r)
			trashReaper.mu.Lock()
			trashReaper.running = false
			trashReaper.mu.Unlock()
		}
	}()
	for {
		trashReaper.mu.Lock()
		var root string
		for key, r := range trashReaper.pending {
			root = r
			delete(trashReaper.pending, key)
			break
		}
		if root == "" {
			trashReaper.running = false
			trashReaper.mu.Unlock()
			return
		}
		trashReaper.mu.Unlock()
		afterTrashReapPass(root, reapWorktreeTrash(root))
	}
}

// ─── the roots the reaper returns to ────────────────────────────────────────

// trashRootsMu guards worktree-trash-roots.json.
var trashRootsMu sync.Mutex

// trashRootsPath is `<GetConfigDir()>/worktree-trash-roots.json`. A test seam:
// a test points it at a file of its own rather than move the config directory
// every other part of the app reads.
var trashRootsPath = func() string {
	return filepath.Join(GetConfigDir(), trashRootsFileName)
}

// loadTrashRootsLocked reads the list: absolute roots, cleaned, distinct, the
// least recently kicked first, at most maxTrashRoots. A missing or unreadable
// file is an empty list.
func loadTrashRootsLocked() []string {
	raw, err := os.ReadFile(trashRootsPath())
	if err != nil {
		return nil
	}
	var listed []string
	if json.Unmarshal(raw, &listed) != nil {
		return nil
	}
	var roots []string
	seen := map[string]bool{}
	for i := len(listed) - 1; i >= 0 && len(roots) < maxTrashRoots; i-- {
		root := strings.TrimSpace(listed[i])
		if root == "" || !filepath.IsAbs(root) {
			continue
		}
		root = filepath.Clean(root)
		if key := pathIdentityKey(root); !seen[key] {
			seen[key] = true
			roots = append([]string{root}, roots...)
		}
	}
	return roots
}

func saveTrashRootsLocked(roots []string) error {
	if roots == nil {
		roots = []string{}
	}
	raw, err := json.Marshal(roots)
	if err != nil {
		return err
	}
	return writeLedgerFileAtomic(trashRootsPath(), raw)
}

// rememberTrashRoot makes root the most recently kicked root of the list; a
// 17th root drops the least recently kicked one. Nothing is written when root
// is already the most recent.
func rememberTrashRoot(root string) {
	root = filepath.Clean(root)
	if !filepath.IsAbs(root) {
		return
	}
	trashRootsMu.Lock()
	defer trashRootsMu.Unlock()
	roots := loadTrashRootsLocked()
	if n := len(roots); n > 0 && pathIdentityKey(roots[n-1]) == pathIdentityKey(root) {
		return
	}
	next := make([]string, 0, len(roots)+1)
	for _, r := range roots {
		if pathIdentityKey(r) != pathIdentityKey(root) {
			next = append(next, r)
		}
	}
	next = append(next, root)
	if len(next) > maxTrashRoots {
		next = next[len(next)-maxTrashRoots:]
	}
	if err := saveTrashRootsLocked(next); err != nil {
		logLocalOnly("[worktree-trash] could not record the trash root %s: %v", root, err)
	}
}

// trashRootsWith is every persisted root, and root.
func trashRootsWith(root string) []string {
	trashRootsMu.Lock()
	roots := loadTrashRootsLocked()
	trashRootsMu.Unlock()
	if root = strings.TrimSpace(root); root != "" && filepath.IsAbs(root) {
		root = filepath.Clean(root)
		for _, r := range roots {
			if pathIdentityKey(r) == pathIdentityKey(root) {
				return roots
			}
		}
		roots = append(roots, root)
	}
	return roots
}

// startTrashBootReap waits trashBootReapDelay after the desktop app starts, or
// returns when stop closes, then runs the boot reap. The channel it returns is
// closed when it is done.
func startTrashBootReap(stop <-chan struct{}) <-chan struct{} {
	done := make(chan struct{})
	delay := trashBootReapDelay
	go func() {
		defer close(done)
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-stop:
			return
		case <-timer.C:
		}
		runTrashBootReap()
	}()
	return done
}

// runTrashBootReap sends the reaper to every listed root that still has a
// trash folder, and drops from the list every root that has none (the root
// itself gone included). The reaper's pass unlinks pending pointers first, so
// a removal the app crashed in the middle of is finished here.
func runTrashBootReap() {
	trashRootsMu.Lock()
	roots := loadTrashRootsLocked()
	var keep []string
	for _, root := range roots {
		if _, err := os.Lstat(trashDirOf(root)); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		keep = append(keep, root)
	}
	if len(keep) != len(roots) {
		if err := saveTrashRootsLocked(keep); err != nil {
			logLocalOnly("[worktree-trash] could not update the trash roots: %v", err)
		}
	}
	trashRootsMu.Unlock()
	for _, root := range keep {
		enqueueTrashReap(root)
	}
}
