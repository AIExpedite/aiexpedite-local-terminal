package main

// The private folder the originals of sent files are staged in
// (session_attachment_store.go): where it is, what may be written there, and
// when it is emptied.

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testStoreSession = "session-store-1"
	testStoreFileA   = "sa_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testStoreFileB   = "sa_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	testStoreFileC   = "sa_cccccccccccccccccccccccccccccccc"
)

// storeClock is a clock a test moves.
type storeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *storeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *storeClock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// newTestAttachmentStore is a store of the test's own, in a cache folder that
// does not exist yet.
func newTestAttachmentStore(t *testing.T) (store *sessionAttachmentStore, cacheDir string, clock *storeClock) {
	t.Helper()
	cacheDir = filepath.Join(t.TempDir(), "cache")
	clock = &storeClock{now: time.Now()}
	return newSessionAttachmentStore(func() (string, error) { return cacheDir, nil }, clock.Now), cacheDir, clock
}

func testStoreDir(cacheDir string) string {
	return filepath.Join(cacheDir, "AIExpedite"+EnvConfigSuffix, sessionAttachmentStoreFolder)
}

func testSessionDir(cacheDir, sessionID string) string {
	return filepath.Join(testStoreDir(cacheDir), sessionAttachmentFolderName(sessionID))
}

func testOriginal(fileName string, data []byte) sessionAttachmentOriginal {
	return sessionAttachmentOriginal{fileName: fileName, sha256: sha256Hex(data), bytes: int64(len(data))}
}

// stageTestOriginal stages data the way a transfer does and returns its path.
func stageTestOriginal(t *testing.T, store *sessionAttachmentStore, sessionID, fileName string, data []byte) string {
	t.Helper()
	path, err := tryStageTestOriginal(store, sessionID, fileName, data)
	if err != nil {
		t.Fatalf("staging %s: %v", fileName, err)
	}
	return path
}

func tryStageTestOriginal(store *sessionAttachmentStore, sessionID, fileName string, data []byte) (string, error) {
	staging, existing, err := store.begin(sessionID, testOriginal(fileName, data), store.token())
	if err != nil || existing != "" {
		return existing, err
	}
	defer staging.abort()
	if err := staging.restart(); err != nil {
		return "", err
	}
	if _, err := staging.Write(data); err != nil {
		return "", err
	}
	return staging.commit()
}

// listTestDir is the names in dir, sorted, or nil when it is not there.
func listTestDir(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func mustNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s is still there (%v)", filepath.Base(path), err)
	}
}

// plantTestDirLink plants a directory link: a junction on Windows (no
// privilege needed), a symbolic link elsewhere.
func plantTestDirLink(t *testing.T, link, target string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
			t.Skipf("mklink /J unavailable: %v %s", err, out)
		}
		return
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
}

// outsideTestDir is a folder outside the store holding one file, and a check
// that the folder still holds exactly that file.
func outsideTestDir(t *testing.T) (dir string, untouched func()) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(dir, "keep.txt")
	if err := os.WriteFile(keep, []byte("the person's own"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, func() {
		t.Helper()
		if got, err := os.ReadFile(keep); err != nil || string(got) != "the person's own" {
			t.Fatalf("the file outside the store was touched: %q, %v", got, err)
		}
		if names := listTestDir(t, dir); len(names) != 1 {
			t.Fatalf("the folder outside the store now holds %v", names)
		}
	}
}

/* --------------------------------------------------------------------------
   Where it is
   -------------------------------------------------------------------------- */

// The whole suite stages inside its sandbox, never in the developer's own
// per-user cache folder.
func TestSessionAttachmentStore_TheSuiteStagesInsideItsSandbox(t *testing.T) {
	dir, err := sessionAttachmentCacheDir()
	if err != nil || !isPathSafeUnder(dir, testSandboxDir) {
		t.Fatalf("the suite's cache folder is %q (%v), outside the sandbox %q", dir, err, testSandboxDir)
	}
	appDir, err := appSessionAttachmentStore().cacheDir()
	if err != nil || appDir != dir {
		t.Fatalf("the app's store resolves %q (%v), want %q", appDir, err, dir)
	}
}

// One folder per session under the per-user cache folder, one root per release
// channel; a file is named by its attachment id, a folder by a hash of its
// session, and nothing of a person's file name or a session id is in a path.
func TestSessionAttachmentStore_StagesInAPrivateFolderOfItsChannel(t *testing.T) {
	store, cacheDir, _ := newTestAttachmentStore(t)
	data := []byte("%PDF-1.7 the original")
	path := stageTestOriginal(t, store, testStoreSession, testStoreFileA+".pdf", data)

	folder := sessionAttachmentFolderName(testStoreSession)
	want := filepath.Join(cacheDir, "AIExpedite"+EnvConfigSuffix, "session-attachments", folder, testStoreFileA+".pdf")
	if path != want {
		t.Fatalf("staged at %q, want %q", path, want)
	}
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(folder) || strings.Contains(path, testStoreSession) {
		t.Fatalf("the session's folder is %q", folder)
	}
	if other := sessionAttachmentFolderName(testStoreSession + "x"); other == folder {
		t.Fatal("two sessions share a folder")
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("the staged file holds %q (%v)", got, err)
	}
	// Nothing here is ever added to a repository that encloses the folder.
	if got, err := os.ReadFile(filepath.Join(testStoreDir(cacheDir), ".gitignore")); err != nil || string(got) != "*\n" {
		t.Fatalf(".gitignore = %q (%v)", got, err)
	}
	if names := listTestDir(t, filepath.Dir(path)); len(names) != 1 {
		t.Fatalf("the session's folder holds %v", names)
	}
	if runtime.GOOS != "windows" {
		for _, c := range []struct {
			path string
			want fs.FileMode
		}{
			{testStoreDir(cacheDir), 0o700},
			{filepath.Dir(path), 0o700},
			{path, 0o600},
			{filepath.Join(testStoreDir(cacheDir), ".gitignore"), 0o600},
		} {
			info, err := os.Stat(c.path)
			if err != nil || info.Mode().Perm() != c.want {
				t.Errorf("%s has mode %v (%v), want %v", filepath.Base(c.path), info.Mode().Perm(), err, c.want)
			}
		}
	}
}

// A folder that was there with wider access is narrowed to the person's own.
func TestSessionAttachmentStore_NarrowsAFolderThatWasThere(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps the folder to the account through the access list of %LOCALAPPDATA%")
	}
	store, cacheDir, _ := newTestAttachmentStore(t)
	sessionDir := testSessionDir(cacheDir, testStoreSession)
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{testStoreDir(cacheDir), sessionDir} {
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stageTestOriginal(t, store, testStoreSession, testStoreFileA+".txt", []byte("x"))
	for _, dir := range []string{testStoreDir(cacheDir), sessionDir} {
		if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("%s has mode %v (%v), want 0700", filepath.Base(dir), info.Mode().Perm(), err)
		}
	}
}

func TestSplitSessionAttachmentFileName(t *testing.T) {
	for _, c := range []struct {
		name, id, extension string
	}{
		{testStoreFileA + ".pdf", testStoreFileA, ".pdf"},
		{testStoreFileA + ".bin", testStoreFileA, ".bin"},
		{testStoreFileA + ".a1b2c3d4e5", testStoreFileA, ".a1b2c3d4e5"},
		{testStoreFileA, testStoreFileA, ""},
	} {
		id, extension, ok := splitSessionAttachmentFileName(c.name)
		if !ok || id != c.id || extension != c.extension {
			t.Errorf("%q = %q, %q, %v", c.name, id, extension, ok)
		}
	}
	for _, name := range []string{
		"", "report.pdf", "../" + testStoreFileA + ".pdf", testStoreFileA + "/x.pdf", testStoreFileA + `\x.pdf`,
		testStoreFileA + ".PDF", testStoreFileA + ".tar.gz", testStoreFileA + ".", testStoreFileA + ".abcdefghijk",
		testStoreFileA + ".p df", testStoreFileA + ".pdf\n", " " + testStoreFileA + ".pdf", testStoreFileA + "-2.pdf",
		"sa_" + strings.Repeat("A", 32) + ".pdf", "sa_" + strings.Repeat("a", 31) + ".pdf", testStoreFileA + ".pdf:stream",
		"C:" + testStoreFileA + ".pdf", "nul", testStoreFileA + ".p\u00e9",
	} {
		if _, _, ok := splitSessionAttachmentFileName(name); ok {
			t.Errorf("%q was taken for a staged file's name", name)
		}
	}
}

// What terminal-service names is checked before anything is created.
func TestSessionAttachmentStore_RefusesWhatIsNoOriginal(t *testing.T) {
	store, cacheDir, _ := newTestAttachmentStore(t)
	good := testOriginal(testStoreFileA+".txt", []byte("x"))
	for name, c := range map[string]struct {
		session  string
		original sessionAttachmentOriginal
	}{
		"no session":        {"", good},
		"a path for a name": {testStoreSession, sessionAttachmentOriginal{fileName: "../x.txt", sha256: good.sha256, bytes: 1}},
		"no hash":           {testStoreSession, sessionAttachmentOriginal{fileName: good.fileName, bytes: 1}},
		"an upper-case hash": {testStoreSession, sessionAttachmentOriginal{fileName: good.fileName,
			sha256: strings.ToUpper(good.sha256), bytes: 1}},
		"a negative size": {testStoreSession, sessionAttachmentOriginal{fileName: good.fileName, sha256: good.sha256, bytes: -1}},
		"larger than a file may be": {testStoreSession, sessionAttachmentOriginal{fileName: good.fileName, sha256: good.sha256,
			bytes: sessionAttachmentMaxFileBytes + 1}},
	} {
		staging, existing, err := store.begin(c.session, c.original, store.token())
		if !errors.Is(err, errSessionAttachmentStaging) || staging != nil || existing != "" {
			t.Errorf("%s: begin = %v, %q, %v", name, staging, existing, err)
		}
	}
	mustNotExist(t, cacheDir)
}

/* --------------------------------------------------------------------------
   What is written
   -------------------------------------------------------------------------- */

// Only bytes whose size and hash are the ones terminal-service named are
// moved into place. Anything else leaves nothing behind.
func TestSessionAttachmentStore_OnlyTheWholeOriginalIsMovedIntoPlace(t *testing.T) {
	store, cacheDir, _ := newTestAttachmentStore(t)
	data := []byte("the original, byte for byte")
	original := testOriginal(testStoreFileA+".txt", data)
	sessionDir := testSessionDir(cacheDir, testStoreSession)
	begin := func() *sessionAttachmentStaging {
		t.Helper()
		staging, existing, err := store.begin(testStoreSession, original, store.token())
		if err != nil || existing != "" || staging == nil {
			t.Fatalf("begin = %v, %q, %v", staging, existing, err)
		}
		return staging
	}
	nothingStaged := func(when string) {
		t.Helper()
		if names := listTestDir(t, sessionDir); len(names) != 0 {
			t.Fatalf("%s: the session's folder holds %v", when, names)
		}
	}

	// Other bytes of the same length.
	staging := begin()
	if names := listTestDir(t, sessionDir); len(names) != 1 || !strings.HasPrefix(names[0], ".incoming-") {
		t.Fatalf("a download under way is %v", names)
	}
	if _, err := staging.Write(bytes.ToUpper(data)); err != nil {
		t.Fatal(err)
	}
	if path, err := staging.commit(); !errors.Is(err, errSessionAttachmentNotIntact) || path != "" {
		t.Fatalf("other bytes were committed: %q, %v", path, err)
	}
	nothingStaged("other bytes")

	// Fewer bytes.
	staging = begin()
	if _, err := staging.Write(data[:10]); err != nil {
		t.Fatal(err)
	}
	if _, err := staging.commit(); !errors.Is(err, errSessionAttachmentNotIntact) {
		t.Fatalf("a short file was committed: %v", err)
	}
	nothingStaged("fewer bytes")

	// One byte more is refused as it arrives.
	staging = begin()
	if _, err := staging.Write(data); err != nil {
		t.Fatal(err)
	}
	if n, err := staging.Write([]byte{'!'}); !errors.Is(err, errSessionAttachmentNotIntact) || n != 0 {
		t.Fatalf("a byte past the end was taken: %d, %v", n, err)
	}
	staging.abort()
	nothingStaged("after an abort")

	// A try that was interrupted starts again from nothing.
	staging = begin()
	if _, err := staging.Write(data[:10]); err != nil {
		t.Fatal(err)
	}
	if err := staging.restart(); err != nil {
		t.Fatal(err)
	}
	if _, err := staging.Write(data); err != nil {
		t.Fatal(err)
	}
	path, err := staging.commit()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("the staged file holds %q (%v)", got, err)
	}
	staging.abort() // after a commit it does nothing
	if names := listTestDir(t, sessionDir); len(names) != 1 || names[0] != testStoreFileA+".txt" {
		t.Fatalf("the session's folder holds %v", names)
	}

	// An empty file is an original like any other.
	empty := stageTestOriginal(t, store, testStoreSession, testStoreFileB+".txt", nil)
	if info, err := os.Stat(empty); err != nil || info.Size() != 0 {
		t.Fatalf("the empty original: %v, %v", info, err)
	}
}

// A file that is there is never overwritten: an intact copy is handed out
// again, and beside one the agent changed the original gets a new number.
func TestSessionAttachmentStore_AnIntactCopyIsReusedAndAChangedOneIsKept(t *testing.T) {
	store, _, clock := newTestAttachmentStore(t)
	data := []byte("the original")
	name := testStoreFileA + ".md"
	first := stageTestOriginal(t, store, testStoreSession, name, data)

	// Asked for again: the same file, nothing to transfer, and its day starts anew.
	clock.Add(3 * time.Hour)
	staging, existing, err := store.begin(testStoreSession, testOriginal(name, data), store.token())
	if err != nil || staging != nil || existing != first {
		t.Fatalf("an intact copy was not reused: %v, %q, %v", staging, existing, err)
	}
	if info, err := os.Stat(first); err != nil || info.ModTime().Before(clock.Now().Add(-time.Minute)) {
		t.Fatalf("the reused copy's time was not renewed: %v, %v", info.ModTime(), err)
	}

	// The agent edits its copy. The original comes back beside it.
	if err := os.WriteFile(first, []byte("the agent's notes"), 0o600); err != nil {
		t.Fatal(err)
	}
	second := stageTestOriginal(t, store, testStoreSession, name, data)
	if want := filepath.Join(filepath.Dir(first), testStoreFileA+"-2.md"); second != want {
		t.Fatalf("the original came back at %q, want %q", second, want)
	}
	if got, _ := os.ReadFile(first); string(got) != "the agent's notes" {
		t.Fatalf("the agent's file was overwritten: %q", got)
	}
	if got, _ := os.ReadFile(second); !bytes.Equal(got, data) {
		t.Fatalf("the new copy holds %q", got)
	}
	// Now the second copy is the intact one.
	if again := stageTestOriginal(t, store, testStoreSession, name, data); again != second {
		t.Fatalf("the intact copy was not reused: %q", again)
	}
	// A folder the agent put where a copy belongs is left alone too.
	if err := os.WriteFile(second, []byte("changed as well"), 0o600); err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(filepath.Dir(first), testStoreFileA+"-3.md")
	if err := os.Mkdir(blocked, 0o700); err != nil {
		t.Fatal(err)
	}
	fourth := stageTestOriginal(t, store, testStoreSession, name, data)
	if want := filepath.Join(filepath.Dir(first), testStoreFileA+"-4.md"); fourth != want {
		t.Fatalf("the original came back at %q, want %q", fourth, want)
	}
	if info, err := os.Stat(blocked); err != nil || !info.IsDir() {
		t.Fatalf("the agent's folder was replaced: %v, %v", info, err)
	}
}

// The copies of one original are bounded, so an agent that keeps changing its
// copy cannot fill the folder with them.
func TestSessionAttachmentStore_TheCopiesOfOneOriginalAreBounded(t *testing.T) {
	store, cacheDir, _ := newTestAttachmentStore(t)
	data := []byte("the original")
	name := testStoreFileA + ".txt"
	for n := 1; n <= sessionAttachmentMaxCopies; n++ {
		path := stageTestOriginal(t, store, testStoreSession, name, data)
		if err := os.WriteFile(path, []byte("changed"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if path, err := tryStageTestOriginal(store, testStoreSession, name, data); !errors.Is(err, errSessionAttachmentStaging) || path != "" {
		t.Fatalf("one copy too many was staged: %q, %v", path, err)
	}
	names := listTestDir(t, testSessionDir(cacheDir, testStoreSession))
	if len(names) != sessionAttachmentMaxCopies {
		t.Fatalf("the folder holds %d entries: %v", len(names), names)
	}
	for _, name := range names {
		if strings.HasPrefix(name, ".incoming-") {
			t.Fatalf("a refused copy left %s behind", name)
		}
	}
}

// Room is bounded for a session and for all of them together. When it is full
// the next original is refused; nothing is evicted to make room.
func TestSessionAttachmentStore_RoomIsBounded(t *testing.T) {
	if sessionAttachmentStagedPerSession != 200*1024*1024 || sessionAttachmentStagedTotal != 1024*1024*1024 {
		t.Fatalf("the limits are %d a session and %d in all", sessionAttachmentStagedPerSession, sessionAttachmentStagedTotal)
	}
	if store := appSessionAttachmentStore(); store.perSession != sessionAttachmentStagedPerSession || store.total != sessionAttachmentStagedTotal {
		t.Fatalf("the app's store allows %d a session and %d in all", store.perSession, store.total)
	}

	store, _, _ := newTestAttachmentStore(t)
	store.perSession, store.total = 3000, 6000
	block := bytes.Repeat([]byte{'x'}, 1000)
	ids := []string{testStoreFileA, testStoreFileB, testStoreFileC}

	var first string
	for i, id := range ids {
		path := stageTestOriginal(t, store, "session-1", id+".bin", append([]byte{byte(i)}, block[1:]...))
		if i == 0 {
			first = path
		}
	}
	// The session's folder is full: one byte more is refused.
	if _, err := tryStageTestOriginal(store, "session-1", "sa_"+strings.Repeat("d", 32)+".bin", []byte{1}); !errors.Is(err, errSessionAttachmentStagingFull) {
		t.Fatalf("a full session took one more file: %v", err)
	}
	// What is there already is still handed out.
	if again := stageTestOriginal(t, store, "session-1", ids[0]+".bin", append([]byte{0}, block[1:]...)); again != first {
		t.Fatalf("an intact copy was not reused in a full folder: %q", again)
	}

	// Another session has room of its own, until all of them together are full.
	stageTestOriginal(t, store, "session-2", testStoreFileA+".bin", block)
	stageTestOriginal(t, store, "session-2", testStoreFileB+".bin", append([]byte{9}, block[1:]...))
	// A transfer under way holds its room from the start.
	underWay, _, err := store.begin("session-3", testOriginal(testStoreFileA+".bin", block), store.token())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tryStageTestOriginal(store, "session-4", testStoreFileA+".bin", []byte{1}); !errors.Is(err, errSessionAttachmentStagingFull) {
		t.Fatalf("a full store took one more file: %v", err)
	}
	underWay.abort()
	stageTestOriginal(t, store, "session-4", testStoreFileA+".bin", block)
	if _, err := tryStageTestOriginal(store, "session-3", testStoreFileA+".bin", []byte{1}); !errors.Is(err, errSessionAttachmentStagingFull) {
		t.Fatalf("a full store took one more file: %v", err)
	}

	// The end of a session frees its room.
	store.removeSession("session-1")
	stageTestOriginal(t, store, "session-3", testStoreFileA+".bin", block)
}

/* --------------------------------------------------------------------------
   Links
   -------------------------------------------------------------------------- */

// A link where the session's folder belongs is removed as the one entry it is.
// Nothing is staged through it, and what it pointed at is left alone.
func TestSessionAttachmentStore_ALinkInPlaceOfTheSessionFolderIsNotFollowed(t *testing.T) {
	store, cacheDir, _ := newTestAttachmentStore(t)
	outside, untouched := outsideTestDir(t)
	if err := os.MkdirAll(testStoreDir(cacheDir), 0o700); err != nil {
		t.Fatal(err)
	}
	sessionDir := testSessionDir(cacheDir, testStoreSession)
	plantTestDirLink(t, sessionDir, outside)

	path := stageTestOriginal(t, store, testStoreSession, testStoreFileA+".txt", []byte("the original"))
	untouched()
	info, err := os.Lstat(sessionDir)
	if err != nil || !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 {
		t.Fatalf("the session's folder is %v (%v), want a real folder", info.Mode(), err)
	}
	if filepath.Dir(path) != sessionDir {
		t.Fatalf("staged at %q", path)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "the original" {
		t.Fatalf("the staged file holds %q (%v)", got, err)
	}
}

// A link where the store itself belongs leads nowhere: nothing is staged, and
// nothing is deleted, at what it points to.
func TestSessionAttachmentStore_ALinkInPlaceOfTheStoreIsNotFollowed(t *testing.T) {
	store, cacheDir, _ := newTestAttachmentStore(t)
	outside, untouched := outsideTestDir(t)
	if err := os.MkdirAll(filepath.Dir(testStoreDir(cacheDir)), 0o700); err != nil {
		t.Fatal(err)
	}
	plantTestDirLink(t, testStoreDir(cacheDir), outside)

	if path, err := tryStageTestOriginal(store, testStoreSession, testStoreFileA+".txt", []byte("the original")); err == nil {
		// Staged all the same is fine only when it went to a real folder.
		if info, lerr := os.Lstat(testStoreDir(cacheDir)); lerr != nil || info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
			t.Fatalf("staged through a link at %q", path)
		}
	}
	untouched()
	store.removeAll()
	store.removeSession(testStoreSession)
	store.sweep()
	store.removeStore()
	untouched()
}

// A link an agent made inside its folder is removed as the one entry it is,
// when the session ends and when the store is emptied: never descended.
func TestSessionAttachmentStore_CleanupNeverDescendsALink(t *testing.T) {
	for name, clean := range map[string]func(*sessionAttachmentStore){
		"the session ends":     func(s *sessionAttachmentStore) { s.removeSession(testStoreSession) },
		"the store is emptied": func(s *sessionAttachmentStore) { s.removeAll() },
		"the app is removed":   func(s *sessionAttachmentStore) { s.removeStore() },
	} {
		t.Run(name, func(t *testing.T) {
			store, cacheDir, _ := newTestAttachmentStore(t)
			outside, untouched := outsideTestDir(t)
			path := stageTestOriginal(t, store, testStoreSession, testStoreFileA+".txt", []byte("the original"))
			sessionDir := filepath.Dir(path)
			nested := filepath.Join(sessionDir, "unpacked", "deeper")
			if err := os.MkdirAll(nested, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(nested, "notes.txt"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			plantTestDirLink(t, filepath.Join(sessionDir, "link"), outside)
			plantTestDirLink(t, filepath.Join(nested, "link"), outside)
			// And one at the top of the store.
			plantTestDirLink(t, filepath.Join(testStoreDir(cacheDir), "stray"), outside)

			clean(store)
			mustNotExist(t, sessionDir)
			untouched()
		})
	}
}

// A symbolic link standing where an original's name belongs is neither read as
// the original nor written through.
func TestSessionAttachmentStore_ALinkInPlaceOfAFileIsNotFollowed(t *testing.T) {
	store, cacheDir, _ := newTestAttachmentStore(t)
	outside, untouched := outsideTestDir(t)
	sessionDir := testSessionDir(cacheDir, testStoreSession)
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	data := []byte("the person's own") // the very bytes the link points at
	link := filepath.Join(sessionDir, testStoreFileA+".txt")
	if err := os.Symlink(filepath.Join(outside, "keep.txt"), link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	path := stageTestOriginal(t, store, testStoreSession, testStoreFileA+".txt", data)
	if want := filepath.Join(sessionDir, testStoreFileA+"-2.txt"); path != want {
		t.Fatalf("staged at %q, want %q", path, want)
	}
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("the staged file is %v (%v)", info.Mode(), err)
	}
	untouched()
}

/* --------------------------------------------------------------------------
   When it is emptied
   -------------------------------------------------------------------------- */

// The end of a session removes its folder and ends the transfers still on
// their way to it. Another session's files stay.
func TestSessionAttachmentStore_TheEndOfASessionRemovesItsFolder(t *testing.T) {
	store, cacheDir, _ := newTestAttachmentStore(t)
	mine := stageTestOriginal(t, store, testStoreSession, testStoreFileA+".txt", []byte("mine"))
	theirs := stageTestOriginal(t, store, "session-store-2", testStoreFileA+".txt", []byte("theirs"))
	data := []byte("still on its way")
	before := store.token()
	underWay, _, err := store.begin(testStoreSession, testOriginal(testStoreFileB+".txt", data), before)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := underWay.Write(data[:5]); err != nil {
		t.Fatal(err)
	}

	store.removeSession(testStoreSession)

	// The transfer takes no more bytes and is never moved into place.
	if _, err := underWay.Write(data[5:]); !errors.Is(err, errSessionAttachmentSessionEnded) {
		t.Fatalf("a transfer went on after its session ended: %v", err)
	}
	if path, err := underWay.commit(); !errors.Is(err, errSessionAttachmentSessionEnded) || path != "" {
		t.Fatalf("a transfer was committed after its session ended: %q, %v", path, err)
	}
	mustNotExist(t, mine)
	mustNotExist(t, testSessionDir(cacheDir, testStoreSession))
	if got, err := os.ReadFile(theirs); err != nil || string(got) != "theirs" {
		t.Fatalf("another session's file: %q, %v", got, err)
	}

	// A request made before the session ended stages nothing after it, however
	// long its answer took. A session of the same id that starts anew does.
	if _, _, err := store.begin(testStoreSession, testOriginal(testStoreFileC+".txt", data), before); !errors.Is(err, errSessionAttachmentSessionEnded) {
		t.Fatalf("a request from before the end was staged: %v", err)
	}
	mustNotExist(t, testSessionDir(cacheDir, testStoreSession))
	again := stageTestOriginal(t, store, testStoreSession, testStoreFileC+".txt", data)
	if got, err := os.ReadFile(again); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("the new session's file: %q, %v", got, err)
	}
}

// The end of a session nothing was staged for touches no file at all.
func TestSessionAttachmentStore_ASessionWithoutFilesCostsNothing(t *testing.T) {
	store, cacheDir, _ := newTestAttachmentStore(t)
	store.removeSession(testStoreSession)
	store.sweep()
	store.removeAll()
	mustNotExist(t, cacheDir)
}

// A file another program holds open never delays the end of a session: what
// cannot go now goes at a later sweep.
func TestSessionAttachmentStore_AFileHeldOpenNeverDelaysTheEndOfASession(t *testing.T) {
	store, cacheDir, _ := newTestAttachmentStore(t)
	held := stageTestOriginal(t, store, testStoreSession, testStoreFileA+".txt", []byte("held open"))
	free := stageTestOriginal(t, store, testStoreSession, testStoreFileB+".txt", []byte("free"))
	viewer, err := os.Open(held)
	if err != nil {
		t.Fatal(err)
	}
	defer viewer.Close()

	done := make(chan struct{})
	go func() {
		store.removeSession(testStoreSession)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the end of the session waited for the file")
	}
	mustNotExist(t, free)

	sessionDir := testSessionDir(cacheDir, testStoreSession)
	if runtime.GOOS == "windows" {
		// Windows does not remove a file another program holds open.
		if _, err := os.Stat(held); err != nil {
			t.Fatalf("the held file: %v", err)
		}
		store.sweep()
		if _, err := os.Stat(held); err != nil {
			t.Fatalf("the held file after a sweep: %v", err)
		}
		// Meanwhile the app goes on staging for other sessions.
		stageTestOriginal(t, store, "session-store-2", testStoreFileA+".txt", []byte("another"))
	}
	if err := viewer.Close(); err != nil {
		t.Fatal(err)
	}
	store.sweep()
	mustNotExist(t, sessionDir)
}

// A file an agent made read-only goes like any other.
func TestSessionAttachmentStore_RemovesAReadOnlyFile(t *testing.T) {
	store, cacheDir, _ := newTestAttachmentStore(t)
	path := stageTestOriginal(t, store, testStoreSession, testStoreFileA+".txt", []byte("read-only"))
	if err := os.Chmod(path, 0o400); err != nil {
		t.Fatal(err)
	}
	store.removeSession(testStoreSession)
	mustNotExist(t, testSessionDir(cacheDir, testStoreSession))
}

// The start of the app clears what an earlier run left: staged files, the
// downloads it was interrupted in and whatever else stands in the store.
// Nothing staged after the start is ever taken for such a leftover.
func TestSessionAttachmentStore_TheStartOfTheAppClearsWhatACrashLeft(t *testing.T) {
	earlier, cacheDir, _ := newTestAttachmentStore(t)
	left := stageTestOriginal(t, earlier, "session-of-the-earlier-run", testStoreFileA+".pdf", []byte("left behind"))
	leftDir := filepath.Dir(left)
	interrupted, _, err := earlier.begin("session-of-the-earlier-run", testOriginal(testStoreFileB+".pdf", []byte("half")), earlier.token())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := interrupted.Write([]byte("ha")); err != nil {
		t.Fatal(err)
	}
	// The earlier run ends here, without a word: its file handle goes with it.
	if err := interrupted.closeFile(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(leftDir, "unpacked", "deeper"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(leftDir, "unpacked", "deeper", "notes.txt"), []byte("x"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(testStoreDir(cacheDir), "stray.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	store := newSessionAttachmentStore(func() (string, error) { return cacheDir, nil }, time.Now)
	before := store.token()
	store.removeAllSoon()
	// Asked for the moment the app is up: staged after the clearing, and kept.
	fresh := stageTestOriginal(t, store, testStoreSession, testStoreFileA+".pdf", []byte("fresh"))

	mustNotExist(t, leftDir)
	mustNotExist(t, filepath.Join(testStoreDir(cacheDir), "stray.txt"))
	if got, err := os.ReadFile(fresh); err != nil || string(got) != "fresh" {
		t.Fatalf("the file staged after the start: %q, %v", got, err)
	}
	if names := listTestDir(t, testStoreDir(cacheDir)); len(names) != 2 {
		t.Fatalf("the store holds %v, want the .gitignore and one session", names)
	}
	// A transfer asked for before the store was emptied stages nothing after it.
	if _, _, err := store.begin("session-x", testOriginal(testStoreFileA+".pdf", []byte("late")), before); !errors.Is(err, errSessionAttachmentSessionEnded) {
		t.Fatalf("a request from before the clearing was staged: %v", err)
	}
}

// Emptying the store (the computer was deregistered) ends every transfer
// under way and removes every session's files.
func TestSessionAttachmentStore_EmptyingEndsEveryTransfer(t *testing.T) {
	store, cacheDir, _ := newTestAttachmentStore(t)
	stageTestOriginal(t, store, "session-1", testStoreFileA+".txt", []byte("one"))
	stageTestOriginal(t, store, "session-2", testStoreFileA+".txt", []byte("two"))
	data := []byte("on its way")
	underWay, _, err := store.begin("session-3", testOriginal(testStoreFileA+".txt", data), store.token())
	if err != nil {
		t.Fatal(err)
	}

	store.removeAll()

	if _, err := underWay.Write(data); !errors.Is(err, errSessionAttachmentSessionEnded) {
		t.Fatalf("a transfer went on after the store was emptied: %v", err)
	}
	if _, err := underWay.commit(); !errors.Is(err, errSessionAttachmentSessionEnded) {
		t.Fatalf("a transfer was committed after the store was emptied: %v", err)
	}
	store.sweep()
	if names := listTestDir(t, testStoreDir(cacheDir)); len(names) != 1 || names[0] != ".gitignore" {
		t.Fatalf("the emptied store holds %v", names)
	}
}

// The recurring sweep removes what is older than a day and what an
// interrupted download left, and nothing else.
func TestSessionAttachmentStore_SweepRemovesWhatIsOldAndWhatAnInterruptionLeft(t *testing.T) {
	if sessionAttachmentStagedMaxAge != 24*time.Hour || sessionAttachmentCleanupEvery != 10*time.Minute {
		t.Fatalf("a staged file lives %v and cleanup runs every %v", sessionAttachmentStagedMaxAge, sessionAttachmentCleanupEvery)
	}
	store, cacheDir, clock := newTestAttachmentStore(t)
	start := clock.Now()
	old := stageTestOriginal(t, store, "session-old", testStoreFileA+".txt", []byte("old"))
	oldInLive := stageTestOriginal(t, store, "session-live", testStoreFileA+".txt", []byte("old in a live session"))
	recent := stageTestOriginal(t, store, "session-live", testStoreFileB+".txt", []byte("recent"))
	reused := stageTestOriginal(t, store, "session-live", testStoreFileC+".txt", []byte("reused"))
	liveDir := filepath.Dir(recent)
	at := func(path string, when time.Time) {
		t.Helper()
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{old, oldInLive, reused} {
		at(path, start)
	}
	at(recent, start.Add(23*time.Hour))
	// What an interruption left, and a download that is under way right now.
	stale := filepath.Join(liveDir, ".incoming-0123456789abcdef")
	if err := os.WriteFile(stale, []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	underWay, _, err := store.begin("session-live", testOriginal("sa_"+strings.Repeat("d", 32)+".txt", []byte("under way")), store.token())
	if err != nil {
		t.Fatal(err)
	}
	defer underWay.abort()

	// Twenty hours on the agent is handed one file again: its day starts anew.
	clock.Add(20 * time.Hour)
	if again := stageTestOriginal(t, store, "session-live", testStoreFileC+".txt", []byte("reused")); again != reused {
		t.Fatalf("the intact copy was not reused: %q", again)
	}
	store.sweep()
	for _, path := range []string{old, oldInLive, recent, reused} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("a file younger than a day was removed: %v", err)
		}
	}
	mustNotExist(t, stale)

	clock.Add(4*time.Hour + time.Minute) // a day and a minute after the start
	store.sweep()
	mustNotExist(t, old)
	mustNotExist(t, filepath.Dir(old)) // the folder that emptied goes too
	mustNotExist(t, oldInLive)
	for _, path := range []string{recent, reused, filepath.Join(liveDir, underWay.tempName)} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("the sweep removed what it should keep: %v", err)
		}
	}
	if _, err := os.Stat(filepath.Join(testStoreDir(cacheDir), ".gitignore")); err != nil {
		t.Fatalf("the sweep removed the .gitignore: %v", err)
	}
}

// The uninstall takes the store away with everything in it, and nothing else.
func TestSessionAttachmentStore_TheUninstallTakesTheStoreAway(t *testing.T) {
	store, cacheDir, _ := newTestAttachmentStore(t)
	if store.removeStore() {
		t.Fatal("a store that was never made was reported removed")
	}
	stageTestOriginal(t, store, testStoreSession, testStoreFileA+".txt", []byte("staged"))
	neighbour := filepath.Join(cacheDir, "SomeOtherApp")
	if err := os.MkdirAll(neighbour, 0o700); err != nil {
		t.Fatal(err)
	}
	if !store.removeStore() {
		t.Fatal("the store was not reported removed")
	}
	mustNotExist(t, filepath.Dir(testStoreDir(cacheDir)))
	if _, err := os.Stat(neighbour); err != nil {
		t.Fatalf("another app's cache folder: %v", err)
	}

	// Something else in the channel's folder keeps that folder.
	stageTestOriginal(t, store, testStoreSession, testStoreFileA+".txt", []byte("staged"))
	other := filepath.Join(filepath.Dir(testStoreDir(cacheDir)), "other.txt")
	if err := os.WriteFile(other, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	store.removeStore()
	mustNotExist(t, testStoreDir(cacheDir))
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("a file that is not the store's was removed: %v", err)
	}
}

// The end of a session reaches the store through the one point every manager
// passes, and never waits for it.
func TestReleaseLedgerSession_RemovesTheSessionsStagedFiles(t *testing.T) {
	store := appSessionAttachmentStore()
	const session = "session-released-through-the-ledger"
	path := stageTestOriginal(t, store, session, testStoreFileA+".txt", []byte("staged"))
	t.Cleanup(func() { store.removeSession(session) })

	releaseLedgerSession(session)

	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := os.Lstat(filepath.Dir(path)); errors.Is(err, fs.ErrNotExist) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the session's folder is still there")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
