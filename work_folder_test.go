package main

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// startedIn is the folder of a session that starts in dir now.
func startedIn(t *testing.T, dir string) workFolder {
	t.Helper()
	folder, err := openWorkFolder(dir)
	if err != nil {
		t.Fatal(err)
	}
	return folder
}

// folderSwaps is every way another folder comes to be at the path a session was
// started at: each gets work, the session's folder, and elsewhere, a folder that
// holds one of the same name.
var folderSwaps = map[string]func(t *testing.T, work, elsewhere string){
	"a link in its place": func(t *testing.T, work, elsewhere string) {
		mustRename(t, work, work+".kept")
		makeAbsDirLink(t, work, filepath.Join(elsewhere, filepath.Base(work)))
	},
	"a link above it": func(t *testing.T, work, elsewhere string) {
		mustRename(t, filepath.Dir(work), filepath.Dir(work)+".kept")
		makeAbsDirLink(t, filepath.Dir(work), elsewhere)
	},
	"another folder in its place": func(t *testing.T, work, elsewhere string) {
		mustRename(t, work, work+".kept")
		mustRename(t, filepath.Join(elsewhere, filepath.Base(work)), work)
	},
	"nothing in its place": func(t *testing.T, work, _ string) {
		mustRename(t, work, work+".kept")
	},
}

// A path that goes through a link, or ends at one, is the folder it leads to, by that
// folder's own path: then holding it holds everything its path goes through.
func TestAWorkFolderIsFoundThroughALink(t *testing.T) {
	work, elsewhere := swappableFolder(t)
	real, err := realDirPath(work)
	if err != nil {
		t.Fatal(err)
	}
	for name, link := range map[string]struct{ at, to, path string }{
		"above it": {at: work + "-above", to: filepath.Dir(work), path: filepath.Join(work+"-above", filepath.Base(work))},
		"to it":    {at: work + "-link", to: work, path: work + "-link"},
	} {
		t.Run(name, func(t *testing.T) {
			makeAbsDirLink(t, link.at, link.to)
			folder := startedIn(t, link.path)
			if folder.path != real {
				t.Errorf("path = %s, want the folder's own, %s", folder.path, real)
			}
			// Where the link leads later is nothing to the folder.
			if err := os.Remove(link.at); err != nil {
				t.Fatal(err)
			}
			makeAbsDirLink(t, link.at, elsewhere)
			if err := folder.check(); err != nil {
				t.Error(err)
			}
		})
	}
}

func mustRename(t *testing.T, from, to string) {
	t.Helper()
	if err := os.Rename(from, to); err != nil {
		t.Fatal(err)
	}
}

// swappableFolder is a folder to start a session in, and another tree with a folder
// of the same name.
func swappableFolder(t *testing.T) (work, elsewhere string) {
	t.Helper()
	root := tempRootDir(t)
	work, elsewhere = filepath.Join(root, "repos", "app"), filepath.Join(root, "elsewhere")
	for _, dir := range []string{work, filepath.Join(elsewhere, "app")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return work, elsewhere
}

// oneShotAgents starts a session of each agent that runs a process per turn, and
// sends it a turn. Every stub writes ran.log in the folder it runs in.
var oneShotAgents = map[string]func(t *testing.T, cwd string) (send func(PublishFunc) error){
	"Antigravity": func(t *testing.T, cwd string) func(PublishFunc) error {
		pinAntigravityCapabilityOK(t)
		helperMockAgyOnPath(t, mockAgyArgvMode)
		t.Setenv(mockAgyArgvLogEnv, "ran.log")
		m := NewAntigravityNativeManager(nil)
		if err := m.Start("s-folder", cwd, "ws", "uid", "", nil, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = m.End("s-folder") })
		return func(publish PublishFunc) error { return m.Send("s-folder", "hello", publish, 20*time.Second) }
	},
	"OpenCode": func(t *testing.T, cwd string) func(PublishFunc) error {
		installOpenCodeStub(t)
		t.Setenv("OPENCODE_STUB_ARGV_LOG", "ran.log")
		m := NewOpenCodeNativeManager()
		if err := m.Start("s-folder", cwd, "ws", "uid", "", nil, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = m.End("s-folder") })
		return func(publish PublishFunc) error { return m.Send("s-folder", "hello", publish, 20*time.Second) }
	},
	"Muse Code": func(t *testing.T, cwd string) func(PublishFunc) error {
		m := installMuseCodeStub(t)
		t.Setenv("OPENCODE_STUB_ARGV_LOG", "ran.log")
		if err := m.Start("s-folder", cwd, "ws", "uid", "", nil, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = m.End("s-folder") })
		return func(publish PublishFunc) error { return m.Send("s-folder", "hello", publish, 20*time.Second) }
	},
}

// An agent that starts a process per turn runs every turn in the folder its session
// was started in. Another folder at that path gets no turn, and the person is told
// what happened. Once the folder is back, so is the session.
func TestOneShotTurnsRunOnlyInTheFolderTheSessionStartedIn(t *testing.T) {
	for agent, start := range oneShotAgents {
		for swap, swapFolder := range folderSwaps {
			t.Run(agent+", "+swap, func(t *testing.T) {
				work, elsewhere := swappableFolder(t)
				send := start(t, work)
				// Between turns nothing holds the folder, so this works on Windows too.
				swapFolder(t, work, elsewhere)

				var said []string
				err := send(func(r resultMsg) {
					if r.Status == "error" {
						said = append(said, r.Output)
					}
				})

				if err == nil || len(said) != 1 || !strings.Contains(said[0], "no longer the folder this session was started in") {
					t.Fatalf("the turn answered %v and said %q", err, said)
				}
				_ = filepath.WalkDir(filepath.Dir(elsewhere), func(path string, d os.DirEntry, _ error) error {
					if d != nil && d.Name() == "ran.log" {
						t.Errorf("the agent ran in %s", filepath.Dir(path))
					}
					return nil
				})
			})
		}
		t.Run(agent+", the folder is moved away and back", func(t *testing.T) {
			work, _ := swappableFolder(t)
			send := start(t, work)
			mustRename(t, work, work+".kept")
			mustRename(t, work+".kept", work)

			_ = send(func(resultMsg) {})

			if _, err := os.Stat(filepath.Join(work, "ran.log")); err != nil {
				t.Fatalf("the turn did not run in the session's folder: %v", err)
			}
		})
	}
}

// The look right before a process starts is its own: the turn looked at the folder
// long before, and only Windows can keep it in place meanwhile.
func TestAProcessStartsOnlyInTheFolderItIsFor(t *testing.T) {
	for swap, swapFolder := range folderSwaps {
		t.Run(swap, func(t *testing.T) {
			work, elsewhere := swappableFolder(t)
			folder := startedIn(t, work)
			swapFolder(t, work, elsewhere)
			cmd := exec.Command(os.Args[0], "-test.run=^$")

			err := folder.start(cmd)

			if err == nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
			var replaced *workFolderReplacedError
			if !errors.As(err, &replaced) || cmd.Process != nil {
				t.Fatalf("start = %v, process %v", err, cmd.Process)
			}
		})
	}
}

// An agent that runs a process per turn holds the session's folder until the turn
// ends (work_folder_windows.go says why), so every function that runs one does.
func TestATurnHoldsItsFolder(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	turns := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range parsed.Decls {
			for name, body := range namedBodies(decl) {
				var hold, letGo, run token.Pos
				ast.Inspect(body, func(n ast.Node) bool {
					switch n := n.(type) {
					case *ast.DeferStmt:
						if fun, ok := n.Call.Fun.(*ast.Ident); ok && fun.Name == "letGo" {
							letGo = n.Pos()
						}
					case *ast.CallExpr:
						if fun, ok := n.Fun.(*ast.SelectorExpr); ok && fun.Sel.Name == "hold" {
							hold = n.Pos()
						} else if ok && fun.Sel.Name == "runOneShot" && !run.IsValid() {
							run = n.Pos()
						}
					}
					return true
				})
				if !run.IsValid() {
					continue
				}
				if turns++; !hold.IsValid() || letGo < hold || run < letGo {
					t.Errorf("%s: %s runs a turn without holding the session's folder", file, name)
				}
			}
		}
	}
	if turns != len(oneShotAgents) {
		t.Errorf("%d functions run turns, for %d agents", turns, len(oneShotAgents))
	}
}

// An agent that keeps one process for all turns is told by a frame which folder a
// conversation works in. That it is inside the session's own says nothing once
// another folder is at that path. Every other frame still reaches the agent.
func TestAConversationOpensOnlyInTheFolderTheSessionStartedIn(t *testing.T) {
	open := map[string]func(cwd string) string{
		"new": func(cwd string) string {
			return `"method":"session/new","params":{"cwd":` + strconv.Quote(cwd) + `,"mcpServers":[]}`
		},
		"load": func(cwd string) string {
			return `"method":"session/load","params":{"sessionId":"s","cwd":` + strconv.Quote(cwd) + `,"mcpServers":[]}`
		},
		"resume": func(cwd string) string {
			return `"method":"session/resume","params":{"sessionId":"s","cwd":` + strconv.Quote(cwd) + `}`
		},
	}
	for _, profile := range []*acpAgentProfile{grokACPProfile, openCodeACPProfile, antigravityACPProfile, museCodeMSPProfile} {
		frames := open
		if profile == museCodeMSPProfile {
			frames = map[string]func(cwd string) string{
				"start": func(cwd string) string {
					return `"method":"session/start","params":{"commandId":"01a1dc92-0000-7000-8000-000000000001","workspaceRoot":` + strconv.Quote(cwd) + `,"approvalMode":"promptUnmatched"}`
				},
				"resume": func(string) string {
					return `"method":"session/resume","params":{"commandId":"01a1dc92-0000-7000-8000-000000000001","sessionId":"` + mspTestSession + `"}`
				},
			}
		}
		for name, params := range frames {
			for swap, swapFolder := range folderSwaps {
				t.Run(profile.noun+" "+name+", "+swap, func(t *testing.T) {
					work, elsewhere := swappableFolder(t)
					child := newFakeJSONRPCChild(t)
					t.Cleanup(func() { child.exit(); _ = child.stdinW.Close() })
					m := newACPManager(nil, profile)
					s := &ACPSession{ID: "s", Stdin: child.stdinW, status: "running", ranIn: startedIn(t, work)}
					if profile.fenceFrames {
						s.fence = newACPClientFence(profile)
					}
					m.sessions["s"] = s
					frame := `{"jsonrpc":"2.0","id":1,` + params(work) + `}`
					swapFolder(t, work, elsewhere)

					err := m.Send("s", frame)

					if err == nil || (swap != "nothing in its place" && !strings.Contains(err.Error(), "no longer the folder this session was started in")) {
						t.Fatalf("Send = %v", err)
					}
					if profile != museCodeMSPProfile {
						if err := m.Send("s", `{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"s"}}`); err != nil {
							t.Errorf("a cancel was refused too: %v", err)
						}
						waitForLive(t, "the cancel", func() bool { return len(child.framesWithMethod("session/cancel")) == 1 })
					}
					if method := "session/" + name; len(child.framesWithMethod(method)) != 0 {
						t.Errorf("%s reached the agent", method)
					}
				})
			}
		}
	}
}
