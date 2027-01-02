// File: worktree_discard.go
// -----------------------------------------------------------------------------
// The owner's way out of a folder that a removal keeps
// (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md §9.2.5, §9.2.6): a review of
// what is in it, and the two discards a person confirms.
//
// `reportOnly` answers what is in the folder now and changes nothing. Its digest
// covers HEAD, git's whole status and the work behind that status (workMark),
// never the short sample on the row, which can be a week old.
//
// `discardUncommitted` is bound to that review by its digest alone, however often
// the folder was reviewed since, and also after a restart of the app. The folder
// is read again before anything happens, again right before the rename, and
// compared once more where the rename put it (reviewedDiscard). Any difference
// keeps it and answers a fresh review. The discard gives up uncommitted files and
// a stopped operation, and nothing else: commits are kept on their branch or
// saved on a local one. Work in a submodule keeps the folder, and so does a commit
// that only a repository of its own in the folder holds.
//
// `discardUnregistered` removes a folder git does not know as a worktree, whose
// contents no check has read. It acts on three of the six codes a failed
// registration has (registrationCodeDiscardable), whatever the server sent: the
// other three mean a repository of its own, or another repository's worktree,
// whose commits may exist nowhere else.
//
// `git worktree repair` is never run: it would rewrite the very pointers these
// answers are about.
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"
)

// Kept codes, as shared-constants WORKTREE_KEPT_CODES has them: which
// registration check failed (wtAdminDir), and a review that no longer holds.
const (
	keptCodeNoGitPointer                 = "no_git_pointer"
	keptCodeGitIsDirectory               = "git_is_directory"
	keptCodePointerOutsideMainRepository = "pointer_outside_main_repository"
	keptCodeOtherRepository              = "other_repository"
	keptCodeBackPointerMismatch          = "back_pointer_mismatch"
	keptCodeNotListed                    = "not_listed"
	keptCodeChangedSinceReview           = "changed_since_review"
)

// The checksPassed entry each discard ends with.
const (
	checkUncommittedDiscarded  = "uncommitted_discarded_on_request"
	checkUnregisteredDiscarded = "unregistered_discarded_on_request"
)

// Fixed bounds of a report. The server drops a longer sample entry and reads
// its length as JavaScript does, in UTF-16 units.
const (
	maxReportSample       = 200
	maxReportSampleLength = 512
)

// registrationCodeDiscardable reports whether a folder that failed this check
// may be discarded unread: shared-constants
// WORKTREE_UNREGISTERED_DISCARDABLE_KEPT_CODES, enforced here.
func registrationCodeDiscardable(code string) bool {
	switch code {
	case keptCodeNoGitPointer, keptCodeBackPointerMismatch, keptCodeNotListed:
		return true
	}
	return false
}

// ─── the request ────────────────────────────────────────────────────────────

// expectedHead is `expectHead`. Go reads an absent key and `null` alike, and
// here they differ: null says the review could not read HEAD.
type expectedHead struct {
	present bool
	head    string
}

func (h *expectedHead) UnmarshalJSON(raw []byte) error {
	h.present, h.head = true, ""
	return json.Unmarshal(raw, &h.head)
}

func (h expectedHead) MarshalJSON() ([]byte, error) {
	if h.head == "" {
		return []byte("null"), nil
	}
	return json.Marshal(h.head)
}

var reviewDigestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// discardsUncommitted and discardsUnregistered are whether req asks for that
// discard. A request that also asks for the work to be saved is a request to
// save.
func (req worktreeRemoveRequest) discardsUncommitted() bool {
	return req.DiscardUncommitted && !req.SnapshotUncommitted
}

func (req worktreeRemoveRequest) discardsUnregistered() bool {
	return req.DiscardUnregistered && !req.SnapshotUncommitted
}

// reviewBindingMissingError refuses a discard that does not say which review it
// belongs to.
func (req worktreeRemoveRequest) reviewBindingMissingError() error {
	if !req.discardsUncommitted() {
		return nil
	}
	if !reviewDigestPattern.MatchString(req.ExpectDigest) {
		return policyRefusal(ruleDiscardReviewMissing, "the discard carries no digest of a review, so nothing was removed")
	}
	if !req.ExpectHead.present {
		return policyRefusal(ruleDiscardReviewMissing, "the discard does not say which HEAD its review saw, so nothing was removed")
	}
	return nil
}

// ─── the review ─────────────────────────────────────────────────────────────

// worktreeRemoveReport is the `report` of a review, and of a discard whose
// folder changed since its review.
type worktreeRemoveReport struct {
	// Head is null when it cannot be read, and always sent: the confirm sends
	// it back as expectHead.
	Head *string `json:"head"`
	// DirtyCount is the entries of git's status (a rename is one), DirtySample
	// the first maxReportSample of them. Both are absent when the status failed.
	DirtyCount  *int     `json:"dirtyCount,omitempty"`
	DirtySample []string `json:"dirtySample,omitempty"`
	// UnpushedCount is how many commits of HEAD no remote-tracking branch holds,
	// absent when that cannot be read.
	UnpushedCount *int   `json:"unpushedCount,omitempty"`
	Digest        string `json:"digest,omitempty"`
	StatusError   string `json:"statusError,omitempty"`
	// OperationMarker is the marker of a git operation stopped part-way
	// (worktreeOperationMarkers). Autostash is true when that operation set
	// uncommitted edits aside, which no status shows.
	OperationMarker string `json:"operationMarker,omitempty"`
	Autostash       bool   `json:"autostash,omitempty"`
	// KeptReason and KeptCode are what a removal would keep the folder for now. What a
	// discard keeps it for too, `nested_repository` and `submodule_work`, goes first.
	// Only these, and a null head, for a folder that is no registered worktree:
	// nothing in it was read.
	KeptReason string `json:"keptReason,omitempty"`
	KeptCode   string `json:"keptCode,omitempty"`
	// notes are what the answer's detail says beside it: an edit that git was told to
	// hide, and the worktrees inside the folder.
	notes []string
	// links are those that git lists files behind (linksIn).
	links []string
}

// worktreeReview is what a review of a worktree covers.
type worktreeReview struct {
	head      string // "" when it cannot be read
	status    string // `git status -z`, byte for byte (worktreeStatusZ)
	statusErr error
	foreign   []string // the folders in it that are another repository's
	aside     setAside
	mark      string       // workMark
	hidden    []hiddenEdit // what the status leaves out
	// declared are the ignored files that count as work (declaredIn), which no status
	// shows either. declaredErr is why they are not known.
	declared    []string
	declaredErr error
	inner       []innerReview
}

// readWorktreeReview reads the worktree at path, and those inside it. An error is a read
// that ran out of time, and nothing else.
func readWorktreeReview(ctx context.Context, path string, declared declaredLook) (worktreeReview, error) {
	r, err := readOneReview(ctx, path, declared)
	if err == nil {
		err = r.readInner(ctx, path, declared)
	}
	return r, err
}

// readOneReview is readWorktreeReview without the worktrees inside it.
func readOneReview(ctx context.Context, path string, declared declaredLook) (worktreeReview, error) {
	var r worktreeReview
	head, err := wtGitRead(ctx, path, "rev-parse", "--verify", "-q", "HEAD")
	if err == nil {
		r.head = head
	} else if wtGitTimedOut(err) {
		return r, err
	}
	r.status, r.foreign, r.statusErr = worktreeStatusZ(ctx, path)
	if gitDir, _, ok := resolveGitDirs(path); ok && r.statusErr == nil {
		r.hidden, _, r.statusErr = lookBehindStatus(ctx, worktreePathAt(path), path, gitDir)
	}
	if err = wtTimeoutOnly(r.statusErr); err != nil {
		return r, err
	}
	if declared != nil && r.statusErr == nil {
		r.declared, r.declaredErr = declared(ctx, path)
		if err = wtTimeoutOnly(r.declaredErr); err != nil {
			return r, err
		}
	}
	r.mark, r.aside, err = workMark(ctx, path, r.contentPaths())
	return r, err
}

// digest is the review's identity on the wire. The server only hands it back.
func (r worktreeReview) digest() string {
	status := r.status
	if r.statusErr != nil {
		status = "status_unreadable\n"
	}
	all := r.head + "\n" + status + "\n" + r.mark
	for _, e := range r.hidden {
		all += "\nhidden\x00" + e.path
	}
	for _, rel := range r.declared {
		all += "\ndeclared\x00" + rel
	}
	if r.declaredErr != nil {
		all += "\ndeclared_unreadable"
	}
	for _, in := range r.inner {
		all += "\nworktree\x00" + filepath.ToSlash(in.rel) + "\x00" + in.digest()
	}
	sum := sha256.Sum256([]byte(all))
	return hex.EncodeToString(sum[:])
}

// entries is the status' entries, without the old path of a rename or a copy, and what
// it leaves out. The ignored files go first: a long list is cut, and nobody expects them.
func (r worktreeReview) entries() []string {
	return linesOf(r.statusEntries())
}

func (r worktreeReview) statusEntries() []statusEntry {
	if r.statusErr != nil {
		return nil
	}
	var entries []statusEntry
	for _, rel := range r.declared {
		entries = append(entries, statusEntry{line: ignoredEntry + rel, path: rel})
	}
	entries = append(entries, splitStatusZ(r.status)...)
	for _, e := range r.hidden {
		entries = append(entries, statusEntry{line: e.line(), path: e.path})
	}
	return entries
}

// shown is entries for a person, of the worktree at root: a link in place of the files
// behind it, and the links. The digest and the mark go by entries, so that they say the
// same as before of a folder that did not change.
func (r worktreeReview) shown(root string) (entries []string, links *linksIn) {
	links = newLinksIn(root)
	return linesOf(links.foldEntries(r.statusEntries())), links
}

// contentPaths is where the review's mark looks: each listed path relative to the
// worktree, a folder git lists whole (a repository of its own inside the worktree)
// ending in a slash. Without a status it is everything.
func (r worktreeReview) contentPaths() []string {
	if r.statusErr != nil {
		return []string{"./"}
	}
	var paths []string
	for _, e := range r.entries() {
		if len(e) > 3 {
			paths = append(paths, e[3:])
		}
	}
	return paths
}

// workMark is a hash of the work in the worktree at root that git's status reads
// the same when it changes: what a stopped operation set aside, the staged version
// of every file, and each listed file, however many there are (markFiles). It also
// returns what was set aside. A lock that somebody put on the worktree is in it too,
// when there is one. After a move gitDir is the worktree's `--git-dir`.
// An error is a read that ran out of time.
func workMark(ctx context.Context, root string, listed []string, gitDir ...string) (mark string, aside setAside, err error) {
	if aside, err = wtSetAside(ctx, root, gitDir...); err != nil {
		return "", aside, err
	}
	staged, err := wtGitReadRaw(ctx, root, append(gitDir, "ls-files", "--stage", "-z")...)
	if err != nil {
		if wtGitTimedOut(err) {
			return "", aside, err
		}
		staged = "unreadable"
	}
	h := sha256.New()
	fmt.Fprintf(h, "%v\x00%d\x00%s", aside, len(staged), staged)
	record, _, _ := resolveGitDirs(root)
	if len(gitDir) > 0 {
		record = strings.TrimPrefix(gitDir[0], "--git-dir=")
	}
	if reason, locked := ownerLock(record); locked {
		fmt.Fprintf(h, "\x00locked\x00%s", reason)
	}
	if err := markFiles(ctx, h, root, listed); err != nil {
		return "", aside, err
	}
	return hex.EncodeToString(h.Sum(nil)), aside, nil
}

// maxMarkedFiles and maxMarkedBytes bound how many of the listed files a mark
// reads. Without a status the list is the whole worktree, with every dependency
// installed in it, and a discard reads it three times.
var maxMarkedFiles, maxMarkedBytes = 5000, int64(256 << 20)

// markFiles writes the mode, the size and the contents of each file at listed,
// under root, to h. A file past the bounds, or one that cannot be read, is told by
// its times instead: a tool that replaces a file and puts its modification time
// back does not put back when it last changed (fileChangeStamp). An error is
// ctx's: it ended before every file was read.
func markFiles(ctx context.Context, h io.Writer, root string, listed []string) error {
	files, bytes := maxMarkedFiles, maxMarkedBytes
	contents := &contentReader{root: root}
	defer contents.close()
	add := func(path string, info fs.FileInfo) {
		rel, _ := filepath.Rel(root, path)
		if info == nil {
			fmt.Fprintf(h, "%s\x00gone\x00", rel)
			return
		}
		is := ""
		if info.Mode().IsRegular() && files > 0 && info.Size() <= bytes {
			files, bytes = files-1, bytes-info.Size()
			is = contents.sum(rel)
		}
		if is == "" {
			is = fmt.Sprintf("%d %s", info.ModTime().UnixNano(), fileChangeStamp(path))
		}
		fmt.Fprintf(h, "%s\x00%v %d %s\x00", rel, info.Mode(), info.Size(), is)
	}
	for _, p := range listed {
		if err := ctx.Err(); err != nil {
			return err
		}
		path := filepath.Join(root, filepath.FromSlash(p))
		info, err := os.Lstat(path)
		if err != nil {
			add(path, nil)
			continue
		}
		if !info.IsDir() || isWorktreeLink(info, path) {
			add(path, info)
			continue
		}
		if git, gerr := os.Lstat(filepath.Join(path, ".git")); gerr == nil && git.Mode().IsRegular() {
			// Its commits are not in this folder, and one made in it leaves the
			// status that lists it the same.
			gitDir, commonDir, _ := resolveGitDirs(path)
			sha, _ := readGitHead(gitDir, commonDir)
			fmt.Fprintf(h, "%s\x00%s\x00", p, sha)
		}
		err = filepath.WalkDir(path, func(path string, d fs.DirEntry, err error) error {
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			if err != nil {
				add(path, nil)
				return nil
			}
			info, err := os.Lstat(path)
			switch {
			case err != nil:
				add(path, nil)
			case isWorktreeLink(info, path):
				add(path, info)
				if d.IsDir() {
					return filepath.SkipDir
				}
			case !info.IsDir():
				add(path, info)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// contentReader reads files below root, each reached through no link. Files come folder by
// folder, so it keeps the folder of the last one open.
type contentReader struct {
	root   string
	rel    string // of folder
	folder *strictDir
}

func (r *contentReader) close() {
	r.folder.Close()
	r.folder = nil
}

// sum is the sha256 of the file at rel, "" when it cannot be read, or grows meanwhile.
func (r *contentReader) sum(rel string) string {
	if at := filepath.Dir(rel); r.folder == nil || at != r.rel {
		r.close()
		folder, err := openStrictBelow(r.root, at)
		if err != nil {
			return ""
		}
		r.rel, r.folder = at, folder
	}
	f, info, err := r.folder.openRegular(filepath.Base(rel))
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if n, err := io.Copy(h, io.LimitReader(f, info.Size()+1)); err != nil || n > info.Size() {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// reportWorktreeOnly answers a review (`reportOnly`): it changes nothing, and
// takes no fence, so the folder may be in use. mainErr is why git cannot read the main
// repository.
func reportWorktreeOnly(ctx context.Context, mainRepo string, mainErr error, wt resolvedWorktreePath,
	req worktreeRemoveRequest, res worktreeRemoveResult) worktreeRemoveResult {
	adminDir, err := "", mainErr
	if err == nil {
		adminDir, err = wtAdminDir(ctx, mainRepo, wt.Abs)
	}
	if wtGitTimedOut(err) {
		res.setBusy(worktreeBusyStatusTimeout, 0, err.Error())
		return res
	}
	if err != nil {
		res.Detail = err.Error()
		res.Report = &worktreeRemoveReport{KeptReason: keptReasonNotRegistered, KeptCode: wtRegistrationCodeOf(err)}
		return res
	}
	res.AdminDir = adminDir
	res.ChecksPassed = append(res.ChecksPassed, "registered_admin_dir")
	report, err := reportWorktree(ctx, wt, adminDir, submodulePinSource{MainRepo: mainRepo, Remote: req.Remote, DefaultBranch: req.DefaultBranch},
		req.declaredIn(mainRepo, wt))
	if err != nil {
		res.setBusy(worktreeBusyStatusTimeout, 0, err.Error())
		return res
	}
	res.Report, res.Detail = report, unfinishedForReview(ctx, mainRepo, wt, report)
	for _, note := range report.notes {
		res.addDetail(note)
	}
	if reason, locked := ownerLock(adminDir); locked && !strings.Contains(res.Detail, lockedBy(reason)) {
		res.addDetail("somebody locked this folder with " + lockedBy(reason) + "; a discard removes it all the same")
	}
	return res
}

// reportWorktree reads what is in the registered worktree wt now. pins needs no
// Head. An error is a read that ran out of time.
func reportWorktree(ctx context.Context, wt resolvedWorktreePath, adminDir string, pins submodulePinSource, declared declaredLook) (*worktreeRemoveReport, error) {
	review, err := readWorktreeReview(ctx, wt.Abs, declared)
	if err != nil {
		return nil, err
	}
	report := &worktreeRemoveReport{Digest: review.digest(), Autostash: len(review.aside.edits) > 0}
	if review.head != "" {
		report.Head = &review.head
		out, cerr := wtGitRead(ctx, wt.Abs, "rev-list", "--count", review.head, "--not", "--remotes")
		if wtGitTimedOut(cerr) {
			return nil, cerr
		}
		var n int
		if _, serr := fmt.Sscanf(out, "%d", &n); cerr == nil && serr == nil {
			report.UnpushedCount = &n
		}
	}
	// keep records the first reason found: those that a discard does not get past
	// either, then the others in the order a removal looks.
	keep := func(reason, code string) {
		if report.KeptReason == "" {
			report.KeptReason, report.KeptCode = reason, code
		}
	}
	nested, err := wtNestedWork(ctx, wt.Abs, adminDir, review.foreign...)
	if wtGitTimedOut(err) {
		return nil, err
	}
	if err != nil {
		keep(keptReasonStateUnreadable, "")
	}
	if nested != "" {
		keep(keptReasonUncommittedWork, keptCodeNestedRepository)
	}
	pins.Head = review.head
	if work := wtSubmoduleWork(ctx, wt.Abs, adminDir, pins, true); work != nil {
		if work.TimedOut {
			return nil, fmt.Errorf("%s: %w", work.Detail, context.DeadlineExceeded)
		}
		keep(work.KeptReason, keptCodeSubmoduleWork)
	}
	var linkNotes []string
	if review.statusErr != nil {
		report.StatusError = boundedUTF16(review.statusErr.Error(), maxReportSampleLength)
		keep(keptReasonStateUnreadable, "")
	} else {
		entries, links := review.shown(wt.Abs)
		n := len(entries)
		report.DirtyCount, report.links = &n, links.links
		linkNotes = links.notes()
		for _, e := range entries[:min(n, maxReportSample)] {
			report.DirtySample = append(report.DirtySample, boundedUTF16(e, maxReportSampleLength))
		}
	}
	marker, _, err := wtOperationMarker(ctx, wt.Abs)
	if wtGitTimedOut(err) {
		return nil, err
	}
	if err != nil || marker != "" {
		keep(keptReasonUncommittedWork, keptCodeOperationInProgress)
	}
	report.OperationMarker = marker
	unmerged, err := wtUnmergedPaths(ctx, wt.Abs)
	if wtGitTimedOut(err) {
		return nil, err
	}
	if err != nil || unmerged {
		keep(keptReasonUncommittedWork, keptCodeOperationInProgress)
	}
	if len(review.inner) > 0 {
		if err := report.addInner(ctx, wt, adminDir, pins, review.inner, keep); err != nil {
			return nil, err
		}
	}
	if note := hiddenEditsNote(review.hidden); note != "" {
		report.notes = append(report.notes, note)
	}
	report.notes = append(report.notes, linkNotes...)
	if _, locked := ownerLock(adminDir); locked {
		keep(keptReasonUncommittedWork, keptCodeWorktreeLocked)
	}
	if refused := (*snapshotRefusedError)(nil); errors.As(review.declaredErr, &refused) {
		keep(keptReasonUncommittedWork, refused.code)
		report.notes = append(report.notes, "whether a file such as .env, which git ignores, was changed is not known: "+refused.detail)
	}
	if report.DirtyCount != nil && *report.DirtyCount > 0 {
		keep(keptReasonUncommittedWork, "")
	}
	return report, nil
}

// setAside is the work that only the worktree's own git directory names. Neither
// its HEAD nor its status shows it.
type setAside struct {
	// edits is the autostash of a rebase or a merge: uncommitted edits.
	edits []string
	// commits are where a stopped git operation began, what it brings in or has
	// still to apply, and what the refs of this worktree alone name. A commit that
	// only ORIG_HEAD or HEAD's log names is not among them: the person moved away
	// from it.
	commits []string
}

// unreadableCommit stands for a commit, or edits, whose name cannot be read.
const unreadableCommit = "unreadable"

// setAsideLimit is far more than any file it is read from holds.
const setAsideLimit = 16 << 20

// The files it is read from, and a step that names a commit, such as
// `pick 1a2b3c4 subject` or `fixup -C 1a2b3c4`.
var (
	setAsideEditFiles   = []string{"rebase-merge/autostash", "rebase-apply/autostash", "MERGE_AUTOSTASH"}
	setAsideCommitFiles = []string{"rebase-merge/orig-head", "rebase-apply/orig-head", "BISECT_START",
		"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "REBASE_HEAD"}
	setAsideStepFiles   = []string{"sequencer/todo", "rebase-merge/git-rebase-todo"}
	setAsideStepPattern = regexp.MustCompile(`(?m)^[a-z]+ (?:-[cC] )?([0-9a-f]{4,64})\b`)
	// What a repository that keeps its refs in reftable has there, and not in files.
	setAsideTableRefs = []string{"MERGE_AUTOSTASH", "CHERRY_PICK_HEAD", "REVERT_HEAD", "REBASE_HEAD",
		"refs/worktree", "refs/bisect", "refs/rewritten"}
)

// wtSetAside reads it for the worktree at path. An error is a read that ran out of
// time.
func wtSetAside(ctx context.Context, path string, gitDir ...string) (setAside, error) {
	dir, err := wtGitRead(ctx, path, append(gitDir, "rev-parse", "--absolute-git-dir")...)
	if err != nil {
		return setAside{}, wtTimeoutOnly(err)
	}
	return readSetAside(ctx, dir)
}

// readSetAside reads it from gitDir, the worktree's own git directory, which need
// not be one that git can still use: git is asked only about refs in reftable. A link in
// there is not followed, and reads as a commit that cannot be read.
func readSetAside(ctx context.Context, gitDir string) (aside setAside, err error) {
	record, err := openAdminRecord(gitDir)
	if errors.Is(err, fs.ErrNotExist) {
		return setAside{}, nil
	}
	if err != nil {
		return setAside{commits: []string{unreadableCommit}}, nil
	}
	defer record.Close()
	// textIn is what the file holds, and false when there is no file.
	textIn := func(folder *strictDir, name string) (string, bool) {
		raw, err := folder.readFileBelow(name, setAsideLimit)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return unreadableCommit, true
		}
		return strings.TrimSpace(string(raw)), err == nil
	}
	text := func(name string) (string, bool) { return textIn(record, name) }
	for _, name := range setAsideEditFiles {
		if edits, ok := text(name); ok {
			aside.edits = append(aside.edits, edits)
		}
	}
	for _, name := range setAsideCommitFiles {
		held, ok := text(name)
		if !ok || name == "BISECT_START" && held != unreadableCommit && !gitShaPattern.MatchString(held) {
			continue // no such file, or the name of the branch the bisect began on
		}
		for _, commit := range strings.Split(held, "\n") {
			if !gitShaPattern.MatchString(commit) {
				commit = unreadableCommit
			}
			aside.commits = append(aside.commits, commit)
		}
	}
	for _, name := range setAsideStepFiles {
		steps, _ := text(name)
		if steps == unreadableCommit {
			aside.commits = append(aside.commits, unreadableCommit)
		}
		for _, step := range setAsideStepPattern.FindAllStringSubmatch(steps, -1) {
			aside.commits = append(aside.commits, step[1])
		}
	}
	var refsIn func(folder *strictDir, name string, depth int) error
	refsIn = func(folder *strictDir, name string, depth int) error {
		if depth > maxLookDepth {
			return fmt.Errorf("%s has folders more than %d deep", folder.path, maxLookDepth)
		}
		refs, err := folder.dir(name)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		defer refs.Close()
		entries, err := refs.list()
		for _, e := range entries {
			if err = ctx.Err(); err != nil {
				return err
			}
			if e.kind == strictFolder {
				if err = refsIn(refs, e.name, depth+1); err != nil {
					return err
				}
				continue
			}
			// Anything else is a lock, or a ref that names another ref.
			if commit, _ := textIn(refs, e.name); commit == unreadableCommit || gitShaPattern.MatchString(commit) {
				aside.commits = append(aside.commits, commit)
			}
		}
		return err
	}
	if err := refsIn(record, "refs", 1); wtGitTimedOut(err) {
		return setAside{}, err
	} else if err != nil {
		aside.commits = append(aside.commits, unreadableCommit)
	}
	refs, err := refTableRefs(ctx, gitDir, setAsideTableRefs...)
	if wtGitTimedOut(err) {
		return setAside{}, err
	}
	if err != nil {
		aside.commits = append(aside.commits, unreadableCommit)
	}
	for _, ref := range refs {
		switch ref.name {
		case "HEAD":
		case "MERGE_AUTOSTASH":
			aside.edits = append(aside.edits, ref.commit)
		default:
			aside.commits = append(aside.commits, ref.commit)
		}
	}
	return aside, nil
}

// tableRef is a ref that refTableRefs found. target is the ref it stands for, which
// is HEAD's branch, and "" for one that names its commit itself.
type tableRef struct{ name, commit, target string }

// refTableRefs is HEAD and those of names, each a ref or a folder of refs, that the
// worktree whose git directory is gitDir has in reftable, where no file names them.
// A branch without a commit is left out. The list is empty for a repository that
// keeps its refs as files: git is not asked about one.
func refTableRefs(ctx context.Context, gitDir string, names ...string) (refs []tableRef, err error) {
	if !hasRefTables(gitDir) {
		return nil, nil
	}
	out, err := wtGitRead(ctx, gitDir, append([]string{"--git-dir=" + gitDir, "for-each-ref",
		"--include-root-refs", "--format=%(refname) %(objectname) %(symref)", "HEAD"}, names...)...)
	if err != nil {
		return nil, err
	}
	for _, line := range nonEmptyLines(out) {
		ref := append(strings.Fields(line), "", "")
		refs = append(refs, tableRef{name: ref[0], commit: ref[1], target: ref[2]})
	}
	if !slices.ContainsFunc(refs, func(ref tableRef) bool { return ref.name == "HEAD" }) {
		// Its branch has no commit, or git lists nothing from tables it cannot read.
		if _, err := wtGitRead(ctx, gitDir, "--git-dir="+gitDir, "symbolic-ref", "HEAD"); err != nil {
			return nil, err
		}
	}
	return refs, nil
}

// boundedUTF16 is the start of s, at most n UTF-16 units.
func boundedUTF16(s string, n int) string {
	units := 0
	for i, r := range s {
		if units += utf16.RuneLen(r); units > n {
			return s[:i]
		}
	}
	return s
}

// ─── the discard of uncommitted files ───────────────────────────────────────

// reviewedDiscard binds an owner's Discard to the review it confirms.
type reviewedDiscard struct {
	digest, head string
	pins         submodulePinSource
	// declared is the review's look for ignored files. After the rename nothing looks for
	// more of them: one that was still the root's copy until then goes with the folder.
	declared declaredLook
	// seen is the last review read at the worktree's own path, and before the
	// status the check after the rename compares with: the same command, run there.
	seen      worktreeReview
	before    string
	beforeErr error
}

// bind reads the worktree and says what differs from the review, "" when it
// still holds. An error is a read that ran out of time, or, for a review that
// could not read HEAD where HEAD can be read now, the refusal.
func (d *reviewedDiscard) bind(ctx context.Context, path string) (why string, err error) {
	if why, err = d.difference(ctx, path); err != nil {
		return "", err
	}
	if d.head == "" && d.seen.head != "" {
		return "", policyRefusal(ruleDiscardReviewStale, fmt.Sprintf(
			"the review could not read the HEAD of %s, and it is now %s, so nothing was removed", path, d.seen.head))
	}
	return why, nil
}

func (d *reviewedDiscard) difference(ctx context.Context, path string) (why string, err error) {
	if d.seen, err = readWorktreeReview(ctx, path, d.declared); err != nil {
		return "", err
	}
	if d.seen.head != d.head {
		return fmt.Sprintf("HEAD was %s and is %s", orUnreadable(d.head), orUnreadable(d.seen.head)), nil
	}
	if d.seen.digest() != d.digest {
		return "its uncommitted work is not what the review saw", nil
	}
	return "", nil
}

func orUnreadable(head string) string {
	if head == "" {
		return "unreadable"
	}
	return head
}

// holdsNow is the last look at the worktree's own path, right before the rename.
// before is read first, so a write between the two reads shows in one of them.
func (d *reviewedDiscard) holdsNow(ctx context.Context, wt resolvedWorktreePath, adminDir string) (why string, err error) {
	d.before, d.beforeErr = trashEntryStatus(ctx, wt.Abs, trashEntryStatusArgs(adminDir, wt.Abs)...)
	if wtGitTimedOut(d.beforeErr) {
		return "", d.beforeErr
	}
	return d.difference(ctx, wt.Abs)
}

// unchangedInTrash is the check after the rename: wt, now at entry, still has
// the review's HEAD, and git shows in it what it showed right before. why is ""
// then, and moved the submodules found (trashEntryChanged). changed is false for
// a check that could not run, which proves nothing either way.
//
// The status is compared with the one from before the rename, not by the digest:
// a status here must leave the submodules out (trashEntryStatusArgs), which the
// review's does not. The work behind it is compared by its mark.
func (d *reviewedDiscard) unchangedInTrash(ctx context.Context, wt resolvedWorktreePath, adminDir, entry string) (why string, changed bool, moved []trashMovedSubmodule) {
	head, err := wtGitRead(ctx, entry, "--git-dir="+adminDir, "rev-parse", "--verify", "-q", "HEAD")
	if wtGitTimedOut(err) {
		return fmt.Sprintf("%s was not removed: its HEAD could not be read after the move into the trash: %v", wt.Abs, err), false, nil
	}
	if err != nil {
		head = ""
	}
	if head != d.head {
		return fmt.Sprintf("%s was not removed: HEAD was %s and is %s", wt.Abs, orUnreadable(d.head), orUnreadable(head)), true, nil
	}
	compare := func(ctx context.Context, dir string, args ...string) (string, error) {
		out, serr := trashEntryStatus(ctx, dir, args...)
		if wtGitTimedOut(serr) {
			return "", serr
		}
		if (serr != nil) != (d.beforeErr != nil) || serr == nil && out != d.before {
			changed = true
			return "", errors.New("what git shows in it is not what it showed before the move")
		}
		return "", nil
	}
	why, _, moved = trashEntryChanged(ctx, compare, wt.Abs, adminDir, entry)
	if why != "" {
		return why, changed, moved
	}
	mark, _, err := workMark(ctx, entry, d.seen.contentPaths(), "--git-dir="+adminDir)
	if err != nil {
		return fmt.Sprintf("%s was not removed: its files could not be read again after the move into the trash: %v", wt.Abs, err), false, nil
	}
	if mark != d.seen.mark {
		return fmt.Sprintf("%s was not removed: its uncommitted work changed during its move into the trash", wt.Abs), true, nil
	}
	// A commit in a repository over files that did not change shows in none of these.
	nested, err := wtNestedWork(ctx, entry, adminDir, d.seen.foreign...)
	if err != nil {
		return fmt.Sprintf("%s was not removed: %v", wt.Abs, err), false, nil
	}
	if nested != "" {
		return fmt.Sprintf("%s was not removed: %s", wt.Abs, nested), true, nil
	}
	return "", false, moved
}

// keepChanged turns res into the answer for a folder that is not what the review
// saw: the reason it is kept for anyway, and a fresh review.
func (d *reviewedDiscard) keepChanged(ctx context.Context, wt resolvedWorktreePath, adminDir, why string, res worktreeRemoveResult) worktreeRemoveResult {
	report, err := reportWorktree(ctx, wt, adminDir, d.pins, d.declared)
	if err != nil {
		res.setBusy(worktreeBusyStatusTimeout, 0, err.Error())
		return res
	}
	res.Busy, res.BusyReason, res.BusyObservedAgeMs = false, "", 0
	res.Kept, res.KeptReason, res.KeptCode = true, keptReasonUncommittedWork, keptCodeChangedSinceReview
	if report.StatusError != "" {
		res.KeptReason = keptReasonStateUnreadable
	}
	res.DirtyPaths, res.DirtyCount = report.DirtySample[:min(len(report.DirtySample), wtMaxDirtySample)], report.DirtyCount
	if report.Head != nil {
		res.Head = *report.Head
	}
	res.Detail = "changed since it was reviewed, so nothing was removed: " + why
	for _, note := range report.notes {
		res.addDetail(note)
	}
	if len(report.links) > 0 {
		res.addDetail("a file behind a link that changed counts as a change too. If that keeps happening, delete the link, not the folder that it leads to, then choose Check again")
	}
	res.Report = report
	return res
}

// ─── the discard of a folder that is no registered worktree ─────────────────

// discardUnregisteredFolder removes the folder at wt, which git does not know as
// a worktree of mainRepo, and at most the one admin record whose back-pointer
// names its path. The caller holds the fence, found nothing using the folder,
// and proved the registration code discardable, of the folder proved.
//
// That record can be what keeps work of this path, although the folder no longer
// leads to it: the commits only it names are given a rescue branch
// (rescueRecordCommits), and commits in a submodule's own repository keep the
// folder.
func discardUnregisteredFolder(ctx context.Context, wt resolvedWorktreePath, proved folderIdentity, mainRepo string,
	req worktreeRemoveRequest, res worktreeRemoveResult) (worktreeRemoveResult, error) {
	record, err := findAdminDirForPath(mainRepo, wt.Abs)
	if err != nil {
		return res, err
	}
	res.AdminDir = record
	if found := innerOfUnregistered(mainRepo, wt); found != nil {
		found.keep(&res)
		return res, nil
	}
	var staged *worktreeSnapshot
	if record != "" {
		var kept bool
		if staged, kept = saveRecordOfUnregistered(ctx, wt, mainRepo, record, req, &res); kept {
			return res, nil
		}
	}

	worktreeRemoveBeforeCheck("folder_not_in_use_before_delete")
	if cerr := ctx.Err(); cerr != nil {
		res.setBusy(worktreeBusyStatusTimeout, 0,
			fmt.Sprintf("the removal's time ran out before its last check of %s, so nothing was removed: %v", wt.Abs, cerr))
		return res, nil
	}
	if busy := featureFolderBusy(ctx, wt, worktreeMinIdle(req.MinIdleMs)); busy != nil {
		res.setBusy(busy.Reason, busy.ObservedAge, busy.Detail)
		return res, nil
	}
	res.ChecksPassed = append(res.ChecksPassed, "folder_not_in_use_before_delete")

	// The registration again, last: somebody may have repaired the worktree, or
	// put a repository of their own here. Its pointer is read before it, and once
	// more after the rename, so what was judged is what moved.
	pointer := gitPointer(wt.Abs)
	_, err = wtAdminDir(ctx, mainRepo, wt.Abs)
	code := wtRegistrationCodeOf(err)
	switch {
	case err == nil:
		res.setBusy(worktreeBusyChanging, 0, fmt.Sprintf("%s is a registered worktree again, so nothing was removed", wt.Abs))
		return res, nil
	case wtGitTimedOut(err):
		res.setBusy(worktreeBusyStatusTimeout, 0, err.Error())
		return res, nil
	case !registrationCodeDiscardable(code):
		res.Kept, res.KeptReason, res.KeptCode, res.Detail = true, keptReasonNotRegistered, code, err.Error()
		return res, nil
	}

	entry, busyErr, err := renameWorktreeIntoTrash(wt, nil)
	if err != nil {
		return res, err
	}
	if busyErr != nil {
		res.setBusy(worktreeBusyRenameDenied, 0, renameDeniedDetail(wt, busyErr))
		return res, nil
	}
	res.ChecksPassed = append(res.ChecksPassed, "renamed_to_trash")
	worktreeRemoveAfterTrashRename(entry)
	derr := realDirectoryError(entry)
	if derr == nil && !proved.isAt(entry) {
		derr = errors.New("it is another folder")
	}
	if derr != nil {
		return putTrashEntryBack(wt, entry, fmt.Sprintf(
			"%s was not removed: what was moved into the trash is not the folder its checks read (%v)", wt.Abs, derr), res)
	}
	if gitPointer(entry) != pointer || isGitDirectory(entry) {
		return putTrashEntryBack(wt, entry, fmt.Sprintf(
			"%s was not removed: its .git changed, or it became a repository, between its check and its move into the trash", wt.Abs), res)
	}

	// Done: from here on every answer is removed. A pointer that cannot be
	// unlinked is the reaper's, which must not check this entry against the
	// record it names: that record can be another worktree's, so only this
	// path's own is marked.
	res.Removed, res.ChangesDiscarded = true, true
	res.reportStagedOfRecord(staged)
	if named, ok := entryPointerRecord(entry); ok && record != "" && sameFolder(named, record) {
		markTrashEntrySettled(entry, record)
	} else {
		trashSettled.add(entry)
	}
	if perr := unlinkEntryPointer(entry, entry); perr != nil {
		res.Reclaim, res.TrashEntry, res.TrashPointerLeft = trashReclaimDeferred, filepath.Base(entry), true
		res.Detail = fmt.Sprintf("moved into the trash, but its .git could not be unlinked (%v); the trash reaper tries again", perr)
		res.ChecksPassed = append(res.ChecksPassed, checkUnregisteredDiscarded)
		if record != "" {
			noteTrashOrphanRecord(record, wt.Abs, entry)
		}
		releaseTrashEntryActive(entry)
		kickTrashReaper(wt.Root)
		return res, nil
	}
	trashSettled.remove(entry)
	res.ChecksPassed = append(res.ChecksPassed, "trash_pointer_unlinked")
	if serr := unlinkUnregisteredSubmodulePointers(ctx, wt, record, entry); serr != nil {
		logLocalOnly("[worktree-trash] the git pointers of the submodules in %s could not all be unlinked: %v", entry, serr)
	}
	if record == "" {
		_ = removeMarkersUnder(wt.Abs)
		res.FeatureDirRemoved = pruneEmptyFeatureDir(wt)
		res.Reclaim, res.TrashEntry = trashReclaimDeferred, filepath.Base(entry)
		releaseTrashEntryActive(entry)
		kickTrashReaper(wt.Root)
	} else if res, err = freeRecordOfTrashed(wt, record, entry, true, res); err != nil {
		return res, err
	}
	res.ChecksPassed = append(res.ChecksPassed, checkUnregisteredDiscarded)
	return res, nil
}

// saveRecordOfUnregistered makes sure nothing is lost with record, or turns res
// into the answer that says why the folder stays. What is staged in it is saved when it can
// be (saveStaged), and that copy returned: the owner gave up the files, and no check had
// said what is staged.
func saveRecordOfUnregistered(ctx context.Context, wt resolvedWorktreePath, mainRepo, record string, req worktreeRemoveRequest, res *worktreeRemoveResult) (staged *worktreeSnapshot, kept bool) {
	pins := submodulePinSource{MainRepo: mainRepo, Remote: req.Remote, DefaultBranch: req.DefaultBranch}
	if work := wtSubmoduleWork(ctx, wt.Abs, record, pins, false); work != nil {
		if work.TimedOut {
			res.setBusy(worktreeBusyStatusTimeout, 0, work.Detail)
			return nil, true
		}
		res.Kept, res.KeptReason, res.KeptCode, res.Detail = true, work.KeptReason, keptCodeSubmoduleWork, work.Detail
		return nil, true
	}
	head, detached, err := recordHead(ctx, mainRepo, record, false)
	rescued := ""
	if err == nil {
		rescued, err = rescueRecordCommits(ctx, mainRepo, record, head, detached, res.RescueBranch)
	}
	if err != nil {
		detail := fmt.Sprintf("the commits of its admin record %s could not be saved: %v", record, err)
		if wtGitTimedOut(err) {
			res.setBusy(worktreeBusyStatusTimeout, 0, detail)
			return nil, true
		}
		res.Kept, res.KeptReason, res.Detail = true, keptReasonRescueFailed, detail
		return nil, true
	}
	if head == "" {
		head, _, err = recordHead(ctx, mainRepo, record, true)
	}
	if err == nil {
		staged, err = recordWork{mainRepo: mainRepo, adminDir: record, wt: wt, head: head}.saveStaged(ctx, res.RescueBranch)
	}
	if wtGitTimedOut(err) {
		res.setBusy(worktreeBusyStatusTimeout, 0, err.Error())
		return nil, true
	}
	if err != nil {
		logLocalOnly("[worktree-snapshot] what is staged in the record %s of %s, which its owner discards, is not saved: %v", record, wt.Abs, err)
		staged = nil
	}
	if rescued != "" {
		res.RescueBranch, res.RescueOutcome = rescued, rescueOutcomeBranchCreated
		res.ChecksPassed = append(res.ChecksPassed, "rescue_branch_created")
	}
	return staged, false
}

// unlinkUnregisteredSubmodulePointers unlinks the submodules' pointers in entry,
// found from record or, without one, from `.gitmodules`.
func unlinkUnregisteredSubmodulePointers(ctx context.Context, wt resolvedWorktreePath, record, entry string) error {
	if record != "" {
		return unlinkEntrySubmodulePointers(ctx, record, wt.Abs, entry)
	}
	return unlinkGitmodulesPointers(ctx, trashDirOf(wt.Root), entry)
}

// gitPointer is what stands at dir's `.git`: a hash of a pointer file's text, or the kind
// of anything else.
func gitPointer(dir string) string {
	info, err := os.Lstat(filepath.Join(dir, ".git"))
	if errors.Is(err, fs.ErrNotExist) {
		return "none"
	}
	if err != nil || !info.Mode().IsRegular() {
		return "not a pointer file"
	}
	file := contentReader{root: dir}
	defer file.close()
	return "file: " + file.sum(".git")
}
