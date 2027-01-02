package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"cloud.google.com/go/storage"
	"google.golang.org/api/option"
)

// fakeBucket stands in for Cloud Storage. It keeps what was uploaded to the end, by
// the object's file name.
type fakeBucket struct {
	mu      sync.Mutex
	objects map[string]string
	client  *storage.Client
}

// newFakeBucket is the storage every upload of this test goes to.
func newFakeBucket(t *testing.T) *fakeBucket {
	t.Helper()
	b := &fakeBucket{objects: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || r.Method != http.MethodPost || r.URL.Query().Get("uploadType") != "multipart" {
			t.Errorf("unexpected storage request: %s %s (%v)", r.Method, r.URL, err)
			http.Error(w, "unexpected", http.StatusBadRequest)
			return
		}
		parts := multipart.NewReader(r.Body, params["boundary"])
		var object struct{ Name string }
		var content []byte
		meta, err := parts.NextPart()
		if err == nil {
			err = json.NewDecoder(meta).Decode(&object)
		}
		if err == nil {
			var media *multipart.Part
			if media, err = parts.NextPart(); err == nil {
				content, err = io.ReadAll(media)
			}
		}
		if err == nil {
			_, err = parts.NextPart()
		}
		if !errors.Is(err, io.EOF) {
			// An upload that was abandoned half way.
			http.Error(w, "incomplete", http.StatusBadRequest)
			return
		}
		b.mu.Lock()
		b.objects[path.Base(object.Name)] = string(content)
		b.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"name": object.Name, "size": fmt.Sprint(len(content))})
	}))
	client, err := storage.NewClient(context.Background(), option.WithEndpoint(srv.URL+"/storage/v1/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	b.client = client
	globalStorageClientLock.Lock()
	before := globalStorageClient
	globalStorageClient = client
	globalStorageClientLock.Unlock()
	t.Cleanup(func() {
		globalStorageClientLock.Lock()
		globalStorageClient = before
		globalStorageClientLock.Unlock()
		_ = client.Close()
		srv.Close()
	})
	return b
}

// The person's own Google login is on this computer for their work. An upload
// without a registration to sign in with fails; it does not go out as them.
func TestUploadsNeverUseThePersonsGoogleLogin(t *testing.T) {
	login := filepath.Join(t.TempDir(), "login.json")
	if err := os.WriteFile(login, []byte(`{"type":"authorized_user","client_id":"c","client_secret":"s","refresh_token":"r"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", login)

	globalStorageClientLock.Lock()
	client, config := globalStorageClient, globalStorageConfig
	globalStorageClient = nil
	globalStorageClientLock.Unlock()
	t.Cleanup(func() {
		globalStorageClientLock.Lock()
		globalStorageClient, globalStorageConfig = client, config
		globalStorageClientLock.Unlock()
	})

	for name, cfg := range map[string]*Config{
		"no configuration":       nil,
		"not registered":         {},
		"half of a registration": {AgentID: "a", CommandSecret: "s", TokenEndpoint: "https://example.invalid"},
	} {
		SetStorageConfig(cfg)
		if got, err := GetStorageClient(context.Background()); err == nil || got != nil {
			t.Errorf("%s: a client was made", name)
		}
	}
}

func (b *fakeBucket) stored() map[string]string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return maps.Clone(b.objects)
}

// What is uploaded is what the scan found. Whatever a process that works in the
// folder puts in its place before the upload opens it is not.
func TestOnlyWhatTheScanFoundIsUploaded(t *testing.T) {
	type tree struct{ work, outside string }
	shot := func(tr tree) string { return filepath.Join(tr.work, "shots", "shot.png") }
	cases := map[string]struct {
		swap func(t *testing.T, tr tree)
		// refused is the reason; "" when the file the scan found is still uploaded.
		refused string
	}{
		"nothing changed": {func(*testing.T, tree) {}, ""},
		"its folder became a link": {func(t *testing.T, tr tree) {
			mustRename(t, filepath.Dir(shot(tr)), filepath.Join(tr.work, "kept"))
			makeAbsDirLink(t, filepath.Dir(shot(tr)), filepath.Join(tr.outside, "shots"))
		}, "shots is a symlink or junction"},
		"the file became a symlink": {func(t *testing.T, tr tree) {
			mustRename(t, shot(tr), shot(tr)+".kept")
			if err := os.Symlink(filepath.Join(tr.outside, "shots", "shot.png"), shot(tr)); err != nil {
				t.Skipf("no symlinks here: %v", err)
			}
		}, "shot.png is a symlink or junction"},
		"the file became a second name of one outside": {func(t *testing.T, tr tree) {
			mustRename(t, shot(tr), shot(tr)+".kept")
			if err := os.Link(filepath.Join(tr.outside, "shots", "shot.png"), shot(tr)); err != nil {
				t.Fatal(err)
			}
		}, "shot.png has more than one name"},
		"an older file took its place": {func(t *testing.T, tr tree) {
			mustRename(t, filepath.Join(tr.work, "old.png"), shot(tr))
		}, "shot.png was last changed before this run started"},
		"the whole folder was replaced": {func(t *testing.T, tr tree) {
			mustRename(t, tr.work, tr.work+".kept")
			makeAbsDirLink(t, tr.work, tr.outside)
		}, ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			root, start := tempRootDir(t), time.Now()
			tr := tree{filepath.Join(root, "work"), filepath.Join(root, "outside")}
			writeFileAt(t, shot(tr), "what the run drew", start.Add(freshOffset))
			writeFileAt(t, filepath.Join(tr.work, "other.png"), "another one", start.Add(freshOffset))
			writeFileAt(t, filepath.Join(tr.work, "old.png"), "from last week", start.Add(-7*24*time.Hour))
			writeFileAt(t, filepath.Join(tr.outside, "shots", "shot.png"), "private", start.Add(freshOffset))
			bucket := newFakeBucket(t)
			found, refusal := scanOutputFilesSince(context.Background(), folderNow(tr.work), start)
			if refusal != "" || len(found.paths) != 2 {
				t.Fatalf("the scan found %q (%s)", found.paths, refusal)
			}
			defer found.Close()

			tc.swap(t, tr)
			got := uploadArtifacts(context.Background(), bucket.client, "b", found, "ws", "exec", slog.New(slog.DiscardHandler), nil)

			want := map[string]string{"other.png": "another one", "shot.png": "what the run drew"}
			if tc.refused != "" {
				delete(want, "shot.png")
				if len(got.Failed) != 1 || !got.Failed[0].refused || got.Failed[0].File != shot(tr) || !strings.Contains(got.Failed[0].Error, tc.refused) {
					t.Errorf("failed = %+v, want %q", got.Failed, tc.refused)
				}
			}
			if stored := bucket.stored(); !maps.Equal(stored, want) || len(got.Successful) != len(want) {
				t.Errorf("stored %q and reported %+v, want %q", stored, got.Successful, want)
			}
		})
	}
}

// A file that cannot be read to its end, or that has grown past the limit by then,
// is not stored: not even the part that was read.
func TestAnUploadIsStoredWholeOrNotAtAll(t *testing.T) {
	limit := maxUploadFileSize
	maxUploadFileSize = 1000
	t.Cleanup(func() { maxUploadFileSize = limit })
	for name, tc := range map[string]struct {
		file io.Reader
		want string
	}{
		"as long as may be":    {strings.NewReader(strings.Repeat("x", 1000)), ""},
		"longer than that":     {strings.NewReader(strings.Repeat("x", 1_000_000)), "file too large: 1001 bytes (max 1000)"},
		"unreadable half way":  {io.MultiReader(strings.NewReader("half"), iotest.ErrReader(errors.New("disk gone"))), "disk gone"},
		"unreadable from here": {iotest.ErrReader(errors.New("disk gone")), "disk gone"},
	} {
		t.Run(name, func(t *testing.T) {
			bucket := newFakeBucket(t)

			size, err := storeObject(context.Background(), bucket.client.Bucket("b").Object("x.png"), "image/png", nil, tc.file)

			if tc.want == "" {
				if err != nil || size != 1000 || len(bucket.stored()["x.png"]) != 1000 {
					t.Fatalf("stored %d bytes: %v", size, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) || len(bucket.stored()) != 0 {
				t.Fatalf("err = %v, stored %q; want %q and nothing", err, bucket.stored(), tc.want)
			}
		})
	}
}

// A session's and a command's files are looked for in the folder the work was
// started in. Another folder at that path is not even looked into.
func TestNothingIsUploadedFromAFolderThatTookTheWorksPlace(t *testing.T) {
	cfg := &Config{EnableFileUpload: true, StorageBucket: "b"}
	cmd := commandMsg{ID: "c", WorkspaceID: "ws", ExecutionID: "exec"}
	collect := map[string]func(ranIn workFolder, start time.Time) (files []FileInfo, failed []UploadError){
		"session": func(ranIn workFolder, start time.Time) ([]FileInfo, []UploadError) {
			return collectSessionArtifacts(context.Background(), cfg, "s", "ws", ranIn, start)
		},
		"command": func(ranIn workFolder, start time.Time) ([]FileInfo, []UploadError) {
			// A program leaves its sender where it was started, by this path.
			setTrackedCwd(cwdScopeFor(cmd), ranIn.path)
			res := resultMsg{Status: "success"}
			uploadCommandArtifacts(cfg, cmd, ranIn, nil, start, &res)
			if res.Status != "success" {
				return nil, []UploadError{{Error: "the command's status became " + res.Status}}
			}
			return res.Files, res.UploadErrors
		},
	}
	resetTrackedCwds()
	t.Cleanup(resetTrackedCwds)
	swaps := maps.Clone(folderSwaps)
	swaps["nothing"] = func(*testing.T, string, string) {}
	for kind, collectFrom := range collect {
		for swap, swapFolder := range swaps {
			t.Run(kind+", "+swap, func(t *testing.T) {
				bucket := newFakeBucket(t)
				work, elsewhere := swappableFolder(t)
				start := time.Now()
				writeFileAt(t, filepath.Join(work, "shot.png"), "mine", start.Add(freshOffset))
				writeFileAt(t, filepath.Join(elsewhere, "app", "shot.png"), "private", start.Add(freshOffset))
				ranIn := folderNow(work)
				swapFolder(t, work, elsewhere)
				want := map[string]string{}
				if swap == "nothing" {
					want["shot.png"] = "mine"
				}

				var files []FileInfo
				var failed []UploadError
				out := captureStdout(t, func() { files, failed = collectFrom(ranIn, start) })

				if stored := bucket.stored(); !maps.Equal(stored, want) || len(files) != len(want) || len(failed) != 0 {
					t.Fatalf("stored %q, reported %+v and %+v; want %q\n%s", stored, files, failed, want, out)
				}
				if strings.Contains(swap, "another folder") && !strings.Contains(out, "it is no longer the folder the work was started in") {
					t.Errorf("the log does not say why:\n%s", out)
				}
			})
		}
	}
}

// A file that is refused says nothing about the command that ran, which keeps its
// own status. The reason goes out with its answer. A file that could not be sent
// does change the status, as it always has.
func TestARefusedUploadDoesNotFailTheCommand(t *testing.T) {
	resetTrackedCwds()
	t.Cleanup(resetTrackedCwds)
	cfg := &Config{EnableFileUpload: true, StorageBucket: "b"}
	limit := maxUploadFileSize
	maxUploadFileSize = 10
	t.Cleanup(func() { maxUploadFileSize = limit })
	for name, tc := range map[string]struct {
		files map[string]string
		want  string
	}{
		"one refused":             {map[string]string{"hard.png": ""}, "success"},
		"one refused, one sent":   {map[string]string{"hard.png": "", "ok.png": "fine"}, "success"},
		"one too large":           {map[string]string{"big.png": "more than ten bytes"}, "error"},
		"one too large, one sent": {map[string]string{"big.png": "more than ten bytes", "ok.png": "fine"}, "partial"},
	} {
		t.Run(name, func(t *testing.T) {
			newFakeBucket(t)
			root, start := tempRootDir(t), time.Now()
			dir := filepath.Join(root, "work")
			for _, file := range slices.Sorted(maps.Keys(tc.files)) {
				writeFileAt(t, filepath.Join(dir, file), tc.files[file], start.Add(freshOffset))
			}
			if _, ok := tc.files["hard.png"]; ok {
				if err := os.Link(filepath.Join(dir, "hard.png"), filepath.Join(root, "second name.png")); err != nil {
					t.Fatal(err)
				}
			}
			res := resultMsg{Status: "success"}

			uploadCommandArtifacts(cfg, commandMsg{ID: "c", WorkspaceID: "ws"}, folderNow(dir), nil, start, &res)

			if res.Status != tc.want || len(res.UploadErrors) != 1 {
				t.Fatalf("status %q with %+v, want %q and one reason", res.Status, res.UploadErrors, tc.want)
			}
		})
	}
}

// On the wire a refusal is an upload error like any other.
func TestARefusalGoesOutLikeAnyUploadError(t *testing.T) {
	raw, err := json.Marshal(UploadError{File: "shot.png", Error: "why", refused: true})
	if err != nil || !bytes.Equal(raw, []byte(`{"file":"shot.png","error":"why"}`)) {
		t.Fatalf("%s %v", raw, err)
	}
}
