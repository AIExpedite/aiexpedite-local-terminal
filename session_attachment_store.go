package main

// Where the originals of sent files are staged: the app's own private folder.
//
// Apart from terminal commands, the platform writes no content onto a person's
// computer. This file is the one narrow exception: a file the person sent to
// their own coding session, and only once the agent asked for its original
// (session_attachments.go). A preview never comes here.
//
//	<per-user cache folder>/AIExpedite<channel>/session-attachments/
//	    .gitignore                 "*", in case the home folder is a repository
//	    <32 hex: one session>/
//	        sa_<32 hex>.<ext>      an original, named by terminal-service
//	        sa_<32 hex>-2.<ext>    the same original again, after the agent changed the first
//
// The per-user cache folder is %LOCALAPPDATA% on Windows, ~/Library/Caches on
// macOS and $XDG_CACHE_HOME (or ~/.cache) on Linux: outside any repository.
// Each release channel has a folder of its own (EnvConfigSuffix), so the dev
// and the production app never clear each other's files.
//
// The rules:
//
//   - The person's file name is never part of a path. A file is named by its
//     attachment id and a short extension, a folder by a hash of its session.
//   - Folders are 0700 and files 0600; on Windows the access list of
//     %LOCALAPPDATA% keeps them to the person's account.
//   - Every access goes through os.Root, so neither a link nor `..` leads out
//     of the folder, whatever an agent put there.
//   - A download is written to a file of its own, created exclusively, and only
//     bytes whose size and sha256 are the ones terminal-service named are moved
//     into place. A file that is there is never overwritten: an intact copy is
//     handed out again, and beside a changed one the original gets a new number.
//   - Room is bounded: 200 MiB a session and 1 GiB in all. When it is full the
//     next original is refused.
//   - Files go when their session ends, after 24 hours, when the computer is
//     deregistered and when the app starts (which also clears what an
//     interrupted download left). A file another program holds open on Windows
//     is tried again every 10 minutes and never delays the end of a session.
//
// Nothing here is logged but a count: never a name or a path.

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	sessionAttachmentStoreFolder   = "session-attachments"
	sessionAttachmentGitignoreName = ".gitignore"
	sessionAttachmentGitignoreText = "*\n"
	// A download that is not finished. Whatever carries this prefix and belongs
	// to no transfer under way was left by an interruption.
	sessionAttachmentIncomingPrefix = ".incoming-"

	// shared-constants SESSION_ATTACHMENT_LIMITS: stagedBytesPerSession,
	// stagedBytesTotal, stagedMaxAgeMs, stagedCleanupRetryMs and maxFileBytes.
	sessionAttachmentStagedPerSession int64 = 200 * 1024 * 1024
	sessionAttachmentStagedTotal      int64 = 1024 * 1024 * 1024
	sessionAttachmentStagedMaxAge           = 24 * time.Hour
	sessionAttachmentCleanupEvery           = 10 * time.Minute
	sessionAttachmentMaxFileBytes     int64 = 10 * 1024 * 1024

	// The copies of one original a folder may hold: the first, and one more
	// each time the agent changed the last one and asked again.
	sessionAttachmentMaxCopies = 20
	// How deep a cleanup follows what an agent built inside a session's folder.
	sessionAttachmentTreeDepth = 64
)

var (
	// A staged original's name (shared-constants sessionAttachmentFileName):
	// the attachment id and a short extension. Nothing of the person's own
	// file name, no separator and no dot but the extension's.
	sessionAttachmentFileNamePattern = regexp.MustCompile(`^(sa_[0-9a-f]{32})(\.[a-z0-9]{1,10})?$`)
	sessionAttachmentSHA256Pattern   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Why an original was not staged. Each has a code of its own for the agent and
// the person (sessionAttachmentStagingCode).
var (
	// The session's folder, or every session's together, is full.
	errSessionAttachmentStagingFull = errors.New("the space for sent files is full")
	// The session ended, or the store was emptied, while the file was on its way.
	errSessionAttachmentSessionEnded = errors.New("the session ended")
	// The bytes written are not the ones terminal-service named.
	errSessionAttachmentNotIntact = errors.New("the bytes are not the original's")
	// The file could not be written where it belongs.
	errSessionAttachmentStaging = errors.New("the file could not be staged")
)

// sessionAttachmentCacheDir is the operating system's per-user cache folder.
// A variable so the test suite stages inside its sandbox and never in the
// developer's own (test_environment_test.go).
var sessionAttachmentCacheDir = os.UserCacheDir

// sessionAttachmentOriginal is one original as terminal-service named it: what
// to call it, and what its bytes must be.
type sessionAttachmentOriginal struct {
	fileName string
	sha256   string
	bytes    int64
}

// sessionAttachmentStore is the app's private folder of staged originals.
type sessionAttachmentStore struct {
	cacheDir func() (string, error)
	now      func() time.Time
	// The room one session's originals may take, and every session's
	// together. Fields so a test fills them with a few small files.
	perSession int64
	total      int64

	mu sync.Mutex
	// staged are the session folders something was staged into since the app
	// started: the only ones that exist once the start has cleared the store.
	staged map[string]struct{}
	// stagings are the transfers under way, by session folder.
	stagings map[string]map[*sessionAttachmentStaging]struct{}
	// unfinished are the entries of the store a removal could not finish.
	unfinished map[string]struct{}

	// releases counts the sessions released and the times the store was
	// emptied. released holds, for a session's folder, the count at its last
	// release, and emptied the count when the store was last emptied: a
	// transfer that was asked for before either (token) stages nothing after
	// it, however long its request to terminal-service took.
	releases uint64
	released map[string]uint64
	emptied  uint64
}

// sessionAttachmentReleasesKept bounds the releases the store remembers: far
// more sessions than end while one transfer is on its way.
const sessionAttachmentReleasesKept = 4096

func newSessionAttachmentStore(cacheDir func() (string, error), now func() time.Time) *sessionAttachmentStore {
	return &sessionAttachmentStore{
		cacheDir:   cacheDir,
		now:        now,
		perSession: sessionAttachmentStagedPerSession,
		total:      sessionAttachmentStagedTotal,
		staged:     make(map[string]struct{}),
		stagings:   make(map[string]map[*sessionAttachmentStaging]struct{}),
		unfinished: make(map[string]struct{}),
		released:   make(map[string]uint64),
	}
}

// globalSessionAttachmentStore is the running app's store. Nothing is resolved
// and nothing is created before the first original is asked for.
var globalSessionAttachmentStore = newSessionAttachmentStore(
	func() (string, error) { return sessionAttachmentCacheDir() }, time.Now)

// appSessionAttachmentStore is the store of this process.
func appSessionAttachmentStore() *sessionAttachmentStore { return globalSessionAttachmentStore }

// sessionAttachmentFolderName is a session's folder: a hash, so nothing a
// server or an agent can put into a session id reaches a path.
func sessionAttachmentFolderName(sessionID string) string {
	sum := sha256.Sum256([]byte(sessionAttachmentStoreFolder + "\x00" + sessionID))
	return hex.EncodeToString(sum[:16])
}

// splitSessionAttachmentFileName splits a staged original's name into the
// attachment id and the extension, and says whether it is such a name at all.
func splitSessionAttachmentFileName(fileName string) (id, extension string, ok bool) {
	match := sessionAttachmentFileNamePattern.FindStringSubmatch(fileName)
	if match == nil {
		return "", "", false
	}
	return match[1], match[2], true
}

// sessionAttachmentCopyName is the name of the n-th copy of one original.
func sessionAttachmentCopyName(id, extension string, n int) string {
	if n <= 1 {
		return id + extension
	}
	return id + "-" + strconv.Itoa(n) + extension
}

/* --------------------------------------------------------------------------
   The folder
   -------------------------------------------------------------------------- */

// open opens the store's folder as a root. With create it is made when it is
// missing; without, a store nobody staged into answers fs.ErrNotExist.
//
// The folder is reached from the per-user cache folder THROUGH a root, so a
// link planted where the store belongs cannot lead the app to stage, or to
// delete, anywhere else.
func (s *sessionAttachmentStore) open(create bool) (*os.Root, string, error) {
	cacheDir, err := s.cacheDir()
	if err != nil {
		return nil, "", err
	}
	if cacheDir == "" || !filepath.IsAbs(cacheDir) {
		return nil, "", errors.New("no per-user cache folder")
	}
	cache, err := os.OpenRoot(cacheDir)
	if err != nil {
		if !create || !errors.Is(err, fs.ErrNotExist) {
			return nil, "", err
		}
		// A new account has no cache folder yet (~/.cache on Linux).
		if err := os.MkdirAll(cacheDir, 0o700); err != nil {
			return nil, "", err
		}
		if cache, err = os.OpenRoot(cacheDir); err != nil {
			return nil, "", err
		}
	}
	defer cache.Close()

	relative := filepath.Join("AIExpedite"+EnvConfigSuffix, sessionAttachmentStoreFolder)
	if create {
		if err := cache.MkdirAll(relative, 0o700); err != nil {
			return nil, "", err
		}
	}
	root, err := cache.OpenRoot(relative)
	if err != nil {
		return nil, "", err
	}
	if create {
		keepSessionAttachmentFolderPrivate(root, ".")
	}
	return root, filepath.Join(cacheDir, relative), nil
}

// keepSessionAttachmentFolderPrivate narrows a folder that was there already to
// the person's account. Windows has no such bits: there the access list of
// %LOCALAPPDATA% does it.
func keepSessionAttachmentFolderPrivate(root *os.Root, name string) {
	if runtime.GOOS != "windows" {
		_ = root.Chmod(name, 0o700)
	}
}

// writeSessionAttachmentGitignore keeps a `.gitignore` of `*` in the store, so
// nothing here is ever added to a repository that encloses the cache folder.
func writeSessionAttachmentGitignore(root *os.Root) error {
	if have, err := root.ReadFile(sessionAttachmentGitignoreName); err == nil && string(have) == sessionAttachmentGitignoreText {
		return nil
	}
	// Whatever stands there goes as the one entry it is: a link is never
	// written through.
	if err := removeSessionAttachmentTree(root, sessionAttachmentGitignoreName, 0); err != nil {
		return err
	}
	file, err := root.OpenFile(sessionAttachmentGitignoreName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = file.WriteString(sessionAttachmentGitignoreText)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	return err
}

// ensureSessionAttachmentFolder makes a session's folder. A link or a file
// standing in its place is removed first, as the one entry it is.
func ensureSessionAttachmentFolder(root *os.Root, folder string) error {
	for attempt := 0; attempt < 2; attempt++ {
		if err := root.Mkdir(folder, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		info, err := root.Lstat(folder)
		if err != nil {
			return err
		}
		if info.IsDir() {
			keepSessionAttachmentFolderPrivate(root, folder)
			return nil
		}
		if err := root.Remove(folder); err != nil {
			return err
		}
	}
	return errors.New("the session's folder is not a folder")
}

// readSessionAttachmentDir lists the names in one folder of the store.
func readSessionAttachmentDir(root *os.Root, name string) ([]string, error) {
	dir, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return dir.Readdirnames(-1)
}

// removeSessionAttachmentTree removes name and everything below it, through
// the root and never through a link. Only what Lstat calls a directory is
// listed: a symbolic link, and a Windows junction, is removed as the one entry
// it is, whatever it points at. (os.RemoveAll descends a junction, which is
// why it is not used; os.Root would refuse to follow one out in any case.)
//
// It goes on past an entry it cannot remove, so one file another program
// holds open leaves only itself and its folders behind.
func removeSessionAttachmentTree(root *os.Root, name string, depth int) error {
	info, err := root.Lstat(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	var first error
	if info.IsDir() {
		if depth >= sessionAttachmentTreeDepth {
			return errors.New("the folder is too deep")
		}
		// An agent may have taken its own write access away.
		keepSessionAttachmentFolderPrivate(root, name)
		children, err := readSessionAttachmentDir(root, name)
		if err != nil {
			first = err
		}
		for _, child := range children {
			if err := removeSessionAttachmentTree(root, filepath.Join(name, child), depth+1); err != nil && first == nil {
				first = err
			}
		}
	}
	err = root.Remove(name)
	if err != nil && info.Mode().IsRegular() && root.Chmod(name, 0o600) == nil {
		// A file made read-only cannot be removed on Windows until it is
		// writable again.
		err = root.Remove(name)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) && first == nil {
		first = err
	}
	return first
}

// sessionAttachmentCopyIsIntact reports a file that holds exactly the
// original's bytes.
func sessionAttachmentCopyIsIntact(root *os.Root, name string, original sessionAttachmentOriginal) bool {
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() != original.bytes {
		return false
	}
	file, err := root.Open(name)
	if err != nil {
		return false
	}
	defer file.Close()
	hasher := sha256.New()
	read, err := io.Copy(hasher, io.LimitReader(file, original.bytes+1))
	return err == nil && read == original.bytes && hex.EncodeToString(hasher.Sum(nil)) == original.sha256
}

// stagedSessionAttachmentBytes is what the store holds on disk: the files
// directly in each session's folder, in one folder and in all of them. A
// download under way is not among them: its room is reserved in full
// (reservedLocked).
func stagedSessionAttachmentBytes(root *os.Root, folder string) (inFolder, inAll int64) {
	folders, _ := readSessionAttachmentDir(root, ".")
	for _, name := range folders {
		if info, err := root.Lstat(name); err != nil || !info.IsDir() {
			continue
		}
		files, _ := readSessionAttachmentDir(root, name)
		for _, file := range files {
			if strings.HasPrefix(file, sessionAttachmentIncomingPrefix) {
				continue
			}
			info, err := root.Lstat(filepath.Join(name, file))
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			inAll += info.Size()
			if name == folder {
				inFolder += info.Size()
			}
		}
	}
	return inFolder, inAll
}

// reservedLocked is the room the transfers under way will take.
func (s *sessionAttachmentStore) reservedLocked(folder string) (inFolder, inAll int64) {
	for name, stagings := range s.stagings {
		for staging := range stagings {
			inAll += staging.original.bytes
			if name == folder {
				inFolder += staging.original.bytes
			}
		}
	}
	return inFolder, inAll
}

/* --------------------------------------------------------------------------
   Staging one original
   -------------------------------------------------------------------------- */

// sessionAttachmentStaging is one original on its way into a session's folder:
// a file of its own that nothing reads, the bytes counted and hashed as they
// are written.
type sessionAttachmentStaging struct {
	store    *sessionAttachmentStore
	folder   string
	original sessionAttachmentOriginal
	id       string
	ext      string
	tempName string

	file    *os.File
	hasher  hash.Hash
	written int64

	// ended: the session ended, or the store was emptied, under this transfer.
	ended atomic.Bool
	// listed: the store still counts this transfer (guarded by store.mu).
	listed bool
}

// token is the store's count of releases now. A transfer takes it BEFORE its
// caller is proven to be a live session, and hands it to begin.
func (s *sessionAttachmentStore) token() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.releases
}

// begin makes room for one original in a session's folder. token is the
// store's count from before the session was seen alive: a session released
// since, or a store emptied since, is staged into no more.
//
// When an intact copy is there already, its path comes back and there is
// nothing to transfer. Otherwise the caller gets a staging to write the bytes
// into, and must end it with commit or abort.
func (s *sessionAttachmentStore) begin(sessionID string, original sessionAttachmentOriginal, token uint64) (*sessionAttachmentStaging, string, error) {
	id, extension, ok := splitSessionAttachmentFileName(original.fileName)
	if !ok || sessionID == "" || !sessionAttachmentSHA256Pattern.MatchString(original.sha256) ||
		original.bytes < 0 || original.bytes > sessionAttachmentMaxFileBytes {
		return nil, "", errSessionAttachmentStaging
	}
	folder := sessionAttachmentFolderName(sessionID)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.released[folder] > token || s.emptied > token {
		return nil, "", errSessionAttachmentSessionEnded
	}
	root, dir, err := s.open(true)
	if err != nil {
		return nil, "", errSessionAttachmentStaging
	}
	defer root.Close()
	if err := writeSessionAttachmentGitignore(root); err != nil {
		return nil, "", errSessionAttachmentStaging
	}
	if err := ensureSessionAttachmentFolder(root, folder); err != nil {
		return nil, "", errSessionAttachmentStaging
	}
	s.staged[folder] = struct{}{}
	// The session is live again, so its folder is no longer one to remove.
	delete(s.unfinished, folder)

	// An intact copy is handed out again; a changed one stays as the agent
	// made it.
	for n := 1; n <= sessionAttachmentMaxCopies; n++ {
		name := filepath.Join(folder, sessionAttachmentCopyName(id, extension, n))
		if sessionAttachmentCopyIsIntact(root, name, original) {
			// Its 24 hours start again: the agent was just handed it.
			now := s.now()
			_ = root.Chtimes(name, now, now)
			return nil, filepath.Join(dir, name), nil
		}
	}

	inFolder, inAll := stagedSessionAttachmentBytes(root, folder)
	reservedInFolder, reservedInAll := s.reservedLocked(folder)
	if inFolder+reservedInFolder+original.bytes > s.perSession ||
		inAll+reservedInAll+original.bytes > s.total {
		return nil, "", errSessionAttachmentStagingFull
	}

	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, "", errSessionAttachmentStaging
	}
	tempName := sessionAttachmentIncomingPrefix + hex.EncodeToString(random[:])
	file, err := root.OpenFile(filepath.Join(folder, tempName), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, "", errSessionAttachmentStaging
	}
	staging := &sessionAttachmentStaging{
		store:    s,
		folder:   folder,
		original: original,
		id:       id,
		ext:      extension,
		tempName: tempName,
		file:     file,
		hasher:   sha256.New(),
		listed:   true,
	}
	if s.stagings[folder] == nil {
		s.stagings[folder] = make(map[*sessionAttachmentStaging]struct{})
	}
	s.stagings[folder][staging] = struct{}{}
	return staging, "", nil
}

// restart begins a try from nothing: what an interrupted one wrote is gone.
func (t *sessionAttachmentStaging) restart() error {
	if t.file == nil {
		return errSessionAttachmentStaging
	}
	if err := t.file.Truncate(0); err != nil {
		return err
	}
	if _, err := t.file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	t.hasher.Reset()
	t.written = 0
	return nil
}

// Write takes the next bytes of the current try. A byte more than the original
// has is refused at once, and so is every byte once the session has ended.
func (t *sessionAttachmentStaging) Write(p []byte) (int, error) {
	switch {
	case t.file == nil:
		return 0, errSessionAttachmentStaging
	case t.ended.Load():
		return 0, errSessionAttachmentSessionEnded
	case t.written+int64(len(p)) > t.original.bytes:
		return 0, errSessionAttachmentNotIntact
	}
	n, err := t.file.Write(p)
	t.hasher.Write(p[:n])
	t.written += int64(n)
	return n, err
}

// closeFile closes the staging's file once.
func (t *sessionAttachmentStaging) closeFile() error {
	if t.file == nil {
		return nil
	}
	err := t.file.Close()
	t.file = nil
	return err
}

// commit moves the bytes into place and returns the file's path. Only a full
// match goes there: the size and the sha256 terminal-service named, checked
// here on what was written, whatever the download said of itself.
func (t *sessionAttachmentStaging) commit() (string, error) {
	intact := t.written == t.original.bytes &&
		hex.EncodeToString(t.hasher.Sum(nil)) == t.original.sha256
	closeErr := t.closeFile()

	s := t.store
	s.mu.Lock()
	defer s.mu.Unlock()
	if !t.listed {
		return "", errSessionAttachmentStaging
	}
	root, dir, err := s.open(false)
	if err != nil {
		s.dropLocked(t, nil)
		return "", errSessionAttachmentStaging
	}
	defer root.Close()
	defer s.dropLocked(t, root)
	switch {
	case t.ended.Load():
		return "", errSessionAttachmentSessionEnded
	case !intact:
		return "", errSessionAttachmentNotIntact
	case closeErr != nil:
		return "", errSessionAttachmentStaging
	}

	incoming := filepath.Join(t.folder, t.tempName)
	for n := 1; n <= sessionAttachmentMaxCopies; n++ {
		name := filepath.Join(t.folder, sessionAttachmentCopyName(t.id, t.ext, n))
		if _, err := root.Lstat(name); err == nil || !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		// A hard link fails when the name is taken, so nothing is ever
		// overwritten; the incoming name is removed right after (dropLocked).
		err := root.Link(incoming, name)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			// A file system without hard links. The name was free a moment
			// ago, under the store's lock.
			if err := root.Rename(incoming, name); err != nil {
				return "", errSessionAttachmentStaging
			}
		}
		return filepath.Join(dir, name), nil
	}
	return "", errSessionAttachmentStaging
}

// abort ends a staging that is not committed: what it wrote is removed. After
// a commit it does nothing.
func (t *sessionAttachmentStaging) abort() {
	_ = t.closeFile()
	s := t.store
	s.mu.Lock()
	defer s.mu.Unlock()
	if t.listed {
		s.dropLocked(t, nil)
	}
}

// dropLocked forgets one staging and removes its incoming file. When the
// session ended meanwhile, its folder is removed again now that this file no
// longer holds it.
func (s *sessionAttachmentStore) dropLocked(t *sessionAttachmentStaging, root *os.Root) {
	if !t.listed {
		return
	}
	t.listed = false
	delete(s.stagings[t.folder], t)
	if len(s.stagings[t.folder]) == 0 {
		delete(s.stagings, t.folder)
	}
	if root == nil {
		opened, _, err := s.open(false)
		if err != nil {
			return
		}
		defer opened.Close()
		root = opened
	}
	_ = root.Remove(filepath.Join(t.folder, t.tempName))
	if _, unfinished := s.unfinished[t.folder]; unfinished && len(s.stagings[t.folder]) == 0 {
		s.removeFolderLocked(root, t.folder)
	}
}

/* --------------------------------------------------------------------------
   Cleanup
   -------------------------------------------------------------------------- */

// releaseLocked records that a session is gone: the transfers on their way to
// it end, and none that was asked for before now stages anything for it. It
// touches no file, and reports whether there is a folder to remove.
func (s *sessionAttachmentStore) releaseLocked(folder string) (staged bool) {
	s.releases++
	s.released[folder] = s.releases
	if len(s.released) > sessionAttachmentReleasesKept {
		for name, at := range s.released {
			if at+sessionAttachmentReleasesKept < s.releases {
				delete(s.released, name)
			}
		}
	}
	for staging := range s.stagings[folder] {
		staging.ended.Store(true)
	}
	_, staged = s.staged[folder]
	return staged
}

// removeSession removes what was staged for one session, and ends the
// transfers still on their way to it.
func (s *sessionAttachmentStore) removeSession(sessionID string) {
	folder := sessionAttachmentFolderName(sessionID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.releaseLocked(folder) {
		return
	}
	root, _, err := s.open(false)
	if err != nil {
		s.missingLocked(err, folder)
		return
	}
	defer root.Close()
	s.removeFolderLocked(root, folder)
}

// missingLocked settles a removal whose store could not be opened: a store
// that is not there holds nothing, anything else is tried again.
func (s *sessionAttachmentStore) missingLocked(err error, folder string) {
	if errors.Is(err, fs.ErrNotExist) {
		delete(s.staged, folder)
		delete(s.unfinished, folder)
		return
	}
	s.unfinished[folder] = struct{}{}
}

// removeFolderLocked removes one entry of the store. What cannot go now (a
// file another program holds open on Windows) is tried again by the sweep.
func (s *sessionAttachmentStore) removeFolderLocked(root *os.Root, folder string) bool {
	if err := removeSessionAttachmentTree(root, folder, 0); err != nil {
		s.unfinished[folder] = struct{}{}
		return false
	}
	delete(s.staged, folder)
	delete(s.unfinished, folder)
	return true
}

// removeAll empties the store: at app start, when whatever is there belongs to
// sessions that are gone, and when the computer is deregistered. Every
// transfer under way ends.
func (s *sessionAttachmentStore) removeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeAllLocked()
}

// removeAllSoon empties the store without making its caller wait for the
// files. The store is closed to everything else from this call on until it is
// empty, so nothing staged after the call is ever taken for a leftover.
func (s *sessionAttachmentStore) removeAllSoon() {
	s.mu.Lock()
	go func() {
		defer s.mu.Unlock()
		s.removeAllLocked()
	}()
}

// removeStore empties the store and takes its folder away, for the uninstall:
// nothing would clear it afterwards. It reports whether there was a store.
// The folders are removed as the entries they are and only when empty, so
// nothing but the app's own goes.
func (s *sessionAttachmentStore) removeStore() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeAllLocked()
	cacheDir, err := s.cacheDir()
	if err != nil || cacheDir == "" || !filepath.IsAbs(cacheDir) {
		return false
	}
	cache, err := os.OpenRoot(cacheDir)
	if err != nil {
		return false
	}
	defer cache.Close()
	channel := "AIExpedite" + EnvConfigSuffix
	store := filepath.Join(channel, sessionAttachmentStoreFolder)
	if _, err := cache.Lstat(store); err != nil {
		return false
	}
	_ = cache.Remove(filepath.Join(store, sessionAttachmentGitignoreName))
	_ = cache.Remove(store)
	_ = cache.Remove(channel)
	return true
}

func (s *sessionAttachmentStore) removeAllLocked() {
	s.releases++
	s.emptied = s.releases
	for _, stagings := range s.stagings {
		for staging := range stagings {
			staging.ended.Store(true)
		}
	}
	root, _, err := s.open(false)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			clear(s.staged)
			clear(s.unfinished)
		}
		return
	}
	defer root.Close()
	names, err := readSessionAttachmentDir(root, ".")
	if err != nil {
		return
	}
	held := 0
	for _, name := range names {
		if name == sessionAttachmentGitignoreName {
			continue
		}
		if !s.removeFolderLocked(root, name) {
			held++
		}
	}
	logSessionAttachmentCleanup(held)
}

// sweep is the store's recurring cleanup: the removals that did not finish,
// what is older than a staged file may get, what an interrupted download left,
// and the folders that emptied.
func (s *sessionAttachmentStore) sweep() {
	s.mu.Lock()
	defer s.mu.Unlock()
	root, _, err := s.open(false)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			clear(s.staged)
			clear(s.unfinished)
		}
		return
	}
	defer root.Close()

	for folder := range s.unfinished {
		if len(s.stagings[folder]) == 0 {
			s.removeFolderLocked(root, folder)
		}
	}
	folders, err := readSessionAttachmentDir(root, ".")
	if err != nil {
		return
	}
	oldest := s.now().Add(-sessionAttachmentStagedMaxAge)
	for _, folder := range folders {
		if info, err := root.Lstat(folder); err != nil || !info.IsDir() {
			continue
		}
		if _, unfinished := s.unfinished[folder]; unfinished {
			continue
		}
		incoming := make(map[string]struct{})
		for staging := range s.stagings[folder] {
			incoming[staging.tempName] = struct{}{}
		}
		names, err := readSessionAttachmentDir(root, folder)
		if err != nil {
			continue
		}
		left := len(names)
		for _, name := range names {
			path := filepath.Join(folder, name)
			if _, live := incoming[name]; live {
				continue
			}
			info, err := root.Lstat(path)
			if err != nil {
				continue
			}
			leftover := strings.HasPrefix(name, sessionAttachmentIncomingPrefix)
			if !leftover && !info.ModTime().Before(oldest) {
				continue
			}
			if removeSessionAttachmentTree(root, path, 1) == nil {
				left--
			}
		}
		if left == 0 && len(s.stagings[folder]) == 0 && root.Remove(folder) == nil {
			delete(s.staged, folder)
		}
	}
	logSessionAttachmentCleanup(len(s.unfinished))
}

// logSessionAttachmentCleanup says how many entries a cleanup had to leave for
// the next one. A count and nothing else.
func logSessionAttachmentCleanup(held int) {
	if held > 0 {
		fmt.Printf("[session-attachments] cleanup: held=%d\n", held)
	}
}
