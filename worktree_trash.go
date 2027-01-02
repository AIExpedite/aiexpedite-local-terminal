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
//     busy `changing`. When the uncommitted work was saved in a snapshot, the
//     check compares with the snapshot's index instead, and HEAD and what is
//     staged with what the snapshot was made from; putting the folder back takes
//     the snapshot's ref back too (worktree_snapshot.go);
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
// worktree creation unlink pending pointers first, each checked-out
// submodule's before the worktree's own; one that cannot be unlinked refuses
// the creation. Such an entry's check after the rename may not have finished,
// so the sweep runs it first (unless the removal recorded that it passed:
// trashSettledMarker), against what the removal noted before the rename when the
// folder was not clean (worktree_trash_expect.go), and keeps the entry as `.held`
// when it finds a write. The root is remembered before the
// rename, so the boot reap finds it. While a removal runs, no worktree is
// created in its feature folder, and while a creation runs, no removal takes
// that folder (holdWorktreeCreation).
//
// A RECORD KEPT FOR A POINTER IS RECLAIMED. When a pointer could not be
// unlinked, the admin record stays while it names it, and the answer is still
// `removed`, so the server never asks about that path again. The sweep that
// finally unlinks such a pointer notes the record first, on disk
// (worktree-trash-records.json), and the reaper removes it, by path, once
// nothing in the trash names it and no folder stands at its path
// (reclaimTrashOrphanRecords), after a restart too. Otherwise it would hold the
// feature's branch, which git then refuses to check out anywhere else, for
// months.
//
// A FOLDER KEPT FOR ITS OWNER LOSES ITS POINTER, NOT ITS GIT STATE. A `.held`
// entry (and one kept in place by its marker) keeps every file, and the
// reaper never deletes it. Its `.git` pointer is unlinked all the same, by the
// first sweep that reaches it: the next removal of the same path frees the
// admin record that pointer names, and git gives that name to the next
// worktree of the same repository folder name, in any feature, which a git
// command run in the kept folder (a person's, or an editor's) would then act
// on. Before the pointer goes, the record's HEAD and index are copied into the
// folder (`.aix-kept-git`), so its owner can still see what the late write
// changed. A departure from the build plan's card T1.12, which leaves a held
// entry's pointer alone: there the retry's record removal would free a name
// the pointer still names.
//
// THE REAPER DELETES THE CHILDREN OF A DIRECTORY, so it is narrow by
// construction. It deletes only a real directory whose name is its own pattern
// (`<12 hex>-<6 hex>-<base36 nanoseconds>`), under an `aixwt` and a
// `.aix-trash` that are not links, that holds no `.git` at all (a directory or
// a link there is never its own; a pointer there is the sweep's to unlink once
// it has settled the entry, never the reaper's), proved again at the moment of
// each deletion, and it deletes with the link-safe walk. Everything else under
// `.aix-trash` (a name of another shape, a link, a `.held` entry) is counted
// and never deleted. `.aix-trash` starts with a dot and the feature-folder
// pattern admits none, so no worktree path can ever name it.
//
// The trash is IN MEMORY ONLY for what is being done to an entry now (a
// removal working on it, trashActive; a sweep settling it or the reaper
// deleting it, trashClaims). Each is keyed by the entry's NAME, never its
// path: one root can be reached under two spellings (a junctioned or symlinked
// folder, /var and /private/var), and the name, which embeds a nanosecond
// stamp, is the same under both. What must outlive a restart is on disk: the
// entries themselves, a `.held` entry or marker, the settled marker in an
// admin record, the records waiting to be reclaimed
// (worktree-trash-records.json), and the list of roots the reaper returns to
// 60 seconds after the desktop app starts (worktree-trash-roots.json). An
// entry kept for its owner only in memory (its marker could not be written)
// keeps its pointer, so a later process still checks it rather than delete it.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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

// trashSettledMarker is a file a removal writes into the worktree's admin
// record once the entry needs no check after the rename: the check passed, or
// the removal was a discard, which has none. It holds the entry's name. A sweep
// that finds the entry's pointer still naming that record (the pointer unlink
// failed, or the app stopped before it) then unlinks the pointer without
// checking again: a discard's tree is dirty by design, and a check run again
// would keep it as `.held` for ever. It lives exactly as long as the record,
// which is the only time a sweep reads it. git keeps no file of that name in
// an admin record.
const trashSettledMarker = "aix-trash-settled"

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

	// trashRecordsFileName is the list of admin records kept for a pointer
	// that wait for the reaper (reclaimTrashOrphanRecords), at most
	// maxTrashOrphanRecords of them; a newer one drops the oldest.
	trashRecordsFileName  = "worktree-trash-records.json"
	maxTrashOrphanRecords = 64

	// trashKeptGitDir is the folder an entry kept for its owner gets before
	// its pointer is unlinked: a copy of its admin record's HEAD and index
	// (preserveKeptEntryGitState).
	trashKeptGitDir = ".aix-kept-git"

	// trashLocalReadTimeout bounds, all together, the git reads of local
	// configuration files a pointer unlink makes where no check ran before it
	// (a discard, a settled or kept entry): `git config --file`, which sets up
	// no repository. They run on a context of their own, not the command's,
	// so a removal near the end of the server's wait still unlinks its
	// pointers (trap 7 of the build plan's removal notes).
	trashLocalReadTimeout = 10 * time.Second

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

// trashRename is every rename the trash makes: from and to are inside root, and
// reached from it through no link, so a folder above either of them that became a
// link cannot make it move somebody else's. A test seam.
var trashRename = renameWithin

// trashRenamePause waits between two tries of a rename. A test seam, so no
// test sleeps.
var trashRenamePause = func() { time.Sleep(trashRenameRetryDelay) }

// trashPointerUnlink unlinks one `.git` pointer in the trash, the one at path,
// by calling unlink. A test seam: a test makes it fail, or acts around it.
var trashPointerUnlink = func(path string, unlink func() error) error { return unlink() }

// trashEntryStatus runs one `git status` of the check after the rename: a read
// (wtGitReadRaw: no optional locks, no fsmonitor), untrimmed. A test seam: a
// test makes it fail.
var trashEntryStatus wtGitRunner = wtGitStatus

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

// trashOpenHeldMarker creates the marker that keeps an entry in place
// (keepTrashEntryInPlace), failing when it exists. A test seam: a test makes
// it fail, as a full disk or a trash folder that is not writable does.
var trashOpenHeldMarker = func(path string) (*os.File, error) {
	root := filepath.Dir(filepath.Dir(filepath.Dir(path))) // <root>/aixwt/.aix-trash/<entry>.held
	trash, name, err := openStrictParentOf(root, path)
	if err != nil {
		return nil, err
	}
	defer trash.Close()
	return trash.createFile(name, 0o600)
}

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
		merr := createFolderBelow(root, worktreeRootSegment, worktreeTrashSegment, 0o700)
		if merr != nil && !errors.Is(merr, fs.ErrExist) {
			return "", false, fmt.Errorf("creating the trash folder %s: %w", trash, merr)
		}
		created = merr == nil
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
	return removeOneWithin(root, trash) == nil
}

// renameWithTries renames from to to, both inside root, up to trashRenameTries
// times, trashRenameRetryDelay apart, while the error is one isRenameBusyError
// reads as something holding the folder. Any other error is returned at once. The
// error is the last try's.
func renameWithTries(root, from, to string) error {
	var err error
	for try := 1; try <= trashRenameTries; try++ {
		if err = trashRename(root, from, to); err == nil {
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

// trashEntryKey is what every in-memory set of the trash keys an entry by: its
// name. Never its path: a root reached under two spellings (a junctioned or
// symlinked folder, an 8.3 short name, /var and /private/var on macOS) gives
// two paths for one entry, and a reaper kicked under the other spelling would
// then delete an entry a removal is still checking. The name embeds the
// feature's key, the repository's discriminator and a nanosecond stamp, so no
// two entries share one.
func trashEntryKey(entry string) string {
	return filepath.Base(filepath.Clean(entry))
}

// trashEntrySet is a set of entries, by trashEntryKey.
type trashEntrySet struct {
	mu      sync.Mutex
	entries map[string]bool
}

func (s *trashEntrySet) add(entry string) {
	s.mu.Lock()
	s.entries[trashEntryKey(entry)] = true
	s.mu.Unlock()
}

// claim adds entry and reports true, or reports false when it is already in.
func (s *trashEntrySet) claim(entry string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := trashEntryKey(entry)
	if s.entries[key] {
		return false
	}
	s.entries[key] = true
	return true
}

func (s *trashEntrySet) remove(entry string) {
	s.mu.Lock()
	delete(s.entries, trashEntryKey(entry))
	s.mu.Unlock()
}

func (s *trashEntrySet) has(entry string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.entries[trashEntryKey(entry)]
}

// trashActive is the entries a removal has renamed into the trash and not yet
// finished with. Neither the reaper nor a pointer unlink touches one: the
// removal reads it for its check and may still put it back.
var trashActive = &trashEntrySet{entries: map[string]bool{}}

func markTrashEntryActive(entry string)    { trashActive.add(entry) }
func releaseTrashEntryActive(entry string) { trashActive.remove(entry) }
func isTrashEntryActive(entry string) bool { return trashActive.has(entry) }

// trashClaims is the entries a pointer sweep is settling (its check, its hold,
// its unlinks) or the reaper is deleting, one at a time: a second sweep never
// checks an entry the reaper has begun to delete, whose vanishing files it
// would read as a write and keep half deleted as `.held`, and the reaper never
// deletes an entry a sweep is still checking. Neither waits for the other: a
// sweep that cannot claim an entry counts it pending while its pointer is
// still there, and the reaper leaves it for a later pass.
var trashClaims = &trashEntrySet{entries: map[string]bool{}}

// trashKept is the entries this process never deletes, whatever their name: a
// write landed in one after the proofs and it could be neither put back nor
// renamed to `.held` (keepTrashEntryInPlace). Its marker file says the same to
// a later process; this covers a marker that could not be written.
var trashKept = &trashEntrySet{entries: map[string]bool{}}

func isTrashEntryKept(entry string) bool { return trashKept.has(entry) }

// trashSettled is the entries this process knows need no check after the
// rename (markTrashEntrySettled). The admin record's marker says the same to a
// later process; this covers a marker that could not be written.
var trashSettled = &trashEntrySet{entries: map[string]bool{}}

// markTrashEntrySettled records that entry, the worktree whose admin record is
// adminDir, needs no check after the rename: its check passed, or it was a
// discard. Written before its pointers are unlinked, so a removal that leaves
// a pointer (or stops before the unlink) is not checked again by the sweep.
func markTrashEntrySettled(entry, adminDir string) {
	trashSettled.add(entry)
	if err := replaceAdminRecordFile(adminDir, trashSettledMarker, []byte(trashEntryKey(entry)+"\n")); err != nil {
		logLocalOnly("[worktree-trash] could not record in %s that %s needs no further check (%v); this process remembers it", adminDir, entry, err)
	}
}

// isMarkedSettled reports whether adminDir, entry's own record, carries the
// marker with its name: entry needs no check after the rename.
func isMarkedSettled(entry, adminDir string) bool {
	marked, err := readAdminRecordFile(adminDir, trashSettledMarker)
	return err == nil && marked == trashEntryKey(entry)
}

// clearTrashEntrySettled forgets the settled mark once entry's pointers are
// gone: the marker is removed from adminDir, entry's own record, only while it
// still names entry.
func clearTrashEntrySettled(entry, adminDir string) {
	trashSettled.remove(entry)
	if isMarkedSettled(entry, adminDir) {
		_ = removeOneWithin(adminRecordBase(adminDir), filepath.Join(adminDir, trashSettledMarker))
	}
}

// keepTrashEntryInPlace keeps entry from the reaper where it stands: in
// memory for this process, and with an empty marker file `<entry>.held` beside
// it for every later one. It returns the marker's error, if any.
func keepTrashEntryInPlace(entry string) error {
	trashKept.add(entry)
	f, err := trashOpenHeldMarker(entry + trashHeldSuffix)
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

// releaseKeptTrashEntry takes keepTrashEntryInPlace back, for an entry that was looked at
// after it. An entry whose marker cannot be removed stays kept.
func releaseKeptTrashEntry(entry string) {
	root := filepath.Dir(filepath.Dir(filepath.Dir(entry))) // <root>/aixwt/.aix-trash/<entry>
	if err := removeOneWithin(root, entry+trashHeldSuffix); err != nil {
		logLocalOnly("[worktree-trash] the marker beside %s could not be removed: %v", entry, err)
		return
	}
	trashKept.remove(entry)
}

// ─── the removal ────────────────────────────────────────────────────────────

// removeThroughTrash is steps 10 to 12 of a removal, from the rename on (plan
// §9.2.5), for a worktree every proof and the second busy check passed, with
// the feature-folder fence held by the caller. checkClean is true when the
// removal proved the tree clean, or saved it in snap (every removal that
// discards nothing): the check after the rename then runs. Every refusal before
// the rename changed nothing; after it, the folder is put back, or is removed.
//
// proved is the folder those proofs read. snap is nil for a removal that took no
// snapshot. Its ref was made just before this call, and goes again on every path
// that leaves the folder in place.
//
// declaredUnchanged, when set, says whether the ignored files the owner declared
// are still as the removal found them, with the worktree's files at a path and its
// git directory. No status shows those.
//
// reviewed is the review an owner's Discard is bound to (worktree_discard.go),
// nil for any other removal. The check after the rename then compares the tree
// with that review instead of with a clean one.
//
// unseen is what the removal found that no status shows, and looks for it once more
// (worktree_unseen.go).
func removeThroughTrash(ctx context.Context, wt resolvedWorktreePath, proved folderIdentity, adminDir string, checkClean bool,
	snap *worktreeSnapshot, declaredUnchanged func(at, gitDir string) error, reviewed *reviewedDiscard, unfinished *unfinishedWorktree,
	unseen *unseenWork, res worktreeRemoveResult) (worktreeRemoveResult, error) {
	if err := unseen.noteInner(); err != nil {
		snap.undoRef(ctx)
		return res, fmt.Errorf("%s was not removed: the worktrees in it could not be noted: %w", wt.Abs, err)
	}
	expect := expectationOf(snap, unseen)
	entry, busyErr, err := renameWorktreeIntoTrash(wt, func(entry string) { expect.write(adminDir, entry) })
	if err != nil {
		expect.forget(adminDir)
		unseen.forgetInner()
		snap.undoRef(ctx)
		return res, err
	}
	if busyErr != nil {
		expect.forget(adminDir)
		unseen.forgetInner()
		snap.undoRef(ctx)
		res.setBusy(worktreeBusyRenameDenied, 0, renameDeniedDetail(wt, busyErr))
		return res, nil
	}
	name := filepath.Base(entry)
	res.ChecksPassed = append(res.ChecksPassed, "renamed_to_trash")
	worktreeRemoveAfterTrashRename(entry)
	putBack := func(why string) (worktreeRemoveResult, error) {
		out, err := putTrashEntryBack(wt, entry, why, res)
		if err == nil {
			// Only once the folder is back: one that stays in the trash as
			// `.held` keeps its snapshot too, and the list of the worktrees in it.
			expect.forget(adminDir)
			snap.undoRef(ctx)
			unseen.forgetInner()
		}
		return out, err
	}

	// What the rename moved must be the real directory every proof read, on
	// every removal, a discard included: a worktree path swapped for a link
	// moves the LINK, and a pointer unlink through it would unlink whatever
	// `.git` the link reaches. Anything else goes back where it came from.
	derr := realDirectoryError(entry)
	if derr == nil && !proved.isAt(entry) {
		derr = errors.New("it is another folder")
	}
	if derr != nil {
		return putBack(fmt.Sprintf(
			"%s was not removed: what was moved into the trash is not the folder its checks read (%v)", wt.Abs, derr))
	}

	// The check after the rename. A clean tree was proved, or saved whole in the
	// snapshot, so anything git shows now that the snapshot does not hold was
	// written after the proofs, and a check that cannot run (the
	// command's context ended, git failed) proves nothing either way: both put
	// the folder back.
	var moved []trashMovedSubmodule
	if checkClean {
		run := trashEntryStatus
		if snap != nil {
			serr := snap.checkUnseen(wt.Abs, entry)
			if serr == nil {
				serr = snap.checkRecord(ctx)
			}
			if late := (*snapshotNotNowError)(nil); errors.As(serr, &late) {
				return putBack(late.afterMove())
			}
			if serr != nil {
				return putBack(serr.Error())
			}
			run = snapshotStatusRunner(snap)
		}
		why, changed, found := trashEntryChanged(ctx, run, wt.Abs, adminDir, entry)
		if changed {
			return putBack(why)
		}
		if declaredUnchanged != nil {
			if derr := declaredUnchanged(entry, adminDir); derr != nil {
				return putBack(derr.Error())
			}
		}
		moved = found
		res.ChecksPassed = append(res.ChecksPassed, "unchanged_after_rename")
	}
	if reviewed != nil {
		why, changed, found := reviewed.unchangedInTrash(ctx, wt, adminDir, entry)
		if why != "" {
			out, err := putBack(why)
			if err != nil || !changed {
				return out, err
			}
			return reviewed.keepChanged(ctx, wt, adminDir, why, out), nil
		}
		moved = found
		res.ChecksPassed = append(res.ChecksPassed, "unchanged_after_rename")
	}
	if unfinished != nil {
		if why := unfinished.changedInTrash(ctx, entry); why != "" {
			return putBack(why)
		}
		res.ChecksPassed = append(res.ChecksPassed, "unchanged_after_rename")
	}
	if why := unseen.changedInTrash(ctx, entry); why != "" {
		return putBack(why)
	}
	// From here on the entry needs no check: it passed, or a discard has none.
	// Recorded before the pointers are unlinked, so a sweep that finds a
	// pointer this removal left does not check it again, which for a discard
	// would read the uncommitted changes the person chose to discard as a late
	// write and keep the whole tree as `.held` for ever.
	markTrashEntrySettled(entry, adminDir)
	res.reportSnapshot(snap)

	// The pointers, BEFORE the record (see the file comment): each checked-out
	// submodule's first, because its git directory lives under the admin
	// record's `modules/` and git reuses that name too, then the worktree's
	// own. If one cannot be unlinked the record stays, so no admin name is
	// freed while a pointer still names it, and the reaper tries again (the
	// worktree's own pointer is left for it, so no worktree is created in the
	// meantime), then reclaims the record (reclaimTrashOrphanRecords).
	//
	// After the check, no git runs on the command's context (trap 7 of the
	// build plan's removal notes): once it ends, every git call fails at once.
	// The check found the submodules, so their pointers go from its list; a
	// discard ran no check, and reads their settings on a context of its own.
	var perr error
	if checkClean || reviewed != nil {
		perr = unlinkMovedSubmodulePointers(entry, moved)
	} else {
		perr = unlinkEntrySubmodulePointers(ctx, adminDir, wt.Abs, entry)
	}
	if perr == nil && unseen != nil {
		perr = unlinkInnerPointers(entry, unseen.inner)
	}
	if perr == nil {
		perr = unlinkEntryPointer(entry, entry)
	}
	if perr == nil {
		clearTrashEntrySettled(entry, adminDir)
	}
	if perr != nil {
		res.Removed = true
		res.Reclaim, res.TrashEntry, res.TrashPointerLeft = trashReclaimDeferred, name, true
		res.Detail = fmt.Sprintf("moved into the trash, but its git pointer could not be unlinked (%v), so its admin record %s is kept; the trash reaper unlinks it, then removes the record",
			perr, adminDir)
		res.nameLinksNotSaved(snap)
		releaseTrashEntryActive(entry)
		kickTrashReaper(wt.Root)
		return res, nil
	}
	res.ChecksPassed = append(res.ChecksPassed, "trash_pointer_unlinked")

	// A command error carries no snapshot, and the server answers one with a new
	// claim, for which this snapshot is too old to be reported
	// (findSavedSnapshot); and an owner's Discard has been done. So neither
	// answers one from here on.
	res, err = freeRecordOfTrashed(wt, adminDir, entry, snap != nil || reviewed != nil, res)
	if err == nil {
		res.nameLinksNotSaved(snap)
	}
	return res, err
}

// freeRecordOfTrashed is step 12 of a removal, and its answer: adminDir, the one
// admin record of the worktree that stood at wt's path and is now entry, whose
// pointer is unlinked, goes, then the dependency markers and the emptied feature
// folder. A record that cannot be removed is a command error, which the server
// asks about again; with answerRemoved the answer is removed, and the reaper
// removes the record.
func freeRecordOfTrashed(wt resolvedWorktreePath, adminDir, entry string, answerRemoved bool, res worktreeRemoveResult) (worktreeRemoveResult, error) {
	name := filepath.Base(entry)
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
	if aerr := removeRecordAndInner(adminDir, wt.Abs); aerr != nil {
		releaseTrashEntryActive(entry)
		kickTrashReaper(wt.Root)
		if !answerRemoved {
			return res, fmt.Errorf("removing the admin record %s: %w", adminDir, aerr)
		}
		noteTrashOrphanRecord(adminDir, wt.Abs, entry)
		res.Removed = true
		res.Reclaim, res.TrashEntry = trashReclaimDeferred, name
		res.Detail = fmt.Sprintf("moved into the trash; its admin record %s could not be removed yet (%v), and the trash reaper tries again", adminDir, aerr)
		res.FeatureDirRemoved = pruneEmptyFeatureDir(wt)
		return res, nil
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

// renameDeniedDetail is the sentence of a busy answer whose rename was refused.
func renameDeniedDetail(wt resolvedWorktreePath, err error) string {
	return fmt.Sprintf("%s could not be moved into the trash after %d tries, so something on this computer has a file or folder in it open: %v",
		wt.Abs, trashRenameTries, err)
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
//
// before, which may be nil, is called with the entry when nothing has moved yet.
func renameWorktreeIntoTrash(wt resolvedWorktreePath, before func(entry string)) (entry string, busyErr, err error) {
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
	if before != nil {
		before(entry)
	}
	// The folders the rename moves, proved again at its moment (aixwt and the
	// trash were, by ensureTrashDir): the path policy proved them link-free
	// seconds of proofs ago, and a feature folder or worktree swapped for a
	// link since would move somebody else's folder into this trash.
	if ferr := worktreeFoldersRealError(wt); ferr != nil {
		undo()
		return "", nil, ferr
	}
	markTrashEntryActive(entry)
	if rerr := renameWithTries(wt.Root, wt.Abs, entry); rerr != nil {
		releaseTrashEntryActive(entry)
		undo()
		if isRenameBusyError(rerr) {
			return "", rerr, nil
		}
		if errors.Is(rerr, errStrictLink) {
			return "", nil, policyRefusal(rulePathComponentIsLink, rerr.Error()+"; the policy never moves or deletes through one")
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
	back, err := adminRecordBackPointer(adminDir)
	if err != nil {
		return fmt.Errorf("its back-pointer cannot be read: %w", err)
	}
	if !sameFolder(back, filepath.Join(path, ".git")) {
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
//
// The flag overrides the repository's own `submodule.<name>.ignore` and
// `diff.ignoreSubmodules`, which the removal's proof honoured (worktreeStatus):
// a submodule configured `ignore = all` whose commit is not the one the
// superproject records reads clean to the proof and ` M <path>` here.
// trashStatusShowsAWrite asks the settings about exactly those lines.
func trashEntryStatusArgs(gitDir, workTree string) []string {
	return []string{"--git-dir=" + gitDir, "--work-tree=" + workTree,
		"status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=dirty"}
}

// trashMovedSubmodule is one checked-out submodule of a renamed worktree: its
// repository and where its files are now.
type trashMovedSubmodule struct {
	sub   submoduleGitDir
	files string
}

// trashEntryChanged is the check after the rename (plan §9.2.5 step 10): `git
// status` of the entry, the worktree that stood at oldAbs, against the
// worktree's own admin record, and of each checked-out submodule against its
// own git directory, must print nothing the removal's proof did not read as
// clean (trashStatusShowsAWrite). It returns a sentence and true when one
// shows a write, or when any of it could not run (git failed, ran out of time,
// or the command's context had ended), which counts the same. When it shows
// none, it also returns the checked-out submodules it found, so the pointer
// unlink that follows runs no git on a context that may be about to end
// (unlinkMovedSubmodulePointers). The pointer sweep runs it too, on an entry a
// stopped removal left with its pointer (settleTrashEntryPointer).
//
// run is how the worktree's own statuses run: trashEntryStatus, or for a
// removal that took a snapshot snapshotStatusRunner, which reads the
// snapshot's index and shows only what the snapshot does not hold. A
// submodule is always read with its own index: a snapshot saves nothing in
// one, and the removal's proofs kept every submodule that was not clean.
func trashEntryChanged(ctx context.Context, run wtGitRunner, oldAbs, adminDir, entry string) (string, bool, []trashMovedSubmodule) {
	changedWhy := func(format string, args ...any) (string, bool, []trashMovedSubmodule) {
		return fmt.Sprintf("%s was not removed: "+format, append([]any{oldAbs}, args...)...), true, nil
	}
	subs, overflow, err := findSubmoduleGitDirs(adminDir)
	if err != nil || overflow {
		return changedWhy("its submodules could not be listed for the check after the move into the trash")
	}
	var moved []trashMovedSubmodule
	for _, sub := range subs {
		files, ok, serr := movedSubmoduleWorkTree(ctx, sub, oldAbs, entry)
		if serr != nil {
			return changedWhy("its submodule %s could not be found after the move into the trash: %v", sub.Name, serr)
		}
		if ok {
			moved = append(moved, trashMovedSubmodule{sub: sub, files: files})
		}
	}
	written, err := trashStatusShowsAWrite(ctx, run, adminDir, entry, trashChildGitlinks("", entry, moved))
	if err != nil {
		return changedWhy("its check after the move into the trash could not run: %v", err)
	}
	if written {
		return changedWhy("something was written into it between its checks and its move into the trash")
	}
	for _, m := range moved {
		written, err := trashStatusShowsAWrite(ctx, trashEntryStatus, m.sub.Dir, m.files, trashChildGitlinks(m.sub.Dir, m.files, moved))
		if err != nil {
			return changedWhy("the check of its submodule %s after the move into the trash could not run: %v", m.sub.Name, err)
		}
		if written {
			return changedWhy("something was written into its submodule %s between its checks and its move into the trash", m.sub.Name)
		}
	}
	return "", false, moved
}

// trashChildGitlinks is the path, relative to workTree and slash-separated, of
// every checked-out submodule the repository whose git directory is parentDir
// ("" for the worktree itself) holds directly: the gitlinks its status can
// report. A submodule whose files are not under workTree is left out, so its
// line is never excused.
func trashChildGitlinks(parentDir, workTree string, moved []trashMovedSubmodule) []string {
	var paths []string
	for _, m := range moved {
		if parentDir == "" {
			if m.sub.ParentDir != "" {
				continue
			}
		} else if pathIdentityKey(m.sub.ParentDir) != pathIdentityKey(parentDir) {
			continue
		}
		rel, err := filepath.Rel(workTree, m.files)
		if err != nil || !filepath.IsLocal(rel) {
			continue
		}
		paths = append(paths, filepath.ToSlash(rel))
	}
	return paths
}

// trashStatusShowsAWrite runs the check's status of one repository (its git
// directory gitDir, its files at workTree) through run, and reports whether it
// shows a write. An empty status shows none. So does one whose every line is a
// gitlink of gitlinks changed in the work tree only (` M <path>`) that the
// settings hide (submoduleIgnored): the removal's proof read that submodule the
// same way. Anything else is a write.
func trashStatusShowsAWrite(ctx context.Context, run wtGitRunner, gitDir, workTree string, gitlinks []string) (bool, error) {
	out, err := run(ctx, workTree, trashEntryStatusArgs(gitDir, workTree)...)
	if err != nil {
		return false, err
	}
	if out == "" {
		return false, nil
	}
	paths, ok := unstagedGitlinkLines(out, gitlinks)
	if !ok {
		return true, nil
	}
	for _, p := range paths {
		ignored, err := submoduleIgnored(ctx, workTree, []string{"--git-dir=" + gitDir, "--work-tree=" + workTree}, p)
		if err != nil || ignored != "all" {
			return true, err
		}
	}
	return false, nil
}

// unstagedGitlinkLines returns the paths of a `status --porcelain=v1 -z`
// output when every entry in it is a change in the work tree only (` M`) of
// one of gitlinks, and false otherwise. A staged gitlink change is never
// excused: git shows one whatever the configuration says.
func unstagedGitlinkLines(out string, gitlinks []string) ([]string, bool) {
	known := map[string]bool{}
	for _, p := range gitlinks {
		known[pathIdentityKey(filepath.FromSlash(p))] = true
	}
	var paths []string
	for _, rec := range strings.Split(out, "\x00") {
		if rec == "" {
			continue
		}
		if len(rec) < 4 || rec[:3] != " M " || !known[pathIdentityKey(filepath.FromSlash(rec[3:]))] {
			return nil, false
		}
		paths = append(paths, rec[3:])
	}
	return paths, len(paths) > 0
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
	inside, ok := pathInside(oldWorktree, old)
	if !ok || pathIdentityKey(inside) == pathIdentityKey(oldWorktree) {
		return "", false, fmt.Errorf("its work tree %s is not inside the worktree %s", old, oldWorktree)
	}
	rel, err := filepath.Rel(oldWorktree, inside)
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
		workTree = joinFromFolder(sub.Dir, workTree)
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
		backErr = renameWithTries(wt.Root, entry, wt.Abs)
	}
	if backErr == nil {
		// Back where it was, so a trash folder left empty goes too.
		removeEmptyTrashDirLocked(wt.Root)
		return nil, nil, nil
	}
	if heldErr = renameWithTries(wt.Root, entry, held); heldErr == nil {
		return backErr, nil, nil
	}
	return backErr, heldErr, keepTrashEntryInPlace(entry)
}

// unlinkEntryPointer unlinks `<files>/.git` unless it is a real directory: a
// regular file, and a link too (git follows a `.git` symlink to a file holding
// `gitdir:`, and so does the removal's registration proof), which is unlinked
// itself, never its target. nil when no pointer is left: unlinked, absent, or
// a real directory (a repository of its own, which is no worktree's pointer
// and an entry the reaper never deletes). An error when anything else is
// still there, or cannot be read.
//
// files is the trash entry itself, or a submodule's folder in it. It is opened
// from the entry's root through no link, and the pointer goes through that open
// folder (strict_dir.go): through a link, the `.git` below it would be somebody
// else's. A folder that is gone holds no pointer.
func unlinkEntryPointer(entry, files string) error {
	root := filepath.Dir(filepath.Dir(filepath.Dir(entry))) // <root>/aixwt/.aix-trash/<entry>
	rel, err := filepath.Rel(root, files)
	if err != nil {
		return err
	}
	folder, err := openStrictBelow(root, rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("no pointer is unlinked in %s: %w", files, err)
	}
	defer folder.Close()
	ptr, err := folder.lstat(".git")
	if errors.Is(err, fs.ErrNotExist) || (err == nil && ptr.kind == strictFolder) {
		return nil
	}
	if err != nil {
		return err
	}
	return trashPointerUnlink(folder.at(ptr.name), func() error { return folder.remove(ptr.name) })
}

// trashLocalReadContext is the context of the git reads of local
// configuration files a pointer unlink makes where no check ran before it:
// not the command's, which may end before the unlink (trap 7), and bounded by
// trashLocalReadTimeout of its own.
func trashLocalReadContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), trashLocalReadTimeout)
}

// unlinkEntrySubmodulePointers unlinks the `.git` pointer of every checked-out
// submodule in entry, the worktree that stood at oldAbs, for a path where no
// check after the rename ran (a discard, a settled or kept entry); after a
// check, its own list is used (unlinkMovedSubmodulePointers). A linked
// worktree's submodules keep their git directories under its admin record's
// `modules/`, and git writes each submodule's pointer as a relative path;
// aixwt/<feature> and aixwt/.aix-trash are at the same depth, so after the
// rename each still reaches `<adminDir>/modules/<name>`, which the next
// worktree given the freed admin name recreates when it checks the same
// submodule out. Found the way the check after the rename finds them
// (findSubmoduleGitDirs, movedSubmoduleWorkTree), through no link, with the
// settings read on a context of their own (trashLocalReadContext). An error,
// and nothing more unlinked, when they cannot all be found or one cannot be
// unlinked.
func unlinkEntrySubmodulePointers(ctx context.Context, adminDir, oldAbs, entry string) error {
	moved, err := submodulesMovedWith(ctx, adminDir, oldAbs, entry)
	if err != nil {
		return err
	}
	return unlinkMovedSubmodulePointers(entry, moved)
}

// submodulesMovedWith is the checked-out submodules of the worktree whose record is
// adminDir, which stood at oldAbs and is now at newAbs.
func submodulesMovedWith(ctx context.Context, adminDir, oldAbs, newAbs string) ([]trashMovedSubmodule, error) {
	subs, overflow, err := findSubmoduleGitDirs(adminDir)
	if err != nil {
		return nil, fmt.Errorf("listing its submodules: %w", err)
	}
	if overflow {
		return nil, errors.New("it has more submodule repositories than can be listed")
	}
	if len(subs) == 0 {
		return nil, nil
	}
	rctx, cancel := trashLocalReadContext(ctx)
	defer cancel()
	var moved []trashMovedSubmodule
	for _, sub := range subs {
		files, ok, serr := movedSubmoduleWorkTree(rctx, sub, oldAbs, newAbs)
		if serr != nil {
			return nil, fmt.Errorf("finding its submodule %s: %w", sub.Name, serr)
		}
		if ok {
			moved = append(moved, trashMovedSubmodule{sub: sub, files: files})
		}
	}
	return moved, nil
}

// unlinkMovedSubmodulePointers unlinks the `.git` pointer of each submodule
// in moved, whose files are in entry: file-system work only, so it runs after
// the check after the rename whether or not the command's context has ended.
// Each folder is reached through no link (unlinkEntryPointer). An error, and
// nothing more unlinked, when one cannot be unlinked.
func unlinkMovedSubmodulePointers(entry string, moved []trashMovedSubmodule) error {
	for _, m := range moved {
		rel, rerr := filepath.Rel(entry, m.files)
		if rerr != nil {
			return fmt.Errorf("its submodule %s: %w", m.sub.Name, rerr)
		}
		if !filepath.IsLocal(rel) {
			return fmt.Errorf("its submodule %s: %s is not inside %s", m.sub.Name, m.files, entry)
		}
		if uerr := unlinkEntryPointer(entry, m.files); uerr != nil {
			return fmt.Errorf("its submodule %s: %w", m.sub.Name, uerr)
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

// trashPendingPointer is one pointer in the trash a sweep could not prove gone.
type trashPendingPointer struct {
	// Root is the root whose trash holds it.
	Root string
	// Entry is the entry, or the trash folder itself when that cannot be
	// listed.
	Entry string
	// Record is the admin record the pointer names, when it could be read and
	// names one that exists; "" otherwise.
	Record string
	// Unreadable is true when the trash or the entry cannot be read, so what
	// any pointer in it names is unknown.
	Unreadable bool
}

// unlinkTrashPointers unlinks `<entry>/.git`, when it is a regular file, in
// every entry of the trash of each root, and returns the entries where that
// failed (plan §9.2.5 steps 2 and 11). It runs first in every reaper pass, in
// the folder-already-gone branch of a removal before the admin record goes, and
// before every worktree creation (those two through sweepTrashPointers, with
// their command's context).
//
// "Every entry" is every real directory whose name is the reaper's pattern,
// and every `<entry>.held` folder too: a held folder keeps its files, never its
// pointer, because the next removal of the same path frees the admin record
// that pointer names (its HEAD and index are copied into the folder first,
// preserveKeptEntryGitState; a departure from card T1.12, which never touches
// a held entry). Nothing is followed: a root whose `aixwt` or
// `.aix-trash` is a link or not a directory is not looked into, and an entry
// that is a link is skipped. An entry a removal is still working on is
// skipped, not pending: that removal unlinks it, or puts it back, and no
// creation in its feature folder runs meanwhile (holdWorktreeCreation). An
// entry another sweep is settling, or the reaper is deleting (trashClaims), is
// pending while its pointer is still there.
//
// Each checked-out submodule's pointer goes before the entry's own, as in the
// removal: git writes a submodule's pointer as a relative path, which reaches
// `<record>/modules/<name>` from the trash too, and git recreates that folder
// when it gives the record's name to the next worktree of the same repository
// folder name and checks the submodule out (settleTrashEntryPointer).
//
// A pattern entry whose pointer still names an admin record that exists was
// left by a removal that stopped, or could not unlink the pointer. Unless the
// removal recorded that the entry needs no check (trashSettledMarker), it
// stopped before its check after the rename finished, so that check runs here
// first: one that finds a write, or cannot run, keeps the entry as
// `<entry>.held` (also a departure from card T1.12, whose sweep only unlinks:
// an unchecked entry would otherwise be deleted with the write in it).
//
// A trash that cannot be read is reported as pending too: no pointer in it can
// be proved gone. A trash that is gone (the reaper removed it once it was
// empty) holds none.
func unlinkTrashPointers(roots []string) []string {
	var entries []string
	for _, p := range sweepTrashPointers(context.Background(), roots) {
		entries = append(entries, p.Entry)
	}
	return entries
}

// sweepTrashPointers is unlinkTrashPointers with the caller's context, which
// bounds every check the sweep runs, telling what each pending pointer names.
// A removal or a creation passes its command's context, so a slow check never
// runs past the time the server waits for the answer: one that runs out leaves
// its entry pending, never held.
func sweepTrashPointers(ctx context.Context, roots []string) []trashPendingPointer {
	var pending []trashPendingPointer
	for _, root := range roots {
		pending = appendPendingTrashPointers(ctx, pending, root)
	}
	return pending
}

func appendPendingTrashPointers(ctx context.Context, pending []trashPendingPointer, root string) []trashPendingPointer {
	if !filepath.IsAbs(root) {
		return pending
	}
	root = filepath.Clean(root)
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
		return append(pending, trashPendingPointer{Root: root, Entry: trash, Unreadable: true})
	}
	for _, e := range entries {
		if !isTrashEntryName(e.Name()) {
			continue
		}
		entry := filepath.Join(trash, e.Name())
		info, lerr := os.Lstat(entry)
		if lerr != nil {
			if !errors.Is(lerr, fs.ErrNotExist) {
				pending = append(pending, trashPendingPointer{Root: root, Entry: entry, Unreadable: true})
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
		if !trashClaims.claim(entry) {
			// Another sweep is settling it, or the reaper is deleting it.
			// Never touched here; pending while its pointer is still there.
			if trashEntryHasPointer(entry) {
				record, _ := entryPointerRecord(entry)
				pending = append(pending, trashPendingPointer{Root: root, Entry: entry, Record: record})
			}
			continue
		}
		record, serr := settleTrashEntryPointer(ctx, trash, entry)
		trashClaims.remove(entry)
		if serr != nil {
			logLocalOnly("[worktree-trash] could not unlink the git pointer of %s: %v", entry, serr)
			pending = append(pending, trashPendingPointer{Root: root, Entry: entry, Record: record})
		}
	}
	return pending
}

// trashEntryHasPointer reports whether `<entry>/.git` is there and is not a
// real directory: a pointer git would follow.
func trashEntryHasPointer(entry string) bool {
	ptr := filepath.Join(entry, ".git")
	info, err := os.Lstat(ptr)
	return err == nil && (!info.IsDir() || isWorktreeLink(info, ptr))
}

// trashEntryHeldOnDisk reports whether entry is kept for its owner in a way a
// later process sees too: a `.held` folder, or an entry with its marker beside
// it (an unreadable marker counts as one). An entry this process keeps only
// in memory, because its marker could not be written, has the marker written
// again here; when that fails once more, err says so, and the caller leaves
// the entry's pointer: the pointer is what makes a sweep in a later process
// check the entry again and keep it, where without it the reaper would delete
// the write it holds.
func trashEntryHeldOnDisk(entry string) (bool, error) {
	if strings.HasSuffix(filepath.Base(entry), trashHeldSuffix) {
		return true, nil
	}
	if _, err := os.Lstat(entry + trashHeldSuffix); !errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if !isTrashEntryKept(entry) {
		return false, nil
	}
	if merr := keepTrashEntryInPlace(entry); merr != nil {
		return true, fmt.Errorf("%s is kept by this process only: its marker %s could not be written (%v), so its pointer is left for a later sweep",
			entry, entry+trashHeldSuffix, merr)
	}
	return true, nil
}

// settleTrashEntryPointer unlinks the pointers of entry, a real directory in
// trash that the caller has claimed (trashClaims), and returns the admin record
// its pointer named, if one existed.
//
// An entry whose pointer names no record that exists, or that has none, was
// past its check: nothing is checked, and its pointers go. A pointer that
// names nothing may still be followed by submodules' pointers, which name
// folders under that record's `modules/`, found from `.gitmodules` since no
// record is left to read them from (unlinkGitmodulesPointers).
//
// An entry whose pointer still names a record keeps it until the check after
// the rename has passed: a `.held` or kept entry keeps its files and is never
// checked; a removal that recorded the entry settled (trashSettledMarker, a
// discard included) is not checked again; one whose removal noted what it must
// still match is held against that (worktree_trash_expect.go); any other runs the check
// against the record and the worktree path the record names, or, for a worktree that was
// never finished, the look its removal stopped before (unfinishedInTrash):
// files that git had not checked out are no write. Clean, its pointers go and
// the reaper may delete it. A write, or a check that cannot run, keeps the
// entry as `<entry>.held` (or in place, by a marker, when that rename fails),
// and then its pointers go; a check cut short by the caller's context, or whose
// git could not be started, keeps nothing and leaves the pointer for a later sweep, and so does an entry kept
// only in this process's memory (its marker could not be written,
// trashEntryHeldOnDisk): its pointer is what a later process checks it by.
//
// A pointer that names anything but the record of the worktree the entry was
// (trashEntryOrigin) was written after the removal's proofs, which is a write
// like any other. Nothing is read from where it leads, and nothing there is
// ever removed for it.
//
// The pointers go as the removal unlinks them, each checked-out submodule's
// before the entry's own. A kept entry gets a copy of its record's HEAD and
// index first (preserveKeptEntryGitState). When the entry is the reaper's to
// delete, its record is noted for the reaper to reclaim, on disk, BEFORE its
// own pointer goes (noteTrashOrphanRecord): once the pointer is gone, nothing
// else says which record it kept.
func settleTrashEntryPointer(ctx context.Context, trash, entry string) (string, error) {
	adminDir, live := entryPointerRecord(entry)
	if !live {
		if trashEntryHasPointer(entry) {
			if err := unlinkGitmodulesPointers(ctx, trash, entry); err != nil {
				return "", fmt.Errorf("its submodules' pointers: %w", err)
			}
		}
		return "", unlinkEntryPointer(entry, entry)
	}
	held, herr := trashEntryHeldOnDisk(entry)
	if herr != nil {
		return adminDir, herr
	}
	ctx, oldAbs, foreign := trashEntryOrigin(ctx, entry, adminDir)
	if foreign != nil && (ctx.Err() != nil || wtGitTimedOut(foreign)) {
		return adminDir, fmt.Errorf("whose worktree it was could not be told in time, so the entry is left for a later sweep: %w", foreign)
	}
	settled := trashSettled.has(entry) || (foreign == nil && isMarkedSettled(entry, adminDir))
	var moved []trashMovedSubmodule
	checked := false
	if !held && !settled {
		why, changed := "", false
		// The note first: a worktree that was never finished can be saved or given up too.
		var expect *trashExpectation
		var unfinished *unfinishedWorktree
		if foreign == nil {
			expect = readTrashExpectation(entry, adminDir, oldAbs)
			defer expect.cleanup()
		}
		if foreign == nil && expect == nil {
			var uerr error
			if unfinished, uerr = unfinishedInTrash(adminDir, oldAbs); uerr != nil {
				return adminDir, fmt.Errorf("whether it was ever finished cannot be read now: %w", uerr)
			}
		}
		var notStarted atomic.Bool
		ctx := context.WithValue(ctx, gitNotStartedKey{}, &notStarted)
		switch {
		case foreign != nil:
			why, changed = fmt.Sprintf("%s was not deleted: its pointer does not lead to the record of the worktree it was (%v)", entry, foreign), true
		case unfinished != nil:
			why = unfinished.changedInTrash(ctx, entry)
			changed = why != ""
		case expect != nil:
			why, moved = expect.changedInTrash(ctx, oldAbs, adminDir, entry)
			changed = why != ""
		default:
			why, changed, moved = trashEntryChanged(ctx, trashEntryStatus, oldAbs, adminDir, entry)
			inner := listedInner(adminDir, oldAbs)
			for _, in := range inner {
				if !changed && !in.gone {
					why, changed, _ = trashEntryChanged(ctx, trashEntryStatus, in.path, in.adminDir, filepath.Join(entry, in.rel))
				}
			}
			if !changed {
				unseen := &unseenWork{adminDir: adminDir, wt: resolvedWorktreePath{Abs: oldAbs}, inner: inner}
				if late := unseen.newInner(entry); late != "" {
					why, changed = fmt.Sprintf("%s was not deleted: %s", entry, late), true
				}
			}
		}
		if changed {
			if cerr := ctx.Err(); cerr != nil {
				return adminDir, fmt.Errorf("%s; the check ran out of the command's time (%v), so the entry is left for a later sweep", why, cerr)
			}
			if notStarted.Load() {
				return adminDir, fmt.Errorf("%s; git could not be started for the check, so the entry is left for a later sweep", why)
			}
			kept, herr := holdTrashLeftover(trash, entry)
			if herr != nil {
				return adminDir, fmt.Errorf("%s; it could not be kept on disk (%w), so its pointer is left", why, herr)
			}
			logLocalOnly("[worktree-trash] %s; it is kept as %s", why, kept)
			entry, held = kept, true
		} else {
			checked = unfinished == nil
			if expect != nil {
				// Once its pointers begin to go, the check would not pass again.
				markTrashEntrySettled(entry, adminDir)
			}
		}
	}
	if held && foreign == nil {
		preserveKeptEntryGitState(entry, adminDir)
	}
	var perr error
	switch {
	case checked:
		perr = unlinkMovedSubmodulePointers(entry, moved)
	case foreign == nil:
		perr = unlinkEntrySubmodulePointers(ctx, adminDir, oldAbs, entry)
	default:
		perr = unlinkGitmodulesPointers(ctx, trash, entry)
	}
	if perr != nil {
		return adminDir, fmt.Errorf("its submodules' pointers: %w", perr)
	}
	if foreign == nil {
		inner := listedInner(adminDir, oldAbs)
		if held {
			late, err := lateInner(adminDir, oldAbs, entry, inner)
			if err != nil {
				return adminDir, err
			}
			inner = append(inner, late...)
		}
		if err := settleInnerPointers(ctx, entry, inner, held); err != nil {
			return adminDir, err
		}
	}
	if !held && foreign == nil {
		noteTrashOrphanRecord(adminDir, oldAbs, entry)
	}
	if err := unlinkEntryPointer(entry, entry); err != nil {
		return adminDir, err
	}
	if foreign == nil {
		clearTrashEntrySettled(entry, adminDir)
	}
	return adminDir, nil
}

// trashEntryOrigin is the repository whose worktree entry was, in a context for
// the git calls on it, and the path where that worktree stood. adminDir is the
// record entry's pointer names.
//
// The pointer is a file in the worktree, so whatever worked there could write
// any path into it. The name of the entry is the app's own (trashEntryName):
// the record has to say that its worktree stood where that name says, under
// the root this trash is in. An error when it does not, or when git finds no
// repository there that it accepts.
func trashEntryOrigin(ctx context.Context, entry, adminDir string) (context.Context, string, error) {
	repo, err := lookForGitRepository(ctx, entry)
	if err != nil {
		return ctx, "", err
	}
	record, stood, err := repo.recordAt(repo.gitDir)
	if err != nil {
		return ctx, "", err
	}
	wt, ours := worktreePathOfRecord(stood)
	if ours {
		var prefix string
		prefix, ours = trashEntryPrefix(wt)
		ours = ours && strings.HasPrefix(trashEntryKey(entry), prefix) &&
			sameFolder(filepath.Join(wt.Root, worktreeRootSegment), filepath.Dir(filepath.Dir(entry)))
	}
	if !ours || !sameFolder(record, adminDir) {
		return ctx, "", recordOfAnother(stood)
	}
	return withGitRepository(ctx, repo), stood, nil
}

// preserveKeptEntryGitState copies the HEAD and the index of adminDir, the
// admin record entry's pointer names, into `<entry>/.aix-kept-git`, once,
// before that pointer is unlinked: entry is kept for its owner because a write
// landed in it while it was being removed, and without its pointer git no
// longer reads it as a worktree. With the copies its owner can still compare
// the folder with what it held (the README written beside them says how).
// The index's objects are in the main repository, which keeps them. Only
// regular files are copied, into a folder this call creates, inside a real
// directory: an existing `.aix-kept-git` (an earlier sweep's) is left as it
// is, and nothing is written through a link. Best effort: a copy that fails
// is logged, and the pointer goes all the same, because a pointer left would
// reach whichever worktree git gives the record's name to next. A
// submodule's own git directory, under the record's `modules/`, is not
// copied.
func preserveKeptEntryGitState(entry, adminDir string) { preserveKeptGitState(entry, entry, adminDir) }

// preserveKeptGitState is preserveKeptEntryGitState for the worktree whose files are at
// files: the entry, or a worktree that stood inside it.
func preserveKeptGitState(entry, files, adminDir string) {
	notKept := func(err error) {
		logLocalOnly("[worktree-trash] could not keep the git state of %s (%v); its pointer is unlinked all the same", files, err)
	}
	record, err := openAdminRecord(adminDir)
	if err != nil {
		notKept(err)
		return
	}
	defer record.Close()
	root := filepath.Dir(filepath.Dir(filepath.Dir(entry))) // <root>/aixwt/.aix-trash/<entry>
	rel, err := filepath.Rel(root, files)
	if err != nil {
		notKept(err)
		return
	}
	folder, err := openStrictBelow(root, rel)
	if err != nil {
		notKept(err)
		return
	}
	defer folder.Close()
	if err := folder.createFolder(trashKeptGitDir, 0o700); err != nil {
		if !errors.Is(err, fs.ErrExist) {
			notKept(err)
		}
		return
	}
	dst, err := folder.dir(trashKeptGitDir)
	if err != nil {
		notKept(err)
		return
	}
	defer dst.Close()
	var failed []string
	for _, name := range []string{"HEAD", "index"} {
		if _, err := copyStrictFile(record, name, dst, name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			failed = append(failed, fmt.Sprintf("%s: %v", name, err))
		}
	}
	commonDir := filepath.Dir(filepath.Dir(adminDir))
	readme := fmt.Sprintf("AI Expedite kept the folder above for you: something was written into it while it was being removed.\n"+
		"Its git pointer was unlinked, because the admin record it named (%s) goes with the next removal of its path, and git reuses that name.\n"+
		"HEAD and index here are that record's, copied before the pointer went. To see what changed since its checks\n"+
		"(the folder against that index, then the files git did not track):\n"+
		"  GIT_INDEX_FILE=<this folder>/index git --git-dir=%s --work-tree=<the folder above> diff\n"+
		"  GIT_INDEX_FILE=<this folder>/index git --git-dir=%s --work-tree=<the folder above> ls-files --others --exclude-standard\n",
		adminDir, commonDir, commonDir)
	if err := dst.writeNewFile("README.txt", []byte(readme), 0o600); err != nil {
		failed = append(failed, fmt.Sprintf("README.txt: %v", err))
	}
	if len(failed) > 0 {
		logLocalOnly("[worktree-trash] could not keep all the git state of %s (%s); its pointer is unlinked all the same", files, strings.Join(failed, "; "))
	}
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

// unlinkGitmodulesPointers unlinks the `.git` pointer of every submodule the
// `.gitmodules` file of entry lists, and of each such submodule in turn
// (nested, to maxSubmoduleNesting levels, at most maxSubmoduleGitDirs
// submodule folders in all), for an entry whose pointer names no admin record
// any more, so no record can list them. A path that leaves its repository, or
// is reached through a link, or is not a real directory, holds no pointer of
// the entry's: it is skipped, never followed. The files are read on a context
// of their own (trashLocalReadContext): no check ran before this unlink. An
// error, and nothing more unlinked, when a `.gitmodules` cannot be read or a
// pointer cannot be unlinked.
func unlinkGitmodulesPointers(ctx context.Context, trash, entry string) error {
	ctx, cancel := trashLocalReadContext(ctx)
	defer cancel()
	type repo struct {
		dir   string
		depth int
	}
	queue := []repo{{dir: entry}}
	listed := 0
	for len(queue) > 0 {
		r := queue[0]
		queue = queue[1:]
		declared, err := declaredSubmodules(ctx, trash, r.dir)
		if err != nil {
			return err
		}
		for _, p := range slices.Sorted(maps.Keys(declared)) {
			rel := filepath.FromSlash(p)
			// A path through a link is no folder of the entry's. That is looked
			// at here so that it is passed over; the unlink below refuses one
			// that appears later (unlinkEntryPointer).
			if !filepath.IsLocal(rel) || refuseLinkedComponents(r.dir, rel) != nil {
				continue
			}
			files := filepath.Join(r.dir, rel)
			info, lerr := os.Lstat(files)
			if lerr != nil {
				if errors.Is(lerr, fs.ErrNotExist) {
					continue
				}
				return lerr
			}
			if isWorktreeLink(info, files) || !info.IsDir() {
				continue
			}
			// Only a folder that is there counts toward the bound: a
			// repository may list many submodules it never checked out.
			listed++
			if listed > maxSubmoduleGitDirs {
				return fmt.Errorf("%s holds more than %d submodule folders", entry, maxSubmoduleGitDirs)
			}
			if uerr := unlinkEntryPointer(entry, files); uerr != nil {
				return fmt.Errorf("its submodule %s: %w", p, uerr)
			}
			if r.depth+1 < maxSubmoduleNesting {
				queue = append(queue, repo{dir: files, depth: r.depth + 1})
			}
		}
	}
	return nil
}

// holdTrashLeftover keeps entry from the reaper, under trashDirMu: renamed to
// `<entry>.held` when that name is free, else kept in place
// (keepTrashEntryInPlace: in this process, and by a marker). It returns where
// the entry now is. When neither the rename nor the marker worked, the entry
// is kept by this process only, and the error says so: the caller then leaves
// its pointer, which is what makes a later process check it again rather than
// delete it. Nothing is renamed or written while `aixwt` or the trash is not a
// real directory.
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
	var renameErr error
	if _, err := os.Lstat(held); errors.Is(err, fs.ErrNotExist) {
		if renameErr = renameWithTries(filepath.Dir(filepath.Dir(trash)), entry, held); renameErr == nil {
			return held, nil
		}
	}
	if merr := keepTrashEntryInPlace(entry); merr != nil {
		logLocalOnly("[worktree-trash] %s is kept where it is by this process only: renaming it to %s failed (%v) and so did writing its marker (%v)",
			entry, held, renameErr, merr)
		return entry, fmt.Errorf("renaming it to %s failed (%v) and its marker could not be written (%v)", held, renameErr, merr)
	}
	return entry, nil
}

// trashPointersPendingError refuses a new worktree while a pointer in the trash
// of any persisted root, or of root, could not be unlinked: git would give the
// new worktree an admin name that pointer may still name. Nothing has been
// created when it returns an error, and the reaper is sent to each root that
// holds one.
//
// A trash that cannot be read refuses only a creation on its own root, where
// it may hold an entry of the very path being created, whose stale record the
// creation is about to clear. On any other root it is logged and passed over:
// an entry there names a record of a worktree under that root, which no
// creation here frees, and a trash that stays unreadable (an old root whose
// folder lost its permissions) would otherwise stop every worktree on this
// computer for good.
func trashPointersPendingError(ctx context.Context, root string) error {
	root = filepath.Clean(root)
	var blocking []string
	pendingRoots := map[string]string{}
	for _, p := range sweepTrashPointers(ctx, trashRootsWith(root)) {
		if p.Unreadable && pathIdentityKey(p.Root) != pathIdentityKey(root) {
			logLocalOnly("[worktree-trash] %s cannot be read; it is under another root than %s, so it refuses no creation there", p.Entry, root)
			continue
		}
		blocking = append(blocking, p.Entry)
		pendingRoots[pathIdentityKey(p.Root)] = p.Root
	}
	for _, r := range pendingRoots {
		enqueueTrashReap(r)
	}
	if len(blocking) == 0 {
		return nil
	}
	return fmt.Errorf("not creating a worktree while a worktree's git pointer in the trash could not be unlinked (%s): git could give the new worktree the admin record that pointer names; the trash reaper unlinks it",
		strings.Join(blocking, ", "))
}

// holdWorktreeCreation registers a creation at wt in its feature folder, as a
// command (registerLiveWorkDir), until the returned release runs. It is
// refused, with nothing created and nothing of git's bookkeeping removed,
// while a removal holds that folder (fenceFeatureFolder): a removal that has
// renamed this very path into the trash still reads its admin record for the
// check after the rename and may put the folder back, and an ensure that
// cleared that "stale" record and ran `git worktree add` would hand the freed
// admin name to the new worktree, whose record the removal would then check,
// and remove. Held through the creation, it refuses a removal of the folder in
// turn: a removal's folder-already-gone branch that started while the creation
// cleared the record and added the worktree would otherwise remove the record
// `git worktree add` had just written.
func holdWorktreeCreation(wt resolvedWorktreePath) (release func(), err error) {
	key := liveWorkDirCommandKey("worktree-create")
	if err := registerLiveWorkDir(key, filepath.Dir(wt.Abs)); err != nil {
		return func() {}, fmt.Errorf("not creating the worktree %s while a removal is working in its feature folder; ensure it again once the removal has answered: %w",
			wt.Abs, err)
	}
	var once sync.Once
	return func() { once.Do(func() { releaseLiveWorkDir(key) }) }, nil
}

// trashEntryPrefix is the start every trash entry of wt's path has: its
// feature's key and its repository's discriminator (trashEntryName).
func trashEntryPrefix(wt resolvedWorktreePath) (string, bool) {
	name, err := trashEntryName(wt, 1<<40)
	if err != nil {
		return "", false
	}
	return name[:12+1+worktreeRepoDiscriminatorLength+1], true
}

// heldTrashEntriesOf names the entries kept for their owner in wt's root's
// trash that an earlier removal of wt's path left: a `.held` folder, or the
// marker of one kept in place. A write landed in each while it was being
// removed, so it is never deleted, and every later answer about that path
// says where it is.
func heldTrashEntriesOf(wt resolvedWorktreePath) []string {
	prefix, ok := trashEntryPrefix(wt)
	if !ok {
		return nil
	}
	trash := trashDirOf(wt.Root)
	if realDirectoryError(filepath.Dir(trash)) != nil || realDirectoryError(trash) != nil {
		return nil
	}
	entries, err := os.ReadDir(trash)
	if err != nil {
		return nil
	}
	var held []string
	for _, e := range entries {
		n := e.Name()
		if strings.HasSuffix(n, trashHeldSuffix) && trashEntryPattern.MatchString(strings.TrimSuffix(n, trashHeldSuffix)) &&
			strings.HasPrefix(n, prefix) {
			held = append(held, n)
		}
	}
	return held
}

// heldTrashFoldersOf is where the folders of heldTrashEntriesOf are: beside its marker,
// for one kept in place.
func heldTrashFoldersOf(wt resolvedWorktreePath) []string {
	var folders []string
	for _, name := range heldTrashEntriesOf(wt) {
		marked := filepath.Join(trashDirOf(wt.Root), name)
		for _, folder := range []string{marked, strings.TrimSuffix(marked, trashHeldSuffix)} {
			if info, err := os.Lstat(folder); err == nil && info.IsDir() {
				folders = append(folders, folder)
			}
		}
	}
	return folders
}

// heldTrashNote tells a person about them, after another sentence. "" when there are none.
func heldTrashNote(wt resolvedWorktreePath) string {
	held := heldTrashFoldersOf(wt)
	if len(held) == 0 {
		return ""
	}
	logLocalOnly("[worktree-trash] %s is gone, and its earlier removal kept %s for its owner", wt.Abs, strings.Join(held, ", "))
	return "; an earlier removal of this path kept a folder in the trash for its owner, because something was written into it while it was being removed, or that could not be ruled out: " +
		strings.Join(held[:min(len(held), maxHeldEntries)], ", ") + "; it is never deleted automatically. Look at what is in it, and delete the folder when nobody needs it"
}

// ─── the reaper ─────────────────────────────────────────────────────────────

// trashReapStats is what one reaper pass over one root did.
type trashReapStats struct {
	// Reaped is the entries deleted, and Deleted what their deletes did.
	Reaped  int
	Deleted linkSafeDeleteStats
	// Foreign is everything under the trash that is not the reaper's to delete:
	// a name of another shape, a link, a `.held` folder or marker and the entry
	// it keeps, an entry whose `.git` is a real directory.
	Foreign int
	// Skipped is entries left for a later pass: one a removal is working on,
	// one whose `.git` pointer is still there (the sweep has not settled it),
	// one a process's current directory is inside (Linux, macOS), or every
	// candidate of a pass whose process scan failed.
	Skipped int
	// Failed is entries whose delete failed. Logged; the next one continues.
	Failed int
	// PointersLeft is the pointers unlinkTrashPointers could not unlink.
	PointersLeft int
	// RecordsRemoved is the admin records kept for a pointer that this pass
	// removed once the pointer was gone (reclaimTrashOrphanRecords), and
	// RecordsLeft those still waiting: a pointer still names one, or a session
	// or command is working in its feature folder.
	RecordsRemoved int
	RecordsLeft    int
}

// errTrashEntryNotYet marks a reason trashEntryDeletableError gives that a
// later pass can see gone: a removal is working on the entry, or its `.git`
// pointer is still there. The pass counts such an entry Skipped, so the
// reaper comes back for it; any other reason is Foreign.
var errTrashEntryNotYet = errors.New("not yet the reaper's to delete")

// trashEntryDeletableError says why the entry at path under root's trash is not
// the reaper's to delete right now, or nil. Run at the moment of each delete:
// `aixwt` and `.aix-trash` are real directories, the entry is a real
// directory with the reaper's own name, no removal is working on it, nothing
// keeps it, and it holds no `.git` at all. A real `.git` directory is a
// repository of its own, never the reaper's. A pointer (a file, or a link) is
// the sweep's to unlink, and only once it has settled the entry: checked it,
// kept it or found it settled, and noted the record the pointer kept
// (settleTrashEntryPointer). The pointer is the one sign that has not
// happened yet, so the reaper never deletes an entry that still has one: a
// sweep that gave up on it (its command's time ran out, its unlink failed)
// would otherwise see the entry, and a write it may hold, deleted unchecked,
// or the record it kept forgotten.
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
		return fmt.Errorf("%w: a removal is still working on %s", errTrashEntryNotYet, path)
	}
	if isTrashEntryKept(path) {
		return fmt.Errorf("%s is kept", path)
	}
	if _, err := os.Lstat(path + trashHeldSuffix); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s is kept by %s", path, path+trashHeldSuffix)
	}
	gitPath := filepath.Join(path, ".git")
	gitInfo, err := os.Lstat(gitPath)
	switch {
	case err == nil && gitInfo.IsDir() && !isWorktreeLink(gitInfo, gitPath):
		return fmt.Errorf("%s holds a git repository of its own", path)
	case err == nil:
		return fmt.Errorf("%w: %s still holds its git pointer, which only the pointer sweep unlinks, once it has settled the entry", errTrashEntryNotYet, path)
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("%w: whether %s still holds its git pointer cannot be read: %v", errTrashEntryNotYet, path, err)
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
// root); then every admin record kept for a pointer that is gone now
// (reclaimTrashOrphanRecords, whatever root it is under). Synchronous; the
// reaper goroutine calls it per root.
func reapWorktreeTrash(root string) trashReapStats {
	st := reapTrashEntries(root)
	st.RecordsRemoved, st.RecordsLeft = reclaimTrashOrphanRecords()
	if st.RecordsRemoved+st.RecordsLeft > 0 {
		logLocalOnly("[worktree-trash] admin records kept for a pointer: removed %d, still waiting %d", st.RecordsRemoved, st.RecordsLeft)
	}
	return st
}

// reapTrashEntries is reapWorktreeTrash's pass over root's own trash.
func reapTrashEntries(root string) trashReapStats {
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
		// Its `.git`: a real directory is a repository of its own, never the
		// reaper's; a pointer still there (a file or a link: the sweep above
		// could not settle the entry, or another sweep is settling it) waits
		// for a later pass, because only the sweep removes a pointer, once it
		// has checked the entry and noted the record it kept
		// (trashEntryDeletableError).
		gitPath := filepath.Join(path, ".git")
		gitInfo, gerr := os.Lstat(gitPath)
		switch {
		case gerr == nil && gitInfo.IsDir() && !isWorktreeLink(gitInfo, gitPath):
			st.Foreign++
			continue
		case gerr == nil || !errors.Is(gerr, fs.ErrNotExist):
			st.Skipped++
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
		// Claimed for the delete (trashClaims): a sweep never checks, holds or
		// settles an entry while it is being deleted, and a sweep settling one
		// now leaves it to a later pass.
		if !trashClaims.claim(path) {
			st.Skipped++
			continue
		}
		if derr := trashEntryDeletableError(root, path); derr != nil {
			trashClaims.remove(path)
			if errors.Is(derr, errTrashEntryNotYet) {
				st.Skipped++
			} else {
				st.Foreign++
			}
			continue
		}
		// From the root again, through no link: what the checks above read by
		// path may have been swapped since.
		stats, rerr := linkSafeRemoveWhatGoes(root, path, pace)
		trashClaims.remove(path)
		trashSettled.remove(path)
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
// when the pass left something it may delete later (Skipped, Failed,
// PointersLeft or RecordsLeft), at most trashReapMaxRetries times since the
// root's last kick;
// a pass that left nothing ends the count. What is never the reaper's (Foreign)
// is no reason to come back.
func afterTrashReapPass(root string, st trashReapStats) {
	key := pathIdentityKey(root)
	trashReaper.mu.Lock()
	if st.Skipped+st.Failed+st.PointersLeft+st.RecordsLeft == 0 {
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

// trashStillEmptying reports whether the reaper is going to free more space in root's
// trash: an entry is there that is its to delete, now or once its pointer is settled,
// and it has not given the root up (afterTrashReapPass).
func trashStillEmptying(root string) bool {
	root = filepath.Clean(root)
	key := pathIdentityKey(root)
	trashReaper.mu.Lock()
	_, waiting := trashReaper.pending[key]
	givenUp := !waiting && trashReaper.retries[key] >= trashReapMaxRetries
	trashReaper.mu.Unlock()
	if givenUp {
		return false
	}
	trash := trashDirOf(root)
	entries, err := os.ReadDir(trash)
	return err == nil && slices.ContainsFunc(entries, func(e fs.DirEntry) bool {
		why := trashEntryDeletableError(root, filepath.Join(trash, e.Name()))
		return why == nil || errors.Is(why, errTrashEntryNotYet)
	})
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

// ─── admin records kept for a pointer ───────────────────────────────────────

// trashOrphanRecord is an admin record that stayed while a trash entry's
// pointer named it: the record of the worktree at Path, which is in the trash.
type trashOrphanRecord struct {
	Record string
	Path   string
	wt     resolvedWorktreePath
	// seq orders the records by when they were noted, so the file lists the
	// oldest first and a record past the bound drops the oldest.
	seq int64
}

// trashOrphanRecordLine is one record in worktree-trash-records.json.
type trashOrphanRecordLine struct {
	Record string `json:"record"`
	Path   string `json:"path"`
}

// trashOrphans is the records waiting for the reaper, by pathIdentityKey of
// the record. Kept in memory and on disk (worktree-trash-records.json,
// trashRecordsPath), read once per process on first use: a record is noted
// BEFORE the pointer that names it is unlinked, and once that pointer is gone
// and its entry deleted, nothing else says the record is one to reclaim, so a
// record still waiting when the desktop app stops (a session held its feature
// folder through every retry, its removal failed) is reclaimed after the next
// start (runTrashBootReap).
var trashOrphans = struct {
	mu      sync.Mutex
	loaded  bool
	seq     int64
	records map[string]trashOrphanRecord
}{records: map[string]trashOrphanRecord{}}

// trashRecordsPath is `<GetConfigDir()>/worktree-trash-records.json`. A test
// seam, as trashRootsPath is.
var trashRecordsPath = func() string {
	return filepath.Join(GetConfigDir(), trashRecordsFileName)
}

// loadTrashOrphansLocked reads the persisted records into memory, once per
// process. A record whose path the path policy does not accept is dropped. A
// missing or unreadable file is no records. The caller holds trashOrphans.mu.
func loadTrashOrphansLocked() {
	if trashOrphans.loaded {
		return
	}
	trashOrphans.loaded = true
	raw, err := os.ReadFile(trashRecordsPath())
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			logLocalOnly("[worktree-trash] could not read the admin records waiting for the reaper (%v)", err)
		}
		return
	}
	var listed []trashOrphanRecordLine
	if err := json.Unmarshal(raw, &listed); err != nil {
		logLocalOnly("[worktree-trash] could not read the admin records waiting for the reaper (%v)", err)
		return
	}
	for _, l := range listed {
		if !filepath.IsAbs(l.Record) || !filepath.IsAbs(l.Path) {
			continue
		}
		record, path := filepath.Clean(l.Record), filepath.Clean(l.Path)
		wt, ok := worktreePathOfRecord(path)
		if !ok {
			continue
		}
		key := pathIdentityKey(record)
		if _, seen := trashOrphans.records[key]; seen {
			continue
		}
		trashOrphans.seq++
		trashOrphans.records[key] = trashOrphanRecord{Record: record, Path: path, wt: wt, seq: trashOrphans.seq}
	}
}

// saveTrashOrphansLocked writes the records waiting, the oldest first, with
// writeLedgerFileAtomic. The caller holds trashOrphans.mu.
func saveTrashOrphansLocked() error {
	list := make([]trashOrphanRecord, 0, len(trashOrphans.records))
	for _, o := range trashOrphans.records {
		list = append(list, o)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].seq < list[j].seq })
	lines := make([]trashOrphanRecordLine, 0, len(list))
	for _, o := range list {
		lines = append(lines, trashOrphanRecordLine{Record: o.Record, Path: o.Path})
	}
	raw, err := json.Marshal(lines)
	if err != nil {
		return err
	}
	return writeLedgerFileAtomic(trashRecordsPath(), raw)
}

// trashOrphanRecordRoots is the root of every record waiting, once each.
func trashOrphanRecordRoots() []string {
	trashOrphans.mu.Lock()
	defer trashOrphans.mu.Unlock()
	loadTrashOrphansLocked()
	seen := map[string]bool{}
	var roots []string
	for _, o := range trashOrphans.records {
		if key := pathIdentityKey(o.wt.Root); !seen[key] {
			seen[key] = true
			roots = append(roots, o.wt.Root)
		}
	}
	sort.Strings(roots)
	return roots
}

// noteTrashOrphanRecord is called by a sweep that is about to unlink the
// pointer of entry, a trash entry that is the reaper's to delete, whose
// pointer names adminDir, whose back-pointer names oldAbs: BEFORE the unlink,
// so the record is on disk by the time nothing in the trash names it. When no
// folder stands at oldAbs, oldAbs is a worktree path the path policy accepts
// under the root it is in, and entry is a trash entry of that very path (its
// name's feature key and repository discriminator), the record waits for the
// reaper (reclaimTrashOrphanRecords), which is sent to that root. A record
// noted while the pointer still names it (the unlink then fails) waits until
// it does not: the reaper never removes a record a pointer names.
//
// Such a record was kept because a pointer could not be unlinked, while the
// removal still answered `removed` (step 11), so the server never asks about
// that path again: the record would stay until `git gc` prunes it, months
// later, holding the feature's branch, which git then refuses to check out in
// any other worktree or the root checkout, and to delete. When the list
// cannot be written, the record waits in memory only, and a restart before
// the reaper removes it forgets it (logged).
func noteTrashOrphanRecord(adminDir, oldAbs, entry string) {
	if _, err := os.Lstat(oldAbs); !errors.Is(err, fs.ErrNotExist) {
		return
	}
	wt, ok := worktreePathOfRecord(oldAbs)
	if !ok {
		return
	}
	prefix, ok := trashEntryPrefix(wt)
	if !ok || !strings.HasPrefix(trashEntryKey(entry), prefix) {
		return
	}
	trashOrphans.mu.Lock()
	loadTrashOrphansLocked()
	key := pathIdentityKey(adminDir)
	_, noted := trashOrphans.records[key]
	if !noted {
		trashOrphans.seq++
		trashOrphans.records[key] = trashOrphanRecord{Record: adminDir, Path: oldAbs, wt: wt, seq: trashOrphans.seq}
		if len(trashOrphans.records) > maxTrashOrphanRecords {
			oldestKey, oldest := "", trashOrphanRecord{}
			for k, o := range trashOrphans.records {
				if oldestKey == "" || o.seq < oldest.seq {
					oldestKey, oldest = k, o
				}
			}
			delete(trashOrphans.records, oldestKey)
			logLocalOnly("[worktree-trash] more than %d admin records wait for the reaper; the oldest, %s of %s, is no longer waited for",
				maxTrashOrphanRecords, oldest.Record, oldest.Path)
		}
		if err := saveTrashOrphansLocked(); err != nil {
			logLocalOnly("[worktree-trash] the admin record %s waits for the reaper in memory only: the list could not be written (%v)", adminDir, err)
		}
	}
	trashOrphans.mu.Unlock()
	// Only a record noted now sends the reaper. One already noted was sent
	// when it was noted (or by the boot reap): a sweep that notes it again is
	// a pass whose unlink keeps failing, and sending the reaper back from
	// inside that pass would run it again at once and for ever, past the
	// retry delay and limit afterTrashReapPass keeps.
	if !noted {
		enqueueTrashReap(wt.Root)
	}
}

// worktreePathOfRecord resolves the worktree path a record names,
// `<root>/aixwt/<feature>/<repo>`, through the path policy under the root it
// is in. False for any other path: a record of the person's own worktree is
// never one of ours.
func worktreePathOfRecord(path string) (resolvedWorktreePath, bool) {
	aixwt := filepath.Dir(filepath.Dir(path))
	if pathIdentityKey(filepath.Base(aixwt)) != pathIdentityKey(worktreeRootSegment) {
		return resolvedWorktreePath{}, false
	}
	root := filepath.Dir(aixwt)
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return resolvedWorktreePath{}, false
	}
	wt, err := resolveWorktreePath(root, rel)
	if err != nil {
		return resolvedWorktreePath{}, false
	}
	return wt, true
}

// reclaimTrashOrphanRecords removes every noted record that is still the
// record of a worktree in the trash, by path, and returns how many it removed
// and how many still wait. Each one under the fence of its feature folder
// (fenceFeatureFolder), so no creation, session or removal is working there,
// and only while its back-pointer still names its path, no folder stands at
// that path again (adminRecordNotOursError), and no pointer in the trash still
// names it. A record that is gone, or another worktree's now, is forgotten.
// What a removal does after the record goes follows: the dependency markers,
// and the feature folder when it is empty. NOT `git worktree prune`.
func reclaimTrashOrphanRecords() (removed, left int) {
	trashOrphans.mu.Lock()
	loadTrashOrphansLocked()
	todo := make([]trashOrphanRecord, 0, len(trashOrphans.records))
	for _, o := range trashOrphans.records {
		todo = append(todo, o)
	}
	trashOrphans.mu.Unlock()
	sort.Slice(todo, func(i, j int) bool { return todo[i].seq < todo[j].seq })
	forgotten := 0
	for _, o := range todo {
		done, removedOne := reclaimTrashOrphanRecord(o)
		if removedOne {
			removed++
		}
		if !done {
			left++
			continue
		}
		trashOrphans.mu.Lock()
		if cur, ok := trashOrphans.records[pathIdentityKey(o.Record)]; ok && cur.seq == o.seq {
			delete(trashOrphans.records, pathIdentityKey(o.Record))
			forgotten++
		}
		trashOrphans.mu.Unlock()
	}
	if forgotten > 0 {
		trashOrphans.mu.Lock()
		if err := saveTrashOrphansLocked(); err != nil {
			logLocalOnly("[worktree-trash] could not update the admin records waiting for the reaper (%v)", err)
		}
		trashOrphans.mu.Unlock()
	}
	return removed, left
}

// reclaimTrashOrphanRecord is reclaimTrashOrphanRecords for one record: done
// is false while it must wait.
func reclaimTrashOrphanRecord(o trashOrphanRecord) (done, removed bool) {
	release, _, fenced := fenceFeatureFolder(filepath.Dir(o.Path))
	if !fenced {
		return false, false
	}
	defer release()
	if _, err := os.Lstat(o.Record); errors.Is(err, fs.ErrNotExist) {
		return true, false
	}
	if why := adminRecordNotOursError(o.Record, o.Path); why != nil {
		logLocalOnly("[worktree-trash] the admin record %s is not removed: %v", o.Record, why)
		return true, false
	}
	if trashPointerNamesRecord(o.wt.Root, o.Record) {
		return false, false
	}
	if err := removeRecordAndInner(o.Record, o.Path); err != nil {
		logLocalOnly("[worktree-trash] could not remove the admin record %s: %v", o.Record, err)
		return false, false
	}
	_ = removeMarkersUnder(o.Path)
	pruneEmptyFeatureDir(o.wt)
	logLocalOnly("[worktree-trash] removed the admin record %s of %s, kept while a git pointer in the trash named it", o.Record, o.Path)
	return true, true
}

// trashPointerNamesRecord reports whether a pointer in root's trash still
// names record, or whether that cannot be told (the trash cannot be listed).
// Nothing is followed: a trash or entry that is a link holds no entry of ours.
func trashPointerNamesRecord(root, record string) bool {
	trash := trashDirOf(root)
	if _, err := os.Lstat(trash); errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if realDirectoryError(filepath.Dir(trash)) != nil || realDirectoryError(trash) != nil {
		return false
	}
	entries, err := os.ReadDir(trash)
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	for _, e := range entries {
		if !isTrashEntryName(e.Name()) {
			continue
		}
		entry := filepath.Join(trash, e.Name())
		info, lerr := os.Lstat(entry)
		if lerr != nil || isWorktreeLink(info, entry) || !info.IsDir() {
			continue
		}
		if named, ok := entryPointerRecord(entry); ok && sameFolder(named, record) {
			return true
		}
	}
	return false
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
// a removal the app crashed in the middle of is finished here. It is also sent
// to the root of every admin record still waiting to be reclaimed
// (worktree-trash-records.json), whose trash may already be gone: every pass
// reclaims what it can of those records, whatever root it reaps.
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
	kicked := map[string]bool{}
	for _, root := range keep {
		kicked[pathIdentityKey(root)] = true
		enqueueTrashReap(root)
	}
	for _, root := range trashOrphanRecordRoots() {
		if !kicked[pathIdentityKey(root)] {
			kicked[pathIdentityKey(root)] = true
			enqueueTrashReap(root)
		}
	}
}
