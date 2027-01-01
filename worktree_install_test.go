package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shirou/gopsutil/v4/process"
)

// ─── a fake node ────────────────────────────────────────────────────────────

// fakeNode is how a fake `node` behaves. It is this test binary under that
// name, and reads this from a file beside it: npm's environment carries no
// variable that could say it.
type fakeNode struct {
	Version string
	// Mode is what `npm ci` does: "install" writes a node_modules, "nothing"
	// exits 0 without one, "fail" writes one and exits 7, "silent" writes one
	// and hangs, "chatty" does while printing, "wait" does until the release
	// file is there.
	Mode string
	// VersionHangs: `npm --version` never answers.
	VersionHangs bool
	// Child: start a program that outlives its parent unless it is killed too.
	Child bool
	// Workspace also gets a node_modules of its own.
	Workspace string
}

const (
	fakeNodeConfig  = "fake-node.json"
	fakeNodeCalls   = "fake-node-calls.jsonl"
	fakeNodeChild   = "fake-node-child.pid"
	fakeNodeRelease = "fake-node-release"
)

type fakeNodeCall struct {
	Args []string
	Env  []string
	Dir  string
}

// runFakeInstallNode is TestMain's first line: it answers true when this
// process was started as a fake node.
func runFakeInstallNode() bool {
	if strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") != "node" {
		return false
	}
	home := filepath.Dir(os.Args[0])
	if slices.Contains(os.Args, "sleep") {
		time.Sleep(time.Minute)
		return true
	}
	dir, _ := os.Getwd()
	call, _ := json.Marshal(fakeNodeCall{Args: os.Args[1:], Env: os.Environ(), Dir: dir})
	if f, err := os.OpenFile(filepath.Join(home, fakeNodeCalls), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		_, _ = f.Write(append(call, '\n'))
		_ = f.Close()
	}
	var fake fakeNode
	raw, _ := os.ReadFile(filepath.Join(home, fakeNodeConfig))
	_ = json.Unmarshal(raw, &fake)
	if slices.Contains(os.Args, "--version") {
		if fake.VersionHangs {
			time.Sleep(time.Minute)
		}
		fmt.Println(fake.Version)
		return true
	}
	if fake.Child {
		child := exec.Command(os.Args[0], "sleep")
		if child.Start() == nil {
			_ = os.WriteFile(filepath.Join(home, fakeNodeChild), []byte(strconv.Itoa(child.Process.Pid)), 0o600)
		}
	}
	if fake.Mode != "nothing" {
		lock, _ := os.ReadFile("package-lock.json")
		trees := []string{"node_modules"}
		if fake.Workspace != "" {
			trees = append(trees, filepath.Join(fake.Workspace, "node_modules"))
		}
		for _, tree := range trees {
			_ = os.RemoveAll(tree)
			_ = os.MkdirAll(filepath.Join(tree, "dep"), 0o755)
			_ = os.WriteFile(filepath.Join(tree, "dep", "index.js"), lock, 0o644)
		}
	}
	fmt.Println("started")
	switch fake.Mode {
	case "fail":
		os.Exit(7)
	case "silent":
		time.Sleep(time.Minute)
	case "chatty":
		for range 1200 {
			fmt.Println("still here")
			time.Sleep(50 * time.Millisecond)
		}
	case "wait":
		for range 1200 {
			if _, err := os.Stat(filepath.Join(home, fakeNodeRelease)); err == nil {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	return true
}

// fakeNodeInstall is a fake node with an npm beside it, first on PATH.
type fakeNodeInstall struct {
	Bin string
	CLI string
}

func newFakeNode(t *testing.T, base string, fake fakeNode) fakeNodeInstall {
	t.Helper()
	if fake.Version == "" {
		fake.Version = "10.8.3"
	}
	bin, modules, exe := filepath.Join(base, "bin"), filepath.Join(base, "lib", "node_modules"), "node"
	if runtime.GOOS == "windows" {
		bin, modules, exe = base, filepath.Join(base, "node_modules"), "node.exe"
	}
	own, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	node := filepath.Join(bin, exe)
	if os.Link(own, node) != nil {
		raw, err := os.ReadFile(own)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(node, raw, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cli := filepath.Join(modules, "npm", "bin", "npm-cli.js")
	wtWrite(t, cli, "")
	wtWrite(t, filepath.Join(modules, "npm", "package.json"), `{"name":"npm"}`)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	f := fakeNodeInstall{Bin: bin, CLI: cli}
	f.set(t, fake)
	return f
}

func (f fakeNodeInstall) set(t *testing.T, fake fakeNode) {
	t.Helper()
	if fake.Version == "" {
		fake.Version = "10.8.3"
	}
	raw, err := json.Marshal(fake)
	if err != nil {
		t.Fatal(err)
	}
	wtWrite(t, filepath.Join(f.Bin, fakeNodeConfig), string(raw))
}

func (f fakeNodeInstall) calls(t *testing.T) []fakeNodeCall {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.Bin, fakeNodeCalls))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var calls []fakeNodeCall
	for line := range strings.Lines(string(raw)) {
		var call fakeNodeCall
		if err := json.Unmarshal([]byte(line), &call); err != nil {
			t.Fatal(err)
		}
		calls = append(calls, call)
	}
	return calls
}

// installs is how many times npm ci ran.
func (f fakeNodeInstall) installs(t *testing.T) int {
	t.Helper()
	n := 0
	for _, call := range f.calls(t) {
		if slices.Contains(call.Args, "ci") {
			n++
		}
	}
	return n
}

// ─── the worktree fixture ───────────────────────────────────────────────────

const (
	plainManifest = `{"name":"demo","version":"1.0.0","dependencies":{"dep":"1.0.0"}}`
	plainLock     = `{"name":"demo","version":"1.0.0","lockfileVersion":3,"packages":{
		"":{"name":"demo","version":"1.0.0","dependencies":{"dep":"1.0.0"}},
		"node_modules/dep":{"version":"1.0.0","resolved":"https://registry.npmjs.org/dep/-/dep-1.0.0.tgz"}}}`
)

// lockWith is a lockfile with one more packages entry.
func lockWith(key, entry string) string {
	return fmt.Sprintf(`{"lockfileVersion":3,"packages":{"":{"name":"demo"},%q:%s}}`, key, entry)
}

type installFixture struct {
	wtFixture
	Worktree string
	Home     string
	Req      worktreeInstallDepsRequest
}

// newInstallFixture is a registered worktree holding an npm project, with a
// home directory and an npm cache of the test's own.
func newInstallFixture(t *testing.T) installFixture {
	t.Helper()
	fx := installFixture{wtFixture: newWorktreeFixture(t)}
	created, err := ensureWorktree(context.Background(), fx.ensureReq("feature/install"))
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	fx.Worktree = created.Path
	fx.Home = filepath.Join(fx.Base, "home")
	for name, dir := range map[string]string{
		"HOME": fx.Home, "USERPROFILE": fx.Home, "APPDATA": filepath.Join(fx.Home, "roaming"),
		"LOCALAPPDATA": filepath.Join(fx.Home, "local"), "npm_config_cache": filepath.Join(fx.Base, "npm-cache"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv(name, dir)
	}
	fx.write(t, "package.json", plainManifest)
	fx.write(t, "package-lock.json", plainLock)
	fx.Req = worktreeInstallDepsRequest{
		Root: fx.Root, MainRepo: fx.MainRepo, Path: fx.wtPath("demo"),
		Manager: "npm", Dir: "node_modules", Lockfile: "package-lock.json", Plan: worktreeDepsPlanNpmCI,
	}
	return fx
}

// reset puts the npm project back as newInstallFixture left it.
func (fx installFixture) reset(t *testing.T) {
	t.Helper()
	for _, name := range dirNames(t, fx.Worktree) {
		if name == ".git" || name == ".gitignore" {
			continue
		}
		if _, err := linkSafeRemoveAll(filepath.Join(fx.Worktree, name)); err != nil {
			t.Fatal(err)
		}
	}
	fx.write(t, "package.json", plainManifest)
	fx.write(t, "package-lock.json", plainLock)
}

func (fx installFixture) write(t *testing.T, name, body string) {
	t.Helper()
	wtWrite(t, filepath.Join(fx.Worktree, filepath.FromSlash(name)), body)
}

func (fx installFixture) install(t *testing.T) worktreeInstallDepsResult {
	t.Helper()
	res, err := installWorktreeDeps(context.Background(), fx.Req)
	if err != nil {
		t.Fatalf("installWorktreeDeps: %v", err)
	}
	return res
}

func (fx installFixture) nodeModules() string { return filepath.Join(fx.Worktree, "node_modules") }

// depsState is what an ensure would report for the install's spec.
func (fx installFixture) depsState(t *testing.T) string {
	t.Helper()
	wt, err := resolveWorktreePath(fx.Root, fx.Req.Path)
	if err != nil {
		t.Fatal(err)
	}
	reports, _ := reconcileDeps(wt, []worktreeDepsSpec{worktreeInstallSpec}, false)
	return reports[0].State
}

func requireInstalled(t *testing.T, res worktreeInstallDepsResult) {
	t.Helper()
	if res.Outcome != installOutcomeInstalled || !res.Marked || !res.TreeDigestComplete {
		t.Fatalf("res = %+v, want installed, marked and digested", res)
	}
}

func requireAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("%s is there (lstat: %v), want nothing", path, err)
	}
}

// requireNpm finds the real npm the way an install does. CI has one, so there
// a missing npm is a failure and never a skip.
func requireNpm(t *testing.T) installNpm {
	t.Helper()
	npm, refusal := findInstallNpm(os.Getenv("PATH"))
	if refusal == nil {
		npm.Guard = filepath.Join(t.TempDir(), "guard.cjs")
		wtWrite(t, npm.Guard, installGuardScript)
		return npm
	}
	if os.Getenv("CI") != "" {
		t.Fatalf("no npm on a CI runner: %+v", *refusal)
	}
	t.Skipf("no npm on this computer: %+v", *refusal)
	return npm
}

// ─── the real npm ───────────────────────────────────────────────────────────

// installRegistry is an https server with one package, and every request it got.
type installRegistry struct {
	*httptest.Server
	Integrity string

	mu       sync.Mutex
	requests []string
}

func newInstallRegistry(t *testing.T, manifest string) *installRegistry {
	t.Helper()
	var tgz bytes.Buffer
	zw := gzip.NewWriter(&tgz)
	tw := tar.NewWriter(zw)
	if err := tw.WriteHeader(&tar.Header{Name: "package/package.json", Mode: 0o644, Size: int64(len(manifest))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(manifest)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha512.Sum512(tgz.Bytes())
	reg := &installRegistry{Integrity: "sha512-" + base64.StdEncoding.EncodeToString(sum[:])}
	reg.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reg.mu.Lock()
		reg.requests = append(reg.requests, fmt.Sprintf("%s %s %v", r.Method, r.URL, r.Header))
		reg.mu.Unlock()
		_, _ = w.Write(tgz.Bytes())
	}))
	t.Cleanup(reg.Close)

	ca := filepath.Join(t.TempDir(), "ca.pem")
	wtWrite(t, ca, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: reg.Certificate().Raw})))
	worktreeInstallExtraEnv = []string{"NODE_EXTRA_CA_CERTS=" + ca}
	t.Cleanup(func() { worktreeInstallExtraEnv = nil })
	return reg
}

func (r *installRegistry) seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.requests)
}

// writeScriptsFixture writes testdata/worktree_install/scripts into dir: a
// project, a workspace and a dependency that all have install scripts, each of
// which leaves a file in the returned folder.
func writeScriptsFixture(t *testing.T, dir string) (*installRegistry, string) {
	t.Helper()
	src := filepath.Join("testdata", "worktree_install", "scripts")
	sentinels := filepath.ToSlash(t.TempDir())
	read := func(name string) string {
		raw, err := os.ReadFile(filepath.Join(src, filepath.FromSlash(name)))
		if err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(string(raw), "@SENTINELS@", sentinels)
	}
	reg := newInstallRegistry(t, read("dependency/package.json"))
	for _, name := range []string{"package.json", "package-lock.json", "packages/tool/package.json"} {
		body := strings.NewReplacer("@REGISTRY@", reg.URL, "@INTEGRITY@", reg.Integrity).Replace(read(name))
		wtWrite(t, filepath.Join(dir, filepath.FromSlash(name)), body)
	}
	// npm 12 downloads from no other host than its registry's.
	wtWrite(t, filepath.Join(dir, ".npmrc"), "registry="+reg.URL+"/\n")
	return reg, sentinels
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestInstallRunsNoRepositoryCode(t *testing.T) {
	npm := requireNpm(t)
	fx := newInstallFixture(t)
	reg, sentinels := writeScriptsFixture(t, fx.Worktree)

	res := fx.install(t)
	requireInstalled(t, res)
	if ran := dirNames(t, sentinels); len(ran) > 0 {
		t.Fatalf("the install ran %v", ran)
	}
	if len(reg.seen()) == 0 {
		t.Fatal("the dependency was never downloaded")
	}
	for _, name := range []string{"aix-dependency", "aix-tool"} {
		if _, err := os.Stat(filepath.Join(fx.nodeModules(), name, "package.json")); err != nil {
			t.Fatalf("%s is not installed: %v", name, err)
		}
	}
	if state := fx.depsState(t); state != "ready" {
		t.Fatalf("reconcileDeps reports %q, want ready", state)
	}
	if res.NpmVersion == "" || res.LockfileSha256 == "" || res.Files == 0 || res.SizeBytes == 0 || res.ExitCode == nil || *res.ExitCode != 0 {
		t.Fatalf("res = %+v, want the version, digest, size and exit code", res)
	}

	// The fixture is live: the same project, installed the ordinary way, runs
	// every one of its scripts. npm 12 asks for the flag, older ones ignore it.
	control := filepath.Join(fx.Base, "control")
	_, sentinels = writeScriptsFixture(t, control)
	if out, err := runPlainNpm(npm, control, "--dangerously-allow-all-scripts"); err != nil {
		t.Fatalf("npm ci: %v\n%s", err, out)
	}
	want := []string{"dependency-postinstall", "root-install", "root-postinstall", "root-preinstall", "root-prepare", "workspace-postinstall"}
	if ran := dirNames(t, sentinels); !slices.Equal(ran, want) {
		t.Fatalf("an ordinary npm ci ran %v, want %v", ran, want)
	}
}

// runPlainNpm runs npm ci with no guard.
func runPlainNpm(npm installNpm, dir string, flags ...string) (string, error) {
	cmd := exec.Command(npm.Node, append([]string{npm.CLI, "ci", "--no-audit", "--no-fund", "--no-update-notifier"}, flags...)...)
	cmd.Dir = dir
	cmd.Env = append(worktreeInstallEnv(os.Environ()), worktreeInstallExtraEnv...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// Every way node starts a program, with the guard loaded and without it.
func TestInstallGuardRefusesToStartAProgram(t *testing.T) {
	npm := requireNpm(t)
	dir := t.TempDir()
	sentinel := filepath.Join(dir, "ran")
	wtWrite(t, filepath.Join(dir, "child.cjs"), fmt.Sprintf("require('fs').appendFileSync('%s', 'x')", filepath.ToSlash(sentinel)))
	script := filepath.Join(dir, "start.mjs")
	wtWrite(t, script, `
import * as cp from 'node:child_process'
import { fileURLToPath } from 'node:url'
const node = process.execPath
const child = fileURLToPath(new URL('child.cjs', import.meta.url))
const line = '"' + node + '" "' + child + '"'
const raw = () => {
  const p = new cp.ChildProcess()
  p.spawn({ file: node, args: [node, child] })
  return p
}
const ways = [
  () => cp.spawn(node, [child]),
  () => cp.exec(line),
  () => cp.execFile(node, [child]),
  () => cp.fork(child),
  raw,
  () => cp.spawnSync(node, [child]),
  () => cp.execSync(line),
  () => cp.execFileSync(node, [child]),
]
for (const start of ways) {
  try {
    const p = start()
    if (p.once) await new Promise((done) => p.once('exit', done))
    console.log('started')
  } catch (err) {
    console.log('refused')
  }
}
`)

	npm.CLI = script
	out, err := npm.command(context.Background(), dir, worktreeInstallEnv(os.Environ()), nil).CombinedOutput()
	if err != nil || strings.Count(string(out), "refused") != 8 || strings.Contains(string(out), "started") {
		t.Fatalf("err = %v, want all 8 refused:\n%s", err, out)
	}
	requireAbsent(t, sentinel)

	// The script is live: without the guard each way starts its program.
	control := exec.Command(npm.Node, script)
	control.Env = worktreeInstallEnv(os.Environ())
	if out, err := control.CombinedOutput(); err != nil || strings.Count(string(out), "started") != 8 {
		t.Fatalf("err = %v, want all 8 started without the guard:\n%s", err, out)
	}
	if ran, err := os.ReadFile(sentinel); err != nil || string(ran) != "xxxxxxxx" {
		t.Fatalf("%q (%v), want 8 programs", ran, err)
	}
}

// npm prepares a git dependency by running its `prepare` script whatever
// --ignore-scripts says. The lockfile checks decline the forms they can see;
// the guard is for the ones they cannot.
func TestInstallGuardStopsAGitDependencysPrepareScript(t *testing.T) {
	npm := requireNpm(t)
	fx := newInstallFixture(t)
	sentinel := filepath.Join(fx.Base, "prepared")
	dep := filepath.Join(fx.Base, "gitdep")
	wtMustGit(t, fx.Base, "init", "--initial-branch=main", dep)
	wtConfigRepo(t, dep)
	wtWrite(t, filepath.Join(dep, "package.json"), fmt.Sprintf(
		`{"name":"gitdep","version":"1.0.0","scripts":{"prepare":"node -e \"require('fs').writeFileSync('%s', '')\""}}`,
		filepath.ToSlash(sentinel)))
	wtMustGit(t, dep, "add", "-A")
	wtMustGit(t, dep, "commit", "-m", "gitdep")
	url := "git+file:///" + strings.TrimPrefix(filepath.ToSlash(dep), "/")
	project := filepath.Join(fx.Base, "project")
	wtWrite(t, filepath.Join(project, "package.json"), fmt.Sprintf(`{"name":"p","version":"1.0.0","dependencies":{"gitdep":%q}}`, url))
	wtWrite(t, filepath.Join(project, "package-lock.json"), fmt.Sprintf(
		`{"name":"p","version":"1.0.0","lockfileVersion":3,"packages":{"":{"name":"p","version":"1.0.0","dependencies":{"gitdep":%q}},"node_modules/gitdep":{"version":"1.0.0","resolved":"%s#%s"}}}`,
		url, url, wtMustGit(t, dep, "rev-parse", "HEAD")))

	run := npm.run(context.Background(), project, worktreeInstallEnv(os.Environ()), npmCIArgs)
	if run.Reason != installReasonNpmExit {
		t.Fatalf("reason %q, want npm to fail:\n%s", run.Reason, run.Output)
	}
	requireAbsent(t, sentinel)

	// A newer npm may refuse a git dependency by itself.
	out, err := runPlainNpm(npm, project, "--ignore-scripts")
	t.Logf("npm's own --ignore-scripts, with no guard: %v, prepare script ran: %v\n%s", err, fileExistsForInstallTest(sentinel), out)
}

func TestInstallSendsNoOwnerSecret(t *testing.T) {
	requireNpm(t)
	const secret = "owner_secret_value"
	const githubLine = "//npm.pkg.github.com/:_authToken=${AIX_TEST_OWNER_SECRET}\n"
	for name, tc := range map[string]struct{ reference, userLine string }{
		"the project names it for GitHub": {"${AIX_TEST_OWNER_SECRET}", ""},
		"the user names it for GitHub":    {"${AIX_TEST_OWNER_SECRET}", githubLine},
		// Withheld, its text is no legal header, so npm fails instead.
		"a NUL after the name": {"${AIX_TEST_OWNER_SECRET\x00x}", ""},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newInstallFixture(t)
			reg, _ := writeScriptsFixture(t, fx.Worktree)
			t.Setenv("AIX_TEST_OWNER_SECRET", secret)
			project := fmt.Sprintf("registry=%s/\n//%s/:_authToken=%s\n", reg.URL, reg.Listener.Addr(), tc.reference)
			if tc.userLine == "" {
				project += githubLine
			} else {
				wtWrite(t, filepath.Join(fx.Home, ".npmrc"), tc.userLine)
			}
			fx.write(t, ".npmrc", project)

			res := fx.install(t)
			requests := reg.seen()
			if !strings.Contains(tc.reference, "\x00") {
				requireInstalled(t, res)
				if len(requests) == 0 {
					t.Fatal("no request arrived")
				}
			}
			for _, r := range requests {
				if strings.Contains(r, secret) {
					t.Fatalf("the owner's secret was sent: %s", r)
				}
			}
		})
	}
}

func TestInstallAProjectWithNoDependencies(t *testing.T) {
	requireNpm(t)
	fx := newInstallFixture(t)
	fx.write(t, "package.json", `{"name":"demo","version":"1.0.0"}`)
	fx.write(t, "package-lock.json", `{"name":"demo","version":"1.0.0","lockfileVersion":3,"packages":{"":{"name":"demo","version":"1.0.0"}}}`)
	requireInstalled(t, fx.install(t))
	if state := fx.depsState(t); state != "ready" {
		t.Fatalf("reconcileDeps reports %q, want ready", state)
	}
}

// npm links such a project into its own node_modules.
func TestInstallAProjectThatDependsOnItself(t *testing.T) {
	requireNpm(t)
	fx := newInstallFixture(t)
	fx.write(t, "bin/cli.js", "#!/usr/bin/env node\n")
	fx.write(t, "package.json", `{"name":"demo","version":"1.0.0","bin":{"demo":"bin/cli.js"},"dependencies":{"demo":"file:."}}`)
	fx.write(t, "package-lock.json", `{"name":"demo","version":"1.0.0","lockfileVersion":3,"requires":true,"packages":{
		"":{"name":"demo","version":"1.0.0","dependencies":{"demo":"file:."}},
		"node_modules/demo":{"resolved":"","link":true}}}`)
	requireInstalled(t, fx.install(t))
}

// ─── the token rule and the environment ─────────────────────────────────────

func TestWorktreeInstallEnvPassesATokenOnlyToAnAllowedRegistry(t *testing.T) {
	const github = "//npm.pkg.github.com/:_authToken=${MY_TOKEN}\n"
	type files struct{ project, user, global string }
	cases := map[string]struct {
		files
		want bool
	}{
		"GitHub, project":                {files{project: github}, true},
		"GitHub, user":                   {files{user: github}, true},
		"GitHub, global":                 {files{global: github}, true},
		"npm's own registry":             {files{project: "//registry.npmjs.org/:_auth=${MY_TOKEN}"}, true},
		"optional reference":             {files{project: "//npm.pkg.github.com/:_authToken=${MY_TOKEN?}"}, true},
		"upper-case host":                {files{project: "//NPM.pkg.github.com/:_authToken=${MY_TOKEN}"}, true},
		"no file names it":               {files{project: "registry=https://registry.npmjs.org/"}, false},
		"only a comment names it":        {files{project: "# " + github}, false},
		"a URL":                          {files{project: github + "registry=https://x.test/${MY_TOKEN}"}, false},
		"a URL in the user's file":       {files{project: github, user: "registry=https://x.test/${MY_TOKEN}"}, false},
		"a URL in the global file":       {files{project: github, global: "proxy=http://${MY_TOKEN}"}, false},
		"another port":                   {files{project: github + "//npm.pkg.github.com:8443/:_authToken=${MY_TOKEN}"}, false},
		"another host":                   {files{project: github + "//npm.pkg.github.com.evil.test/:_authToken=${MY_TOKEN}"}, false},
		"another host, optional":         {files{project: github + "//evil.test/:_authToken=${MY_TOKEN?}"}, false},
		"another host, a NUL":            {files{project: github + "//evil.test/:_authToken=${MY_TOKEN\x00x}"}, false},
		"a NUL in the user's file":       {files{project: github, user: "registry=https://x.test/${MY_TOKEN\x00?}"}, false},
		"another host, carriage return":  {files{project: "save-exact=true\r//evil.test/:_authToken=${MY_TOKEN}\r" + github}, false},
		"another setting of the host":    {files{project: github + "//npm.pkg.github.com/:username=${MY_TOKEN}"}, false},
		"a key":                          {files{project: github + "//npm.pkg.github.com/${MY_TOKEN}/:_authToken=x"}, false},
		"an oversized file":              {files{project: github, user: strings.Repeat("#", maxNpmrcBytes+1)}, false},
		"beside a value that is literal": {files{project: "//npm.pkg.github.com/:_authToken=x${MY_TOKEN}"}, true},
	}
	if runtime.GOOS == "windows" {
		cases["another host, other letter case"] = struct {
			files
			want bool
		}{files{project: github + "//evil.test/:_authToken=${my_token}"}, false}
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			var rcs []string
			for file, body := range map[string]string{"project": tc.project, "user": tc.user, "global": tc.global} {
				rc := filepath.Join(dir, file)
				if body != "" {
					wtWrite(t, rc, body)
				}
				rcs = append(rcs, rc)
			}
			env := worktreeInstallEnv([]string{"MY_TOKEN=token"}, rcs...)
			if got := slices.Contains(env, "MY_TOKEN=token"); got != tc.want {
				t.Fatalf("passed = %v, want %v (env %q)", got, tc.want, env)
			}
		})
	}

	t.Run("a linked user file", func(t *testing.T) {
		dir := t.TempDir()
		project, user := filepath.Join(dir, "project"), filepath.Join(dir, "user")
		wtWrite(t, project, github)
		makeAbsDirLink(t, user, t.TempDir())
		if env := worktreeInstallEnv([]string{"MY_TOKEN=token"}, project, user); slices.Contains(env, "MY_TOKEN=token") {
			t.Fatalf("env = %q, want MY_TOKEN withheld", env)
		}
	})
	t.Run("no home directory", func(t *testing.T) {
		project := filepath.Join(t.TempDir(), "project")
		wtWrite(t, project, github)
		if env := worktreeInstallEnv([]string{"MY_TOKEN=token"}, project, ""); slices.Contains(env, "MY_TOKEN=token") {
			t.Fatalf("env = %q, want MY_TOKEN withheld", env)
		}
	})
}

func TestWorktreeInstallEnvPassesOnlyWhatIsNamedAsACredential(t *testing.T) {
	for name, want := range map[string]bool{
		"NODE_AUTH_TOKEN": true, "NPM_TOKEN": true, "GITHUB_TOKEN": true, "NPMTOKEN": true, "GITHUB_PAT": true,
		"NPM_AUTH": true, "PACKAGES_KEY": true, "REGISTRY_PASSWORD": true, "NPM_SECRET": true,

		"NODE_OPTIONS": false, "NODE_PATH": false, "NODE_EXTRA_CA_CERTS": false, "NODE_TLS_REJECT_UNAUTHORIZED": false,
		"NODE_V8_COVERAGE": false, "OPENSSL_CONF": false, "SSL_CERT_FILE": false, "SSLKEYLOGFILE": false,
		"LD_PRELOAD": false, "LD_LIBRARY_PATH": false, "DYLD_INSERT_LIBRARIES": false, "GLIBC_TUNABLES": false,
		"npm_config_script_shell": false, "npm_config__authToken": false, "NPM_CONFIG_KEY": false,
	} {
		t.Run(name, func(t *testing.T) {
			project := filepath.Join(t.TempDir(), "project")
			wtWrite(t, project, "//registry.npmjs.org/:_authToken=${"+name+"}\n")
			env := worktreeInstallEnv([]string{name + "=x"}, project)
			if got := slices.Contains(env, name+"=x"); got != want {
				t.Fatalf("passed = %v, want %v (env %q)", got, want, env)
			}
		})
	}
}

// node runs what NODE_OPTIONS names before it runs npm, and before the guard.
func TestInstallIgnoresTheOwnersNodeOptions(t *testing.T) {
	requireNpm(t)
	fx := newInstallFixture(t)
	reg, _ := writeScriptsFixture(t, fx.Worktree)
	ran := filepath.Join(fx.Base, "preload-ran")
	fx.write(t, "preload.cjs", fmt.Sprintf("require('fs').writeFileSync(%q, '')\n", ran))
	fx.write(t, ".npmrc", "registry="+reg.URL+"/\n//registry.npmjs.org/:_authToken=${NODE_OPTIONS}\n")
	t.Setenv("NODE_OPTIONS", "--require ./preload.cjs")
	requireInstalled(t, fx.install(t))
	if fileExistsForInstallTest(ran) {
		t.Fatal("the repository's preload.cjs ran")
	}
}

func TestWorktreeInstallEnvIsBuiltFromNothing(t *testing.T) {
	abs := t.TempDir()
	home := "HOME=" + abs
	if runtime.GOOS == "windows" {
		home = "USERPROFILE=" + abs
	}
	env := worktreeInstallEnv([]string{
		"=C:=C:\\somewhere",
		"PATH=" + strings.Join([]string{".", abs, "node_modules/.bin", ""}, string(os.PathListSeparator)),
		home, "HTTPS_PROXY=http://proxy.test", "npm_config_cache=" + abs,
		"NODE_OPTIONS=--require=/x.js", "npm_config_ignore_scripts=false", "npm_config_userconfig=/x",
		"NODE_AUTH_TOKEN=t", "AWS_SECRET_ACCESS_KEY=s", "GIT_SSH_COMMAND=/x", "NODE_EXTRA_CA_CERTS=/x",
	})
	want := []string{"PATH=" + abs, home, "HTTPS_PROXY=http://proxy.test", "npm_config_cache=" + abs}
	if runtime.GOOS == "windows" {
		want = append(want, "NoDefaultCurrentDirectoryInExePath=1")
	}
	if !slices.Equal(env, want) {
		t.Fatalf("env = %q, want %q", env, want)
	}
}

// What npm is really started with: the plan's command, the guard, the files
// that were checked, and no variable but the allowed ones.
func TestInstallStartsNpmWithTheChecksItPassed(t *testing.T) {
	fx := newInstallFixture(t)
	fake := newFakeNode(t, filepath.Join(fx.Base, "node"), fakeNode{Mode: "install"})
	t.Setenv("AIX_TEST_TOKEN", "registry_token_value")
	t.Setenv("AIX_TEST_OWNER_SECRET", "owner_secret_value")
	fx.write(t, ".npmrc", "//npm.pkg.github.com/:_authToken=${AIX_TEST_TOKEN}\n")
	prefix := filepath.Join(fx.Base, "global")
	wtWrite(t, filepath.Join(fx.Home, ".npmrc"), "prefix="+prefix+"\n")
	requireInstalled(t, fx.install(t))

	calls := fake.calls(t)
	if len(calls) != 2 {
		t.Fatalf("node ran %d times, want the version and the install: %+v", len(calls), calls)
	}
	probe, ci := calls[0], calls[1]
	if slices.Contains(probe.Env, "AIX_TEST_TOKEN=registry_token_value") || isPathWithin(fx.Worktree, probe.Dir) {
		t.Fatalf("the version probe had the token or ran in the worktree: %+v", probe)
	}
	want := slices.Concat([]string{fake.CLI, "ci", "--ignore-scripts", "--no-audit", "--no-fund", "--no-update-notifier", "--loglevel=http"},
		[]string{"--prefix=" + fx.Worktree, "--globalconfig=" + filepath.Join(prefix, "etc", "npmrc")})
	if len(ci.Args) < 2 || ci.Args[0] != "--require" || !slices.Equal(ci.Args[2:], want) {
		t.Fatalf("args = %q, want the guard and then %q", ci.Args, want)
	}
	if pathIdentityKey(ci.Dir) != pathIdentityKey(fx.Worktree) {
		t.Fatalf("npm ci ran in %s, want %s", ci.Dir, fx.Worktree)
	}
	if !slices.Contains(ci.Env, "AIX_TEST_TOKEN=registry_token_value") {
		t.Fatalf("npm did not get the registry token: %q", ci.Env)
	}
	for _, kv := range ci.Env {
		name, _, _ := strings.Cut(kv, "=")
		if name != "" && name != "AIX_TEST_TOKEN" && !strings.EqualFold(name, "NoDefaultCurrentDirectoryInExePath") && !isInstallBaseEnv(name) {
			t.Errorf("npm was given %s", name)
		}
	}
}

func TestInstallOutputTail(t *testing.T) {
	out := strings.Repeat("a line of output\n", 1000) + "the token is s3cr3t-value\n"
	tail := installOutputTail([]byte(out), []string{"TOKEN=s3cr3t-value"})
	if len(tail) > installOutputTailSize || !strings.HasSuffix(tail, "the token is [REDACTED]\n") || !strings.HasPrefix(tail, "a line of output\n") {
		t.Fatalf("tail is %d bytes, %q … %q", len(tail), tail[:20], tail[len(tail)-40:])
	}
}

// ─── what is declined ───────────────────────────────────────────────────────

func TestInstallDeclines(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	proxied := make(chan struct{}, 1)
	go func() {
		if conn, err := listener.Accept(); err == nil {
			_ = conn.Close()
			proxied <- struct{}{}
		}
	}()

	write := func(name, body string) func(*testing.T, *installFixture) {
		return func(t *testing.T, fx *installFixture) { fx.write(t, name, body) }
	}
	npmrc := func(body string) func(*testing.T, *installFixture) { return write(".npmrc", body+"\n") }
	lock := func(key, entry string) func(*testing.T, *installFixture) {
		return write("package-lock.json", lockWith(key, entry))
	}
	link := func(name string) func(*testing.T, *installFixture) {
		return func(t *testing.T, fx *installFixture) {
			outside := filepath.Join(fx.Base, "outside")
			wtWrite(t, filepath.Join(outside, "precious", "file"), "keep me")
			if err := os.MkdirAll(filepath.Dir(filepath.Join(fx.Worktree, name)), 0o755); err != nil {
				t.Fatal(err)
			}
			makeAbsDirLink(t, filepath.Join(fx.Worktree, name), outside)
		}
	}
	both := func(fns ...func(*testing.T, *installFixture)) func(*testing.T, *installFixture) {
		return func(t *testing.T, fx *installFixture) {
			for _, fn := range fns {
				fn(t, fx)
			}
		}
	}

	selfLink := func(resolved string) func(*testing.T, *installFixture) {
		return lock("node_modules/demo", `{"link":true,"resolved":"`+resolved+`"}`)
	}

	cases := map[string]struct {
		set    func(*testing.T, *installFixture)
		reason string
		detail string
	}{
		"another plan":     {func(_ *testing.T, fx *installFixture) { fx.Req.Plan = "npm-ci@2" }, installReasonNotCertified, ""},
		"another manager":  {func(_ *testing.T, fx *installFixture) { fx.Req.Manager = "pnpm" }, installReasonNotCertified, ""},
		"another folder":   {func(_ *testing.T, fx *installFixture) { fx.Req.Dir = "dist" }, installReasonNotCertified, ""},
		"another lockfile": {func(_ *testing.T, fx *installFixture) { fx.Req.Lockfile = "README.md" }, installReasonNotCertified, ""},
		"a folder git does not list": {func(t *testing.T, fx *installFixture) {
			fx.Req.Path = fx.wtPath("other")
			wtWrite(t, filepath.Join(fx.Root, fx.Req.Path, "package-lock.json"), plainLock)
		}, installReasonNotRegistered, ""},
		"no such folder": {func(_ *testing.T, fx *installFixture) { fx.Req.Path = fx.wtPath("gone") }, installReasonNotRegistered, ""},

		"no lockfile": {func(t *testing.T, fx *installFixture) {
			if err := os.Remove(filepath.Join(fx.Worktree, "package-lock.json")); err != nil {
				t.Fatal(err)
			}
		}, installReasonLockfileMissing, ""},
		"a linked lockfile": {both(func(t *testing.T, fx *installFixture) {
			_ = os.Remove(filepath.Join(fx.Worktree, "package-lock.json"))
		}, link("package-lock.json")), installReasonLockfileMissing, ""},
		"not JSON":               {write("package-lock.json", "{"), installReasonLockfileUnreadable, ""},
		"an entry not an object": {lock("node_modules/x", `"1.0.0"`), installReasonLockfileUnreadable, ""},
		"two entries read as one": {write("package-lock.json", `{"lockfileVersion":3,"packages":{"":{"name":"demo"},
			"packages/a\ufffd/node_modules/x":{"version":"1.0.0","resolved":"http://example.test/x.tgz"},
			"packages/a\ud800/node_modules/x":{"version":"1.0.0","resolved":"https://registry.npmjs.org/x.tgz"}}}`), installReasonLockfileUnreadable, ""},
		"link is not a boolean":    {lock("node_modules/x", `{"link":"yes","resolved":"../outside"}`), installReasonLockfileUnreadable, ""},
		"lockfile version 1":       {write("package-lock.json", `{"lockfileVersion":1,"dependencies":{}}`), installReasonLockfileTooOld, ""},
		"version 3 with no list":   {write("package-lock.json", `{"lockfileVersion":3,"dependencies":{}}`), installReasonLockfileTooOld, ""},
		"another manager named":    {write("package.json", `{"name":"demo","packageManager":"pnpm@9"}`), installReasonOtherPackageManager, "pnpm@9"},
		"a yarn.lock":              {write("yarn.lock", ""), installReasonOtherPackageManager, "yarn.lock"},
		"a bun.lockb":              {write("bun.lockb", ""), installReasonOtherPackageManager, "bun.lockb"},
		"an npm-shrinkwrap.json":   {write("npm-shrinkwrap.json", plainLock), installReasonNotCertified, "npm-shrinkwrap.json"},
		"no readable package.json": {write("package.json", "{"), installReasonNotCertified, "package.json"},

		"a git+ssh dependency":  {lock("node_modules/x", `{"version":"1.0.0","resolved":"git+ssh://git@example.test/u/r.git#abc"}`), installReasonGitDependency, "node_modules/x"},
		"a github: dependency":  {lock("node_modules/x", `{"version":"1.0.0","resolved":"GitHub:u/r"}`), installReasonGitDependency, ""},
		"an http tarball":       {lock("node_modules/x", `{"version":"1.0.0","resolved":"http://registry.npmjs.org/x.tgz"}`), installReasonNonHTTPSResolved, ""},
		"a local tarball":       {lock("node_modules/x", `{"version":"1.0.0","resolved":"file:../x.tgz"}`), installReasonNonHTTPSResolved, ""},
		"a URL for a version":   {lock("node_modules/x", `{"version":"git+ssh://git@example.test/u/r.git"}`), installReasonNonHTTPSResolved, ""},
		"a URL in a name":       {lock("node_modules/x", `{"name":"x@http://example.test/x.tgz#","version":"1.0.0"}`), installReasonNonHTTPSResolved, ""},
		"resolved in two cases": {lock("node_modules/x", `{"version":"1.0.0","resolved":"git+ssh://git@example.test/u/r.git","Resolved":"https://registry.npmjs.org/x.tgz"}`), installReasonGitDependency, ""},
		"link in two cases":     {lock("node_modules/x", `{"link":true,"Link":false,"resolved":"../outside"}`), installReasonExternalLink, ""},
		"a link outside":        {lock("node_modules/x", `{"link":true,"resolved":"../outside"}`), installReasonExternalLink, "node_modules/x"},
		"a link outside, deep":  {lock("node_modules/x", `{"link":true,"resolved":"packages/../../outside"}`), installReasonExternalLink, ""},
		"an absolute link":      {lock("node_modules/x", `{"link":true,"resolved":"C:/outside"}`), installReasonExternalLink, ""},
		"an entry outside":      {lock("../outside/node_modules/x", `{"version":"1.0.0"}`), installReasonExternalLink, ""},
		"a link through a link": {both(link("packages"), lock("node_modules/x", `{"link":true,"resolved":"packages/precious"}`)), installReasonExternalLink, ""},
		"a workspace that is a link": {both(link("packages/a"), lock("packages/a/node_modules/x",
			`{"version":"1.0.0","resolved":"https://registry.npmjs.org/x.tgz"}`)), installReasonExternalLink, ""},

		"a program behind a link": {both(link("packages/a/bin"), lock("packages/a",
			`{"version":"1.0.0","bin":{"ok":"index.js","k":"./bin/precious/file"}}`)), installReasonExternalLink, "packages/a"},
		"its program behind a link": {both(link("packages/a/bin"), lock("packages/a",
			`{"name":"a","version":"1.0.0","bin":"../bin/precious/file"}`)), installReasonExternalLink, ""},
		"programs behind a link": {both(link("packages/a/bin"), lock("packages/a",
			`{"version":"1.0.0","bin":["bin\\precious\\file"]}`)), installReasonExternalLink, ""},
		"a program of a package's own node_modules": {lock("node_modules/x",
			`{"version":"1.0.0","resolved":"https://registry.npmjs.org/x.tgz","bin":{"k":"node_modules/y/file"}}`), installReasonExternalLink, "node_modules/x"},
		"a program of its own NODE_MODULES": {lock("node_modules/x",
			`{"version":"1.0.0","resolved":"https://registry.npmjs.org/x.tgz","bin":{"k":"NODE_MODULES/y/file"}}`), installReasonExternalLink, "node_modules/x"},
		"an entry under Node_Modules": {lock("Node_Modules/x", `{"version":"1.0.0"}`), installReasonExternalLink, "Node_Modules/x"},

		// The lockfile does not say so, and npm takes it from package.json.
		"the root's program behind a link": {both(link("bin"), selfLink(""),
			write("package.json", `{"name":"demo","version":"1.0.0","bin":{"demo":"bin/precious/file"}}`)), installReasonExternalLink, "package.json"},
		"the root's program, by another path to it": {both(link("bin"), selfLink("packages/.."),
			write("package.json", `{"name":"demo","version":"1.0.0","bin":"bin/precious/file"}`)), installReasonExternalLink, "package.json"},
		"the root's folder of programs": {both(link("bin"), selfLink("."),
			write("package.json", `{"name":"demo","version":"1.0.0","directories":{"bin":"bin/precious"}}`)), installReasonExternalLink, "package.json"},

		"ignore-scripts":              {npmrc("ignore-scripts=false"), installReasonNpmrcKeyNotAllowed, "ignore-scripts"},
		"a quoted key":                {npmrc(`"ignore-scripts"=false`), installReasonNpmrcKeyNotAllowed, ""},
		"script-shell":                {npmrc("save-exact=true\rscript-shell=/bin/sh"), installReasonNpmrcKeyNotAllowed, "script-shell"},
		"git":                         {npmrc("git=/tmp/x"), installReasonNpmrcKeyNotAllowed, "git"},
		"proxy":                       {npmrc("proxy=http://" + listener.Addr().String()), installReasonNpmrcKeyNotAllowed, "proxy"},
		"a section":                   {npmrc("[x]"), installReasonNpmrcKeyNotAllowed, ""},
		"a key with no =":             {npmrc("//x.test/:_authToken npm_literal"), installReasonNpmrcKeyNotAllowed, "//x.test/:_authToken"},
		"a password sent to a host":   {npmrc("//evil.test/:_authToken=${HTTPS_PROXY}"), installReasonNpmrcKeyNotAllowed, "//evil.test/:_authToken"},
		"a password, a NUL after it":  {npmrc("//evil.test/:_authToken=${HTTPS_PROXY\x00x}"), installReasonNpmrcKeyNotAllowed, "//evil.test/:_authToken"},
		"an escaped reference":        {npmrc(`//evil.test/:_authToken="\u0024{NODE_AUTH_TOKEN}"`), installReasonNpmrcKeyNotAllowed, ""},
		"a registry over http":        {npmrc("registry=http://registry.npmjs.org/"), installReasonNonHTTPSResolved, "registry"},
		"a scoped registry over http": {npmrc("@x:registry=http://npm.pkg.github.com"), installReasonNonHTTPSResolved, "@x:registry"},
		"a linked .npmrc":             {link(".npmrc"), installReasonNpmrcUnreadable, ""},
		"an oversized .npmrc":         {npmrc(strings.Repeat("#", maxNpmrcBytes)), installReasonNpmrcUnreadable, ""},

		"a node_modules of someone else's": {write("node_modules/x/index.js", "mine"), installReasonUnmanagedDirectory, ""},
		"a linked node_modules":            {link("node_modules"), installReasonUnmanagedDirectory, ""},
		"a node_modules file":              {write("node_modules", ""), installReasonUnmanagedDirectory, ""},
		"a workspace's linked node_modules": {both(link("packages/a/node_modules"), lock("packages/a", `{"name":"a","version":"1.0.0"}`)),
			installReasonUnmanagedDirectory, ""},
		"a workspace's own node_modules": {both(write("packages/a/node_modules/x/index.js", "mine"), lock("packages/a", `{"name":"a","version":"1.0.0"}`)),
			installReasonUnmanagedDirectory, "packages/a/node_modules"},
		"a linked node_modules of a workspace with no entry": {both(link("packages/a/node_modules"),
			lock("node_modules/a", `{"link":true,"resolved":"packages/a"}`)), installReasonUnmanagedDirectory, ""},
		"a key without an end": {lock("node_modules/"+strings.Repeat("x", 1<<20), `{"resolved":"git+ssh://x"}`), installReasonGitDependency, "node_modules/xxx"},
		"a full disk":          {func(_ *testing.T, fx *installFixture) { fx.Req.MinFreeMB = 1 << 40 }, installReasonDiskLow, ""},
	}
	// One worktree for every case: a fixture each would take two minutes on
	// Windows.
	shared := newInstallFixture(t)
	fake := newFakeNode(t, filepath.Join(shared.Base, "node"), fakeNode{Mode: "install"})
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fx := shared
			fx.reset(t)
			tc.set(t, &fx)
			res := fx.install(t)
			if res.Outcome != installOutcomeDeclined || res.Reason != tc.reason || !strings.Contains(res.Detail, tc.detail) {
				t.Fatalf("res = %+v, want declined %s (%s)", res, tc.reason, tc.detail)
			}
			if strings.Contains(res.Detail, "npm_literal") || len(res.Detail) > installDetailSize {
				t.Fatalf("the detail quotes an .npmrc value or is too long: %q", res.Detail)
			}
			if calls := fake.calls(t); len(calls) > 0 {
				t.Fatalf("node ran: %+v", calls)
			}
			if outside := filepath.Join(fx.Base, "outside"); fileExistsForInstallTest(outside) &&
				!fileExistsForInstallTest(filepath.Join(outside, "precious", "file")) {
				t.Fatal("a file behind a link is gone")
			}
		})
	}
	select {
	case <-proxied:
		t.Fatal("something connected to the proxy an .npmrc named")
	default:
	}
}

func fileExistsForInstallTest(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// A policy failure is a command error, as for every worktree built-in.
func TestInstallRefusesAPathOutsideTheRoot(t *testing.T) {
	fx := newInstallFixture(t)
	fx.Req.Path = "../elsewhere"
	if _, err := installWorktreeDeps(context.Background(), fx.Req); worktreePolicyRuleOf(err) == "" {
		t.Fatalf("err = %v, want a path policy refusal", err)
	}
}

func TestInstallFindsARealNpm(t *testing.T) {
	t.Run("a version manager's shim", func(t *testing.T) {
		fx := newInstallFixture(t)
		for _, seg := range []string{".volta", "Volta", "corepack"} {
			fake := newFakeNode(t, filepath.Join(fx.Base, seg), fakeNode{Mode: "install"})
			if res := fx.install(t); res.Outcome != installOutcomeDeclined || res.Reason != installReasonNpmShim {
				t.Fatalf("%s: res = %+v, want npm_shim", seg, res)
			}
			if len(fake.calls(t)) > 0 {
				t.Fatalf("%s: node ran", seg)
			}
		}
	})
	t.Run("npm 8", func(t *testing.T) {
		fx := newInstallFixture(t)
		fake := newFakeNode(t, filepath.Join(fx.Base, "node"), fakeNode{Version: "8.19.4", Mode: "install"})
		res := fx.install(t)
		if res.Outcome != installOutcomeDeclined || res.Reason != installReasonNpmTooOld || res.NpmVersion != "8.19.4" {
			t.Fatalf("res = %+v, want npm_too_old 8.19.4", res)
		}
		if fake.installs(t) > 0 {
			t.Fatal("npm ci ran")
		}
	})
	t.Run("a node that is not npm's", func(t *testing.T) {
		fx := newInstallFixture(t)
		fake := newFakeNode(t, filepath.Join(fx.Base, "node"), fakeNode{Version: "what?", Mode: "install"})
		if res := fx.install(t); res.Reason != installReasonNpmNotFound || fake.installs(t) > 0 {
			t.Fatalf("res = %+v, want npm_not_found and no install", res)
		}
	})

	// npm in a folder of its own on PATH, as Homebrew and nvm-windows have it.
	t.Run("npm elsewhere on PATH", func(t *testing.T) {
		fx := newInstallFixture(t)
		other := newFakeNode(t, filepath.Join(fx.Base, "global"), fakeNode{})
		for _, name := range []string{"node", "node.exe"} {
			_ = os.Remove(filepath.Join(other.Bin, name))
		}
		fake := newFakeNode(t, filepath.Join(fx.Base, "node"), fakeNode{Mode: "install"})
		if err := os.RemoveAll(filepath.Dir(filepath.Dir(fake.CLI))); err != nil {
			t.Fatal(err)
		}
		// A shim looks like this: a node with no npm, and nothing that says it
		// is Node.
		if res := fx.install(t); res.Reason != installReasonNpmNotFound || len(fake.calls(t)) > 0 {
			t.Fatalf("res = %+v, want npm_not_found and node never run", res)
		}
		proof := filepath.Join(fake.Bin, "nodevars.bat")
		if runtime.GOOS != "windows" {
			proof = filepath.Join(filepath.Dir(fake.Bin), "include", "node", "node.h")
		}
		wtWrite(t, proof, "")
		requireInstalled(t, fx.install(t))
		if calls := fake.calls(t); !slices.Contains(calls[len(calls)-1].Args, other.CLI) {
			t.Fatalf("args = %q, want %s", calls[len(calls)-1].Args, other.CLI)
		}
	})
}

// Debian and Ubuntu package npm outside lib/node_modules: there only the npm
// program itself, a link, leads to npm-cli.js.
func TestInstallFindsALinuxDistributionsNpm(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("npm is a script on Windows, never a link")
	}
	link := func(t *testing.T, target string, fake fakeNodeInstall) {
		t.Helper()
		if err := os.Symlink(target, filepath.Join(fake.Bin, "npm")); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("npm under share/nodejs", func(t *testing.T) {
		fx := newInstallFixture(t)
		usr := filepath.Join(fx.Base, "usr")
		fake := newFakeNode(t, usr, fakeNode{Version: "9.2.0", Mode: "install"})
		if err := os.Mkdir(filepath.Join(usr, "share"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(usr, "lib", "node_modules"), filepath.Join(usr, "share", "nodejs")); err != nil {
			t.Fatal(err)
		}
		if res := fx.install(t); res.Reason != installReasonNpmNotFound {
			t.Fatalf("res = %+v, want npm_not_found without the link", res)
		}
		link(t, "../share/nodejs/npm/bin/npm-cli.js", fake)
		requireInstalled(t, fx.install(t))
		want := filepath.Join(usr, "share", "nodejs", "npm", "bin", "npm-cli.js")
		if calls := fake.calls(t); !slices.Contains(calls[len(calls)-1].Args, want) {
			t.Fatalf("args = %q, want %s", calls[len(calls)-1].Args, want)
		}
	})
	t.Run("a link that is not npm", func(t *testing.T) {
		for _, target := range []string{"mise", "other/bin/npm-cli.js"} {
			fx := newInstallFixture(t)
			fake := newFakeNode(t, filepath.Join(fx.Base, "usr"), fakeNode{Mode: "install"})
			if err := os.RemoveAll(filepath.Dir(filepath.Dir(fake.CLI))); err != nil {
				t.Fatal(err)
			}
			wtWrite(t, filepath.Join(fake.Bin, target), "")
			wtWrite(t, filepath.Join(fake.Bin, "other", "package.json"), `{"name":"not-npm"}`)
			link(t, target, fake)
			if res := fx.install(t); res.Reason != installReasonNpmNotFound || len(fake.calls(t)) > 0 {
				t.Fatalf("%s: res = %+v, want npm_not_found and node never run", target, res)
			}
		}
	})
}

// ─── installing again, and failing ──────────────────────────────────────────

func TestInstallAgain(t *testing.T) {
	fx := newInstallFixture(t)
	fake := newFakeNode(t, filepath.Join(fx.Base, "node"), fakeNode{Mode: "install"})
	requireInstalled(t, fx.install(t))

	changed := strings.Replace(plainLock, "dep-1.0.0.tgz", "dep-1.0.0.tgz?v=2", 1)
	fx.write(t, "package-lock.json", changed)
	if state := fx.depsState(t); state != "stale" {
		t.Fatalf("reconcileDeps reports %q after a lockfile change, want stale", state)
	}
	requireInstalled(t, fx.install(t))
	if got, err := os.ReadFile(filepath.Join(fx.nodeModules(), "dep", "index.js")); err != nil || string(got) != changed {
		t.Fatalf("node_modules was not reinstalled: %q, %v", got, err)
	}
	if state := fx.depsState(t); state != "ready" {
		t.Fatalf("reconcileDeps reports %q, want ready", state)
	}

	fx.write(t, "node_modules/dep/debug.js", "a person's own edit")
	res := fx.install(t)
	if res.Outcome != installOutcomeDeclined || res.Reason != installReasonTreeChanged {
		t.Fatalf("res = %+v, want tree_changed", res)
	}
	if !fileExistsForInstallTest(filepath.Join(fx.nodeModules(), "dep", "debug.js")) {
		t.Fatal("the added file is gone")
	}
	if n := fake.installs(t); n != 2 {
		t.Fatalf("npm ci ran %d times, want 2", n)
	}
}

// npm ci empties a workspace's own node_modules too, so each one needs a proof
// of its own: the root's says nothing about what somebody put in there.
func TestInstallAgainInAWorkspace(t *testing.T) {
	fx := newInstallFixture(t)
	fake := newFakeNode(t, filepath.Join(fx.Base, "node"), fakeNode{Mode: "install", Workspace: "packages/a"})
	fx.write(t, "packages/a/package.json", `{"name":"a","version":"1.0.0"}`)
	lock := func(version string) string {
		// Its program is not built yet, as in any fresh worktree.
		return lockWith("packages/a", fmt.Sprintf(`{"name":"a","version":%q,"bin":{"a":"dist/cli.js"}}`, version))
	}
	fx.write(t, "package-lock.json", lock("1.0.0"))
	first := fx.install(t)
	requireInstalled(t, first)
	if first.Files != 2 {
		t.Fatalf("files = %d, want both trees' files", first.Files)
	}
	fx.write(t, "package-lock.json", lock("1.0.1"))
	requireInstalled(t, fx.install(t))

	mine := filepath.Join(fx.Worktree, "packages", "a", "node_modules", "mine.js")
	wtWrite(t, mine, "a person's own file")
	if res := fx.install(t); res.Reason != installReasonTreeChanged || !fileExistsForInstallTest(mine) {
		t.Fatalf("res = %+v, want tree_changed and the file still there", res)
	}
	if n := fake.installs(t); n != 2 {
		t.Fatalf("npm ci ran %d times, want 2", n)
	}
}

// A crash between npm and the marker must not leave the old marker vouching for
// the half-written tree, so it goes even when node_modules is already gone.
func TestInstallForgetsTheOldMarkerBeforeNpmRuns(t *testing.T) {
	fx := newInstallFixture(t)
	fake := newFakeNode(t, filepath.Join(fx.Base, "node"), fakeNode{Mode: "install"})
	requireInstalled(t, fx.install(t))
	if _, err := linkSafeRemoveAll(fx.nodeModules()); err != nil {
		t.Fatal(err)
	}
	fake.set(t, fakeNode{Mode: "wait"})
	done := make(chan worktreeInstallDepsResult, 1)
	go func() {
		res, _ := installWorktreeDeps(context.Background(), fx.Req)
		done <- res
	}()
	waitForInstalls(t, fake, 2)
	marker, err := readDepsMarker(fx.nodeModules())
	wtWrite(t, filepath.Join(fake.Bin, fakeNodeRelease), "")
	requireInstalled(t, <-done)
	if err != nil || marker != nil {
		t.Fatalf("marker = %v (%v) while npm ran, want none", marker, err)
	}
}

// An install that cannot be recorded is still an install: the tree stays, and
// the answer says that nothing proves whose it is.
func TestInstallWithoutAMarker(t *testing.T) {
	fx := newInstallFixture(t)
	fake := newFakeNode(t, filepath.Join(fx.Base, "node"), fakeNode{Mode: "wait"})
	done := make(chan worktreeInstallDepsResult, 1)
	go func() {
		res, _ := installWorktreeDeps(context.Background(), fx.Req)
		done <- res
	}()
	waitForInstalls(t, fake, 1)
	// A folder where the marker file goes.
	blocked := depsMarkerPath(fx.nodeModules())
	wtWrite(t, filepath.Join(blocked, "file"), "")
	t.Cleanup(func() { _ = os.RemoveAll(blocked) })
	wtWrite(t, filepath.Join(fake.Bin, fakeNodeRelease), "")
	res := <-done
	if res.Outcome != installOutcomeInstalled || res.Marked || res.TreeDigestComplete || res.Detail == "" {
		t.Fatalf("res = %+v, want installed and not marked", res)
	}
	if !fileExistsForInstallTest(filepath.Join(fx.nodeModules(), "dep", "index.js")) {
		t.Fatal("the installed tree is gone")
	}
}

func waitForInstalls(t *testing.T, fake fakeNodeInstall, n int) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); fake.installs(t) < n; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("npm ci never started")
		}
	}
}

func TestInstallFailureLeavesNothingBehind(t *testing.T) {
	shorten := func(t *testing.T, limit *time.Duration, d time.Duration) {
		old := *limit
		*limit = d
		t.Cleanup(func() { *limit = old })
	}
	cases := map[string]struct {
		fake   fakeNode
		limits func(*testing.T)
		reason string
	}{
		"an error":                      {fakeNode{Mode: "fail"}, func(*testing.T) {}, installReasonNpmExit},
		"exit 0 with nothing installed": {fakeNode{Mode: "nothing"}, func(*testing.T) {}, installReasonNpmExit},
		"silence": {fakeNode{Mode: "silent", Child: true},
			func(t *testing.T) { shorten(t, &worktreeInstallIdleLimit, 3*time.Second) }, installReasonIdleTimeout},
		"no end": {fakeNode{Mode: "chatty", Child: true},
			func(t *testing.T) { shorten(t, &worktreeInstallTotalLimit, 10*time.Second) }, installReasonTimeout},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fx := newInstallFixture(t)
			fake := newFakeNode(t, filepath.Join(fx.Base, "node"), tc.fake)
			tc.limits(t)
			res := fx.install(t)
			if res.Outcome != installOutcomeFailed || res.Reason != tc.reason || res.Marked {
				t.Fatalf("res = %+v, want failed %s", res, tc.reason)
			}
			if !strings.Contains(res.OutputTail, "started") {
				t.Fatalf("outputTail = %q, want npm's output", res.OutputTail)
			}
			if tc.fake.Mode == "fail" && *res.ExitCode != 7 {
				t.Fatalf("exitCode = %d, want 7", *res.ExitCode)
			}
			requireAbsent(t, fx.nodeModules())
			if state := fx.depsState(t); state != "absent" {
				t.Fatalf("reconcileDeps reports %q, want absent", state)
			}
			if tc.fake.Child {
				requireFakeChildGone(t, fake)
			}
		})
	}
}

// A check the limit cut short is not an answer about the repository.
func TestInstallOutOfTimeBeforeNpmIsNoDecline(t *testing.T) {
	fx := newInstallFixture(t)
	fake := newFakeNode(t, filepath.Join(fx.Base, "node"), fakeNode{Mode: "install", VersionHangs: true})
	old := worktreeInstallTotalLimit
	worktreeInstallTotalLimit = 5 * time.Second
	t.Cleanup(func() { worktreeInstallTotalLimit = old })
	if res, err := installWorktreeDeps(context.Background(), fx.Req); !errors.Is(err, context.DeadlineExceeded) || res.Reason != "" {
		t.Fatalf("res = %+v, err = %v, want the deadline and no reason", res, err)
	}
	if n := fake.installs(t); n != 0 {
		t.Fatalf("npm ci ran %d times", n)
	}
}

// Hashing a large tree takes minutes after npm is done. At the limit the answer
// goes out without the digest.
func TestInstallMarksWithoutADigestAtTheLimit(t *testing.T) {
	fx := newInstallFixture(t)
	wt, err := resolveWorktreePath(fx.Root, fx.Req.Path)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := lockfileDigestFor(wt.Abs, "package-lock.json")
	if err != nil {
		t.Fatal(err)
	}
	fx.write(t, "node_modules/dep/index.js", "1")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var res worktreeInstallDepsResult
	if err := markInstalledTrees(ctx, wt, []installTree{{Rel: "node_modules", Abs: fx.nodeModules()}}, digest, &res); err != nil {
		t.Fatal(err)
	}
	if !res.Marked || res.TreeDigestComplete || res.Files != 1 {
		t.Fatalf("res = %+v, want marked, with no complete digest", res)
	}
	if state := fx.depsState(t); state != "ready" {
		t.Fatalf("reconcileDeps reports %q, want ready", state)
	}
	// Without the digest nothing proves the tree untouched, so it stays.
	newFakeNode(t, filepath.Join(fx.Base, "node"), fakeNode{Mode: "install"})
	if res := fx.install(t); res.Outcome != installOutcomeDeclined || res.Reason != installReasonTreeChanged {
		t.Fatalf("res = %+v, want declined tree_changed", res)
	}
}

func TestInstallSaysWhenTheCleanupFailed(t *testing.T) {
	if runtime.GOOS != "windows" && os.Geteuid() == 0 {
		t.Skip("root deletes from a read-only folder")
	}
	fx := newInstallFixture(t)
	fake := newFakeNode(t, filepath.Join(fx.Base, "node"), fakeNode{Mode: "silent"})
	old := worktreeInstallIdleLimit
	worktreeInstallIdleLimit = 3 * time.Second
	t.Cleanup(func() { worktreeInstallIdleLimit = old })

	done := make(chan worktreeInstallDepsResult, 1)
	go func() {
		res, _ := installWorktreeDeps(context.Background(), fx.Req)
		done <- res
	}()
	waitForInstalls(t, fake, 1)
	file := filepath.Join(fx.nodeModules(), "dep", "index.js")
	for deadline := time.Now().Add(30 * time.Second); !fileExistsForInstallTest(file); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("npm never wrote a node_modules")
		}
	}
	// What keeps a folder from being deleted: on Windows an open file in it,
	// elsewhere the permission of the folder above.
	if runtime.GOOS == "windows" {
		held, err := os.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = held.Close() })
	} else {
		if err := os.Chmod(fx.Worktree, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(fx.Worktree, 0o755) })
	}
	res := <-done
	if res.Outcome != installOutcomeFailed || res.Reason != installReasonCleanupFailed || res.Marked ||
		!strings.Contains(res.Detail, "node_modules") || len(res.Detail) > installDetailSize {
		t.Fatalf("res = %+v, want failed cleanup_failed and a detail that names the folder", res)
	}
	if !fileExistsForInstallTest(fx.nodeModules()) {
		t.Fatal("node_modules is gone, so the cleanup did not fail")
	}
}

// requireFakeChildGone: what npm started is killed with it.
func requireFakeChildGone(t *testing.T, fake fakeNodeInstall) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(fake.Bin, fakeNodeChild))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.ParseInt(string(raw), 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	for range 100 {
		if alive, err := process.PidExists(int32(pid)); err == nil && !alive {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("process %d outlived npm", pid)
}

// ─── one at a time, and the removal fence ───────────────────────────────────

func TestInstallAndRemovalExcludeEachOther(t *testing.T) {
	fx := newInstallFixture(t)
	fake := newFakeNode(t, filepath.Join(fx.Base, "node"), fakeNode{Mode: "wait"})
	featureDir := filepath.Dir(fx.Worktree)

	release, _, ok := fenceFeatureFolder(featureDir)
	if !ok {
		t.Fatal("the feature folder is already in use")
	}
	res := fx.install(t)
	release()
	if res.Outcome != installOutcomeBusy || len(fake.calls(t)) > 0 {
		t.Fatalf("res = %+v, want busy and node never run while a removal holds the folder", res)
	}

	done := make(chan worktreeInstallDepsResult, 1)
	go func() {
		res, _ := installWorktreeDeps(context.Background(), fx.Req)
		done <- res
	}()
	waitForInstalls(t, fake, 1)
	second := fx.install(t)
	removed, rerr := removeWorktree(context.Background(), fx.removeReq(fx.Req.Path))
	wtWrite(t, filepath.Join(fake.Bin, fakeNodeRelease), "")
	requireInstalled(t, <-done)
	if second.Outcome != installOutcomeBusy {
		t.Fatalf("a second install answered %+v, want busy", second)
	}
	if rerr != nil {
		t.Fatalf("a removal during an install: %v", rerr)
	}
	assertRemoveBusy(t, removed, worktreeBusyCommand)
	if n := fake.installs(t); n != 1 {
		t.Fatalf("npm ci ran %d times, want 1", n)
	}

	if release, hit, ok := fenceFeatureFolder(featureDir); !ok {
		t.Fatalf("the install kept its registration (%s)", hit)
	} else {
		release()
	}
}

// ─── the wire ───────────────────────────────────────────────────────────────

// Contract pin: shared-constants WORKTREE_DEPS_REASONS, WORKTREE_DEPS_PLANS and
// the field names terminal-service reads (build plan cards T6.1 and T6.6).
func TestInstallVocabularyIsTheSharedOne(t *testing.T) {
	for got, want := range map[string]string{
		installReasonNotCertified:        "not_certified",
		installReasonNotRegistered:       "not_registered",
		installReasonLockfileMissing:     "lockfile_missing",
		installReasonLockfileUnreadable:  "lockfile_unreadable",
		installReasonLockfileTooOld:      "lockfile_too_old",
		installReasonOtherPackageManager: "other_package_manager",
		installReasonGitDependency:       "git_dependency",
		installReasonNonHTTPSResolved:    "non_https_resolved",
		installReasonExternalLink:        "external_link",
		installReasonNpmrcUnreadable:     "npmrc_unreadable",
		installReasonNpmrcKeyNotAllowed:  "npmrc_key_not_allowed",
		installReasonUnmanagedDirectory:  "unmanaged_directory",
		installReasonTreeChanged:         "tree_changed",
		installReasonDiskLow:             "disk_low",
		installReasonNpmNotFound:         "npm_not_found",
		installReasonNpmShim:             "npm_shim",
		installReasonNpmTooOld:           "npm_too_old",
		installReasonNpmExit:             "npm_exit",
		installReasonIdleTimeout:         "idle_timeout",
		installReasonTimeout:             "timeout",
		installReasonCleanupFailed:       "cleanup_failed",
		installOutcomeInstalled:          "installed",
		installOutcomeDeclined:           "declined",
		installOutcomeFailed:             "failed",
		installOutcomeBusy:               "busy",
		worktreeInstallDepsCommand:       "__worktree_install_deps__",
	} {
		if got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
	if want := (worktreeDepsSpec{Ecosystem: "npm", Dir: "node_modules", Lockfile: "package-lock.json",
		InstallOptions: "npm-ci-noscripts@1", Method: "install"}); worktreeInstallSpec != want {
		t.Errorf("spec = %+v, want %+v", worktreeInstallSpec, want)
	}
}

func TestInstallCommandAnswersOnTheWire(t *testing.T) {
	fx := newInstallFixture(t)
	newFakeNode(t, filepath.Join(fx.Base, "node"), fakeNode{Mode: "install"})
	args, err := json.Marshal(map[string]any{
		"root": fx.Root, "mainRepo": fx.MainRepo, "path": fx.Req.Path, "manager": "npm", "dir": "node_modules",
		"lockfile": "package-lock.json", "plan": "npm-ci-noscripts@1", "minFreeMB": 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := runInterceptedDeviceCommand(context.Background(), &Config{CommandSecret: "s3cret"},
		commandMsg{Command: worktreeInstallDepsCommand, Args: []string{string(args)}})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v in %s", err, out)
	}
	if got["outcome"] != "installed" || got["marked"] != true || got["treeDigestComplete"] != true || got["exitCode"] != 0.0 ||
		got["npmVersion"] != "10.8.3" || got["files"] != 1.0 || got["lockfileSha256"] == nil || got["outputTail"] == nil {
		t.Fatalf("answer = %s", out)
	}
	for _, key := range []string{"durationMs", "sizeBytes"} {
		if _, ok := got[key].(float64); !ok {
			t.Fatalf("answer = %s, want %s", out, key)
		}
	}
}
