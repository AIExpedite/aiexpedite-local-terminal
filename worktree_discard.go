// File: worktree_discard.go
// -----------------------------------------------------------------------------
// The owner's way out of a folder that a removal keeps
// (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md §9.2.5, §9.2.6): a review of
// what is in it, and the two discards a person confirms.
//
// `reportOnly` answers what is in the folder now and changes nothing. Its digest
// covers HEAD and git's whole status, never the short sample on the row, which
// can be a week old.
//
// `discardUncommitted` is bound to that review. The digest and the head are read
// again before anything happens, again right before the rename, and the tree is
// compared once more where the rename put it (reviewedDiscard); so is the work
// that only the admin record holds (recordHeldWork). Any difference keeps the
// folder and answers a fresh review. It gives up uncommitted files and
// a stopped operation, and nothing else: commits are kept on their branch or
// saved on a local one, and work in a submodule keeps the folder.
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
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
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
	// maxRememberedReviews is how many folders' last reviews are remembered.
	maxRememberedReviews = 256
)

// maxReviewedFiles is how many of the listed files a review's content mark
// covers, those inside a folder git lists whole included. A variable so that
// tests can lower it.
var maxReviewedFiles = 20000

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
	// KeptReason and KeptCode are what a plain removal would keep the folder
	// for now. Only these, and a null head, for a folder that is no registered
	// worktree: nothing in it was read.
	KeptReason string `json:"keptReason,omitempty"`
	KeptCode   string `json:"keptCode,omitempty"`
}

// worktreeReview is HEAD and git's status of a worktree, as a digest covers
// them.
type worktreeReview struct {
	head      string // "" when it cannot be read
	status    string // `git status -z`, byte for byte
	statusErr error
}

// readWorktreeReview reads the worktree at path. An error is a read that ran out
// of time, and nothing else.
func readWorktreeReview(ctx context.Context, path string) (worktreeReview, error) {
	var r worktreeReview
	head, err := wtGitRead(ctx, path, "rev-parse", "--verify", "-q", "HEAD")
	if err == nil {
		r.head = head
	} else if wtGitTimedOut(err) {
		return r, err
	}
	r.status, r.statusErr = wtGitReadRaw(ctx, path, "status", "--porcelain=v1", "-z", "--untracked-files=all")
	return r, wtTimeoutOnly(r.statusErr)
}

// digest is the review's identity on the wire. The dialog shows what it covers.
func (r worktreeReview) digest() string {
	text := r.head + "\n" + r.status
	if r.statusErr != nil {
		text = r.head + "\nstatus_unreadable\n"
	}
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// entries is the status' entries. The old path of a rename or a copy is a record
// of its own after its entry, and is left out.
func (r worktreeReview) entries() []string {
	if r.statusErr != nil {
		return nil
	}
	var entries []string
	recs := splitNul(r.status)
	for i := 0; i < len(recs); i++ {
		entries = append(entries, recs[i])
		if len(recs[i]) >= 2 && strings.ContainsAny(recs[i][:2], "RC") {
			i++
		}
	}
	return entries
}

// contentPaths is where a content mark of the review looks: each listed path
// relative to the worktree, a folder git lists whole (a repository of its own
// inside the worktree) ending in a slash. Without a status it is everything.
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

// reviewedContentMark is the size and the time of each file at paths in the
// folder at root. git's status is the same for a file edited once and twice, and
// so is the digest: this is what tells the second edit, which nobody was shown.
func reviewedContentMark(root string, paths []string) string {
	h := sha256.New()
	files := 0
	add := func(path string, info fs.FileInfo) {
		files++
		rel, _ := filepath.Rel(root, path)
		if info == nil {
			fmt.Fprintf(h, "%s\x00gone\x00", rel)
			return
		}
		fmt.Fprintf(h, "%s\x00%v %d %d\x00", rel, info.Mode(), info.Size(), info.ModTime().UnixNano())
	}
	for _, p := range paths {
		if files >= maxReviewedFiles {
			break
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
		if git, gerr := os.Lstat(filepath.Join(path, ".git")); gerr == nil && git.Mode().IsRegular() && !strings.HasSuffix(p, "/") {
			// A submodule. Its files and commits have proofs of their own, but a
			// commit made after them leaves the status that lists it the same.
			gitDir, commonDir, _ := resolveGitDirs(path)
			sha, _ := readGitHead(gitDir, commonDir)
			fmt.Fprintf(h, "%s\x00%s\x00", p, sha)
			continue
		}
		_ = filepath.WalkDir(path, func(path string, d fs.DirEntry, err error) error {
			if files >= maxReviewedFiles {
				return filepath.SkipAll
			}
			if err != nil {
				add(path, nil)
				return nil
			}
			info, err := os.Lstat(path)
			switch {
			case err != nil:
				add(path, nil)
			case d.IsDir() && d.Name() == "node_modules":
				// It alone can use up the bound, before the files a person edits.
				return filepath.SkipDir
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
	}
	return hex.EncodeToString(h.Sum(nil))
}

// worktreeReviews is the last review answered for a folder, by its path. In
// memory only: after a restart a discard is bound by its digest alone.
var worktreeReviews = struct {
	mu    sync.Mutex
	marks map[string]rememberedReview
}{marks: map[string]rememberedReview{}}

type rememberedReview struct {
	digest, mark string
	held         recordHeldWork
	// refused is the newest claimedAt of a discard that was answered
	// changed_since_review. The same command can arrive again, and must not pass
	// by the fresh review its own answer made.
	refused int64
}

func rememberReview(path string, r worktreeReview, held recordHeldWork) {
	mark := reviewedContentMark(path, r.contentPaths())
	worktreeReviews.mu.Lock()
	defer worktreeReviews.mu.Unlock()
	if len(worktreeReviews.marks) >= maxRememberedReviews {
		clear(worktreeReviews.marks)
	}
	key := pathIdentityKey(path)
	worktreeReviews.marks[key] = rememberedReview{digest: r.digest(), mark: mark, held: held, refused: worktreeReviews.marks[key].refused}
}

func rememberRefusedDiscard(path string, claimedAt int64) {
	worktreeReviews.mu.Lock()
	defer worktreeReviews.mu.Unlock()
	key := pathIdentityKey(path)
	seen := worktreeReviews.marks[key]
	seen.refused = max(seen.refused, claimedAt)
	worktreeReviews.marks[key] = seen
}

func rememberedReviewOf(path string) rememberedReview {
	worktreeReviews.mu.Lock()
	defer worktreeReviews.mu.Unlock()
	return worktreeReviews.marks[pathIdentityKey(path)]
}

// reportWorktreeOnly answers a review (`reportOnly`): it changes nothing, and
// takes no fence, so the folder may be in use.
func reportWorktreeOnly(ctx context.Context, mainRepo string, wt resolvedWorktreePath, req worktreeRemoveRequest, res worktreeRemoveResult) worktreeRemoveResult {
	adminDir, err := wtAdminDir(ctx, mainRepo, wt.Abs)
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
	report, err := reportWorktree(ctx, wt, adminDir, submodulePinSource{MainRepo: mainRepo, Remote: req.Remote, DefaultBranch: req.DefaultBranch})
	if err != nil {
		res.setBusy(worktreeBusyStatusTimeout, 0, err.Error())
		return res
	}
	res.Report = report
	return res
}

// reportWorktree reads what is in the registered worktree wt now, and remembers
// it as the folder's last review. pins needs no Head. An error is a read that
// ran out of time.
func reportWorktree(ctx context.Context, wt resolvedWorktreePath, adminDir string, pins submodulePinSource) (*worktreeRemoveReport, error) {
	review, err := readWorktreeReview(ctx, wt.Abs)
	if err != nil {
		return nil, err
	}
	report := &worktreeRemoveReport{Digest: review.digest()}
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
	// keep records the first reason found, in the order a removal looks.
	keep := func(reason, code string) {
		if report.KeptReason == "" {
			report.KeptReason, report.KeptCode = reason, code
		}
	}
	if review.statusErr != nil {
		report.StatusError = boundedUTF16(review.statusErr.Error(), maxReportSampleLength)
		keep(keptReasonStateUnreadable, "")
	} else {
		entries := review.entries()
		n := len(entries)
		report.DirtyCount = &n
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
	held, err := readRecordHeldWork(ctx, wt.Abs)
	if err != nil {
		return nil, err
	}
	report.Autostash = held.autostash != ""
	unmerged, err := wtUnmergedPaths(ctx, wt.Abs)
	if wtGitTimedOut(err) {
		return nil, err
	}
	if err != nil || unmerged {
		keep(keptReasonUncommittedWork, keptCodeOperationInProgress)
	}
	if report.DirtyCount != nil && *report.DirtyCount > 0 {
		keep(keptReasonUncommittedWork, "")
	}
	pins.Head = review.head
	if work := wtSubmoduleWork(ctx, wt.Abs, adminDir, pins, true); work != nil {
		if work.TimedOut {
			return nil, fmt.Errorf("%s: %w", work.Detail, context.DeadlineExceeded)
		}
		keep(work.KeptReason, keptCodeSubmoduleWork)
	}
	rememberReview(wt.Abs, review, held)
	return report, nil
}

// recordHeldWork is the uncommitted work that stands in a worktree's admin
// record and not in its folder. git's status is the same when it changes, and a
// content mark reads the folder only.
type recordHeldWork struct {
	autostash string // wtAutostash
	// index is a hash of the version of every file git has staged, "" when the
	// index cannot be read.
	index string
}

// readRecordHeldWork reads it for the worktree at path. After a move gitDir is
// its `--git-dir`. An error is a read that ran out of time.
func readRecordHeldWork(ctx context.Context, path string, gitDir ...string) (held recordHeldWork, err error) {
	if held.autostash, err = wtAutostash(ctx, path, gitDir...); err != nil {
		return held, err
	}
	out, err := wtGitReadRaw(ctx, path, append(gitDir, "ls-files", "--stage", "-z")...)
	if err != nil {
		return held, wtTimeoutOnly(err)
	}
	sum := sha256.Sum256([]byte(out))
	held.index = hex.EncodeToString(sum[:])
	return held, nil
}

// differenceFrom says what of it is not as it was before, "" when all is.
func (h recordHeldWork) differenceFrom(before recordHeldWork) string {
	if h.autostash != before.autostash {
		return "the edits a stopped git operation set aside are not the ones the review saw"
	}
	if h.index != before.index {
		return "what is staged in it is not what the review saw"
	}
	return ""
}

// wtAutostash names the commit in which a stopped rebase or merge of the
// worktree at path set uncommitted edits aside, "" when there is none. An error
// is a read that ran out of time.
func wtAutostash(ctx context.Context, path string, gitDir ...string) (string, error) {
	out, err := wtGitRead(ctx, path, append(gitDir, "rev-parse", "--git-path", "rebase-merge/autostash",
		"--git-path", "rebase-apply/autostash", "--git-path", "MERGE_AUTOSTASH")...)
	if err != nil {
		return "", wtTimeoutOnly(err)
	}
	for _, file := range nonEmptyLines(out) {
		file = strings.TrimSpace(file)
		if !filepath.IsAbs(file) {
			file = filepath.Join(path, file)
		}
		if raw, rerr := os.ReadFile(file); rerr == nil {
			return "commit " + strings.TrimSpace(string(raw)), nil
		} else if !errors.Is(rerr, fs.ErrNotExist) {
			return "unreadable", nil
		}
	}
	return "", nil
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
	claimedAt    int64 // 0 when the request names none
	pins         submodulePinSource
	// paths and mark are the files the review listed and their content mark, and
	// held what its admin record held, all taken when the review was found to hold.
	paths []string
	mark  string
	held  recordHeldWork
	// before is the status the check after the rename compares with: the same
	// command, run at the worktree's own path.
	before    string
	beforeErr error
}

// bind reads the worktree and says what differs from the review, "" when it
// still holds. An error is a read that ran out of time, or, for a review that
// could not read HEAD where HEAD can be read now, the refusal.
func (d *reviewedDiscard) bind(ctx context.Context, path string) (why string, now worktreeReview, err error) {
	if now, err = readWorktreeReview(ctx, path); err != nil {
		return "", now, err
	}
	if d.head == "" && now.head != "" {
		return "", now, policyRefusal(ruleDiscardReviewStale, fmt.Sprintf(
			"the review could not read the HEAD of %s, and it is now %s, so nothing was removed", path, now.head))
	}
	d.paths = now.contentPaths()
	d.mark = reviewedContentMark(path, d.paths)
	if d.held, err = readRecordHeldWork(ctx, path); err != nil {
		return "", now, err
	}
	seen := rememberedReviewOf(path)
	if d.claimedAt != 0 && d.claimedAt <= seen.refused {
		return "this discard was already refused for a change, and the change has not been confirmed since", now, nil
	}
	if seen.digest == d.digest && now.digest() == d.digest {
		if seen.mark != d.mark {
			return "a file the review listed has been changed again", now, nil
		}
		if why = d.held.differenceFrom(seen.held); why != "" {
			return why, now, nil
		}
	}
	return d.differenceIn(now), now, nil
}

func (d *reviewedDiscard) differenceIn(now worktreeReview) string {
	if now.head != d.head {
		return fmt.Sprintf("HEAD was %s and is %s", orUnreadable(d.head), orUnreadable(now.head))
	}
	if now.digest() != d.digest {
		return "its uncommitted files are not the ones the review saw"
	}
	return ""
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
	now, err := readWorktreeReview(ctx, wt.Abs)
	if err != nil {
		return "", err
	}
	if why = d.differenceIn(now); why != "" {
		return why, nil
	}
	if reviewedContentMark(wt.Abs, d.paths) != d.mark {
		return "a file the review listed has been changed again", nil
	}
	held, err := readRecordHeldWork(ctx, wt.Abs)
	if err != nil {
		return "", err
	}
	return held.differenceFrom(d.held), nil
}

// unchangedInTrash is the check after the rename: wt, now at entry, still has
// the review's HEAD, and git shows in it what it showed right before. why is ""
// then, and moved the submodules found (trashEntryChanged). changed is false for
// a check that could not run, which proves nothing either way.
//
// The status is compared with the one from before the rename, not by the digest:
// a status here must leave the submodules out (trashEntryStatusArgs), which the
// review's does not.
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
	if reviewedContentMark(entry, d.paths) != d.mark {
		return fmt.Sprintf("%s was not removed: a file the review listed was changed during its move into the trash", wt.Abs), true, nil
	}
	held, err := readRecordHeldWork(ctx, entry, "--git-dir="+adminDir)
	if err != nil {
		return fmt.Sprintf("%s was not removed: its admin record could not be read after the move into the trash: %v", wt.Abs, err), false, nil
	}
	if why = held.differenceFrom(d.held); why != "" {
		return fmt.Sprintf("%s was not removed: %s", wt.Abs, why), true, nil
	}
	return "", false, moved
}

// keepChanged turns res into the answer for a folder that is not what the review
// saw: the reason it is kept for anyway, and a fresh review.
func (d *reviewedDiscard) keepChanged(ctx context.Context, wt resolvedWorktreePath, adminDir, why string, res worktreeRemoveResult) worktreeRemoveResult {
	report, err := reportWorktree(ctx, wt, adminDir, d.pins)
	if err != nil {
		res.setBusy(worktreeBusyStatusTimeout, 0, err.Error())
		return res
	}
	rememberRefusedDiscard(wt.Abs, d.claimedAt)
	res.Busy, res.BusyReason, res.BusyObservedAgeMs = false, "", 0
	res.Kept, res.KeptReason, res.KeptCode = true, keptReasonUncommittedWork, keptCodeChangedSinceReview
	if report.StatusError != "" {
		res.KeptReason = keptReasonStateUnreadable
	}
	res.DirtyPaths = report.DirtySample[:min(len(report.DirtySample), wtMaxDirtySample)]
	res.Detail = "changed since it was reviewed, so nothing was removed: " + why
	res.Report = report
	return res
}

// ─── the discard of a folder that is no registered worktree ─────────────────

// discardUnregisteredFolder removes the folder at wt, which git does not know as
// a worktree of mainRepo, and at most the one admin record whose back-pointer
// names its path. The caller holds the fence, found nothing using the folder,
// and proved the registration code discardable.
//
// That record can be what keeps work of this path, although the folder no longer
// leads to it: a detached HEAD is given a rescue branch, and commits in a
// submodule's own repository keep the folder.
func discardUnregisteredFolder(ctx context.Context, wt resolvedWorktreePath, mainRepo string, req worktreeRemoveRequest, res worktreeRemoveResult) (worktreeRemoveResult, error) {
	record, err := findAdminDirForPath(mainRepo, wt.Abs)
	if err != nil {
		return res, err
	}
	res.AdminDir = record
	if record != "" {
		if kept := saveRecordOfUnregistered(ctx, wt, mainRepo, record, req, &res); kept {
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
	pointer := gitPointerText(wt.Abs)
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

	entry, busyErr, err := renameWorktreeIntoTrash(wt)
	if err != nil {
		return res, err
	}
	if busyErr != nil {
		res.setBusy(worktreeBusyRenameDenied, 0, renameDeniedDetail(wt, busyErr))
		return res, nil
	}
	res.ChecksPassed = append(res.ChecksPassed, "renamed_to_trash")
	worktreeRemoveAfterTrashRename(entry)
	if derr := realDirectoryError(entry); derr != nil {
		return putTrashEntryBack(wt, entry, fmt.Sprintf(
			"%s was not removed: what was moved into the trash is not a folder (%v)", wt.Abs, derr), res)
	}
	if gitPointerText(entry) != pointer {
		return putTrashEntryBack(wt, entry, fmt.Sprintf(
			"%s was not removed: its .git changed between its check and its move into the trash", wt.Abs), res)
	}

	// Done: from here on every answer is removed. A pointer that cannot be
	// unlinked is the reaper's, which must not check this entry against the
	// record it names: that record can be another worktree's, so only this
	// path's own is marked.
	res.Removed, res.ChangesDiscarded = true, true
	if named, ok := entryPointerRecord(entry); ok && record != "" && pathIdentityKey(named) == pathIdentityKey(record) {
		markTrashEntrySettled(entry, record)
	} else {
		trashSettled.add(entry)
	}
	if perr := unlinkEntryPointer(entry); perr != nil {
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
// into the answer that says why the folder stays.
func saveRecordOfUnregistered(ctx context.Context, wt resolvedWorktreePath, mainRepo, record string, req worktreeRemoveRequest, res *worktreeRemoveResult) (kept bool) {
	pins := submodulePinSource{MainRepo: mainRepo, Remote: req.Remote, DefaultBranch: req.DefaultBranch}
	if work := wtSubmoduleWork(ctx, wt.Abs, record, pins, false); work != nil {
		if work.TimedOut {
			res.setBusy(worktreeBusyStatusTimeout, 0, work.Detail)
			return true
		}
		res.Kept, res.KeptReason, res.KeptCode, res.Detail = true, work.KeptReason, keptCodeSubmoduleWork, work.Detail
		return true
	}
	head, detached, err := recordHead(ctx, mainRepo, record, false)
	rescued := ""
	if err == nil && detached {
		rescued, err = rescueGoneDetachedHead(ctx, mainRepo, head, res.RescueBranch)
	}
	if err != nil {
		detail := fmt.Sprintf("the HEAD of its admin record %s could not be saved: %v", record, err)
		if wtGitTimedOut(err) {
			res.setBusy(worktreeBusyStatusTimeout, 0, detail)
			return true
		}
		res.Kept, res.KeptReason, res.Detail = true, keptReasonRescueFailed, detail
		return true
	}
	if rescued != "" {
		res.RescueBranch, res.RescueOutcome = rescued, rescueOutcomeBranchCreated
		res.ChecksPassed = append(res.ChecksPassed, "rescue_branch_created")
	}
	return false
}

// unlinkUnregisteredSubmodulePointers unlinks the submodules' pointers in entry,
// found from record or, without one, from `.gitmodules`.
func unlinkUnregisteredSubmodulePointers(ctx context.Context, wt resolvedWorktreePath, record, entry string) error {
	if record != "" {
		return unlinkEntrySubmodulePointers(ctx, record, wt.Abs, entry)
	}
	return unlinkGitmodulesPointers(ctx, trashDirOf(wt.Root), entry)
}

// gitPointerText is what stands at dir's `.git`: a pointer file's text, or the
// kind of anything else.
func gitPointerText(dir string) string {
	ptr := filepath.Join(dir, ".git")
	info, err := os.Lstat(ptr)
	if errors.Is(err, fs.ErrNotExist) {
		return "none"
	}
	if err != nil || !info.Mode().IsRegular() {
		return "not a pointer file"
	}
	raw, err := os.ReadFile(ptr)
	if err != nil {
		return "unreadable"
	}
	return "file: " + string(raw)
}
