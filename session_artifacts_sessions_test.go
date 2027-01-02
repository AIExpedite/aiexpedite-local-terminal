package main

import (
	"maps"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// Every kind of session uploads what it wrote in the folder it was started in, and
// its ended frame says so. Nothing is uploaded when it remembered no folder, so a
// kind that forgets to would lose its files without a word.
func TestEveryKindOfSessionUploadsWhatItWroteWhereItStarted(t *testing.T) {
	installArgvRecorders(t, "claude", "codex", "grok", "agy")
	enableTestGrokLogin(t)
	// The CLI writes its arguments to this file, in the folder it runs in.
	t.Setenv(mockArgvLogEnv, "shot.png")
	t.Chdir(t.TempDir())
	cfg := permCfg(true)
	cfg.EnableFileUpload, cfg.StorageBucket = true, "b"
	kinds := map[string]func(id, cwd string, publish PublishFunc) error{
		"one turn on pipes": func(id, cwd string, publish PublishFunc) error {
			return NewSessionManager(cfg).StartSession(id, "codex", []string{"exec", "draw"}, cwd, "ws", "uid", 30000, false, publish)
		},
		"Claude Code": func(id, cwd string, publish PublishFunc) error {
			return NewClaudeNativeManager(cfg).Start(id, cwd, nil, "", "ws", "uid", publish, nil)
		},
		"Codex": func(id, cwd string, publish PublishFunc) error {
			return NewCodexAppServerManager(cfg).Start(id, cwd, nil, "ws", "uid", publish)
		},
		"Grok Build": func(id, cwd string, publish PublishFunc) error {
			return NewGrokACPManager(cfg).Start(id, cwd, nil, "ws", "uid", ACPStartOptions{}, publish)
		},
	}
	if runtime.GOOS != "windows" {
		kinds["a terminal"] = func(id, cwd string, publish PublishFunc) error {
			return NewSessionManager(cfg).StartSessionResumingWithPermission(id, "agy", []string{"draw"}, cwd, "ws", "uid", 30000, true, "", permissionModeFullAuto, publish)
		}
	}
	for kind, start := range kinds {
		t.Run(kind, func(t *testing.T) {
			bucket, cwd := newFakeBucket(t), tempRootDir(t)
			ended := make(chan resultMsg, 64)

			if err := start("s-upload", cwd, func(r resultMsg) {
				if len(r.Files) > 0 {
					ended <- r
				}
			}); err != nil {
				t.Fatal(err)
			}

			select {
			case r := <-ended:
				if stored := bucket.stored(); len(stored) != 1 || stored["shot.png"] == "" || filepath.Base(r.Files[0].Path) != "shot.png" {
					t.Fatalf("stored %v, reported %+v", maps.Keys(stored), r.Files)
				}
			case <-time.After(60 * time.Second):
				t.Fatalf("no frame named a file; stored %q", bucket.stored())
			}
		})
	}
}
