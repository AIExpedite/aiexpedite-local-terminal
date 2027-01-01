// File: worktree_install.go
// -----------------------------------------------------------------------------
// `__worktree_install_deps__`: installs one worktree's npm dependencies without
// running anything the repository wrote
// (PARALLEL_RUNS_AND_COMPUTER_MAINTENANCE_PLAN.md §4.3.1; build plan card T6.5).
//
// The repository is not trusted and nobody watches the install, so:
//
//   - the command comes from the plan id, never from the request, and the limits
//     are this file's own;
//   - the lockfile, package.json and .npmrc are checked before anything runs,
//     and a check that fails answers `declined`;
//   - npm runs with --ignore-scripts, and its process may not start a program
//     (installGuardScript);
//   - npm's environment is built from nothing (worktreeInstallEnv), so no
//     variable of the owner's reaches a host the repository names;
//   - a node_modules this command cannot prove it made is never replaced, and
//     never marked.
// -----------------------------------------------------------------------------

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/shirou/gopsutil/v4/disk"
)

// worktreeDepsPlanNpmCI is shared-constants
// WORKTREE_DEPS_PLAN_IDS.NPM_CI_NO_SCRIPTS_V1. A plan id names ONE fixed
// command, so a changed command is a new id.
const worktreeDepsPlanNpmCI = "npm-ci-noscripts@1"

// worktreeInstallSpec is the plan as reconcileDeps and the provenance marker
// see it (shared-constants WORKTREE_DEPS_PLANS).
var worktreeInstallSpec = worktreeDepsSpec{
	Ecosystem:      "npm",
	Dir:            "node_modules",
	Lockfile:       "package-lock.json",
	InstallOptions: worktreeDepsPlanNpmCI,
	Method:         "install",
}

// npmCIArgs is the plan's npm command. `http` prints a line per download, which
// is what the idle limit watches.
var npmCIArgs = []string{"ci", "--ignore-scripts", "--no-audit", "--no-fund", "--no-update-notifier", "--loglevel=http"}

const (
	installOutcomeInstalled = "installed"
	installOutcomeDeclined  = "declined"
	installOutcomeFailed    = "failed"
	installOutcomeBusy      = "busy"
)

// The reasons are shared-constants WORKTREE_DEPS_REASONS, word for word: they
// are persisted on a registry row, so renaming one is a data migration.
const (
	// Declined: npm ci did not run.
	installReasonNotCertified        = "not_certified"
	installReasonNotRegistered       = "not_registered"
	installReasonLockfileMissing     = "lockfile_missing"
	installReasonLockfileUnreadable  = "lockfile_unreadable"
	installReasonLockfileTooOld      = "lockfile_too_old"
	installReasonOtherPackageManager = "other_package_manager"
	installReasonGitDependency       = "git_dependency"
	installReasonNonHTTPSResolved    = "non_https_resolved"
	installReasonExternalLink        = "external_link"
	installReasonNpmrcUnreadable     = "npmrc_unreadable"
	installReasonNpmrcKeyNotAllowed  = "npmrc_key_not_allowed"
	installReasonUnmanagedDirectory  = "unmanaged_directory"
	installReasonTreeChanged         = "tree_changed"
	installReasonDiskLow             = "disk_low"
	installReasonNpmNotFound         = "npm_not_found"
	installReasonNpmShim             = "npm_shim"
	installReasonNpmTooOld           = "npm_too_old"
	// Failed: npm ci ran.
	installReasonNpmExit       = "npm_exit"
	installReasonIdleTimeout   = "idle_timeout"
	installReasonTimeout       = "timeout"
	installReasonCleanupFailed = "cleanup_failed"
)

// The limits are this computer's, never a request's. Only tests change them.
var (
	worktreeInstallTotalLimit = 9 * time.Minute
	worktreeInstallIdleLimit  = 3 * time.Minute
)

const (
	npmVersionProbeLimit  = 30 * time.Second
	minInstallNpmMajor    = 9
	maxNpmrcBytes         = 64 << 10
	installOutputTailSize = 4 << 10
	installDetailSize     = 400
)

// worktreeInstallExtraEnv is a test seam, never set in production: the fixtures'
// registry has a certificate only NODE_EXTRA_CA_CERTS can name.
var worktreeInstallExtraEnv []string

// worktreeInstallMu lets one install run at a time on this computer.
var worktreeInstallMu sync.Mutex

type worktreeInstallDepsRequest struct {
	Root      string `json:"root"`
	MainRepo  string `json:"mainRepo"`
	Path      string `json:"path"`
	Manager   string `json:"manager"`
	Dir       string `json:"dir"`
	Lockfile  string `json:"lockfile"`
	Plan      string `json:"plan"`
	MinFreeMB int64  `json:"minFreeMB"`
}

type worktreeInstallDepsResult struct {
	Outcome string `json:"outcome"`
	Reason  string `json:"reason,omitempty"`
	// Detail says what the reason is about: a lockfile entry, an .npmrc key.
	// Never an .npmrc value.
	Detail             string `json:"detail,omitempty"`
	DurationMs         int64  `json:"durationMs"`
	SizeBytes          int64  `json:"sizeBytes"`
	Files              int    `json:"files"`
	Marked             bool   `json:"marked"`
	LockfileSha256     string `json:"lockfileSha256,omitempty"`
	TreeDigestComplete bool   `json:"treeDigestComplete"`
	NpmVersion         string `json:"npmVersion,omitempty"`
	ExitCode           *int   `json:"exitCode,omitempty"`
	OutputTail         string `json:"outputTail,omitempty"`
}

// installRefusal is a reason not to run npm, and what it is about.
type installRefusal struct {
	Reason string
	Detail string
}

func refuseInstall(reason, format string, args ...any) *installRefusal {
	return &installRefusal{Reason: reason, Detail: installDetail(fmt.Sprintf(format, args...))}
}

// installDetail bounds a detail: a repository chooses how long its names are.
func installDetail(s string) string {
	return strings.ToValidUTF8(truncateString(s, installDetailSize), "")
}

func installWorktreeDeps(ctx context.Context, req worktreeInstallDepsRequest) (worktreeInstallDepsResult, error) {
	started := time.Now()
	res, err := installWorktreeDepsOnce(ctx, req)
	res.DurationMs = time.Since(started).Milliseconds()
	if err == nil {
		logLocalOnly("[worktree-deps] %s: %s %s after %s", req.Path, res.Outcome, res.Reason, time.Since(started).Round(time.Second))
	}
	return res, err
}

func installWorktreeDepsOnce(ctx context.Context, req worktreeInstallDepsRequest) (worktreeInstallDepsResult, error) {
	ctx, cancel := context.WithTimeout(ctx, worktreeInstallTotalLimit)
	defer cancel()

	var res worktreeInstallDepsResult
	wt, err := resolveWorktreePath(req.Root, req.Path)
	if err != nil {
		return res, err
	}
	mainRepo, err := resolveMainRepoPath(req.MainRepo)
	if err != nil {
		return res, err
	}

	if !worktreeInstallMu.TryLock() {
		res.Outcome = installOutcomeBusy
		return res, nil
	}
	defer worktreeInstallMu.Unlock()
	// Registered for the whole install: a removal that holds the folder refuses
	// this, and one that comes later answers busy `command`.
	liveKey := liveWorkDirCommandKey(worktreeInstallDepsCommand)
	if err := registerLiveWorkDir(liveKey, filepath.Dir(wt.Abs)); err != nil {
		res.Outcome = installOutcomeBusy
		return res, nil
	}
	defer releaseLiveWorkDir(liveKey)

	decline := func(r *installRefusal) (worktreeInstallDepsResult, error) {
		// A check that was cut short found nothing out.
		if err := ctx.Err(); err != nil {
			return res, fmt.Errorf("the checks ran out of time before npm started: %w", err)
		}
		res.Outcome, res.Reason, res.Detail = installOutcomeDeclined, r.Reason, r.Detail
		return res, nil
	}

	registered := false
	if wt.Exists {
		entries, err := wtListWorktrees(ctx, mainRepo)
		if err != nil {
			return res, err
		}
		_, registered = wtFindWorktree(entries, wt.Abs)
	}
	if !registered {
		return decline(refuseInstall(installReasonNotRegistered, "git does not list %s", wt.Rel))
	}
	if req.Plan != worktreeDepsPlanNpmCI || req.Manager != "npm" ||
		req.Dir != worktreeInstallSpec.Dir || req.Lockfile != worktreeInstallSpec.Lockfile {
		return decline(refuseInstall(installReasonNotCertified, "no certified plan %q for %q", req.Plan, req.Manager))
	}
	lock, refusal := checkInstallPackages(wt)
	if refusal != nil {
		return decline(refusal)
	}
	res.LockfileSha256 = lock.Digest
	// The PATH a setup step has just changed (path_refresh.go).
	refreshCommandPath()
	owner := os.Environ()
	projectRC := filepath.Join(wt.Abs, ".npmrc")
	if refusal := checkInstallNpmrc(projectRC); refusal != nil {
		return decline(refusal)
	}
	trees, refusal := checkInstallTrees(ctx, wt, lock.Folders)
	if refusal != nil {
		return decline(refusal)
	}
	if req.MinFreeMB > 0 {
		if usage, err := disk.Usage(wt.Abs); err == nil && int64(usage.Free>>20) < req.MinFreeMB {
			return decline(refuseInstall(installReasonDiskLow, "%d MB free, %d needed", usage.Free>>20, req.MinFreeMB))
		}
	}

	// npm's own working files: an empty folder for the version probe to run in,
	// and the guard.
	scratch, err := os.MkdirTemp("", "aix-deps-")
	if err != nil {
		return res, err
	}
	defer os.RemoveAll(scratch)
	guard := filepath.Join(scratch, "guard", "no-programs.cjs")
	probeDir := filepath.Join(scratch, "empty")
	for _, dir := range []string{filepath.Dir(guard), probeDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			return res, err
		}
	}
	if err := os.WriteFile(guard, []byte(installGuardScript), 0o600); err != nil {
		return res, err
	}

	base := worktreeInstallEnv(owner)
	npm, refusal := findInstallNpm(installEnvValue(base, "PATH"))
	if refusal != nil {
		return decline(refusal)
	}
	npm.Guard = guard
	version, refusal := npm.probeVersion(ctx, probeDir, append(base, worktreeInstallExtraEnv...))
	res.NpmVersion = version
	if refusal != nil {
		return decline(refusal)
	}

	userRC := ""
	if home := installHome(base); home != "" {
		userRC = filepath.Join(home, ".npmrc")
	}
	globalRC := npm.globalConfig(userRC, base)
	env := worktreeInstallEnv(owner, projectRC, userRC, globalRC)
	tokens := env[len(base):]

	if err := ctx.Err(); err != nil {
		return res, fmt.Errorf("the checks ran out of time before npm started: %w", err)
	}
	// Before npm runs, and also when node_modules is gone: a marker left behind
	// would vouch for a tree a crash half-wrote.
	for _, tree := range trees {
		if err := removeDepsMarker(tree.Abs); err != nil {
			return res, err
		}
	}
	// --prefix: npm otherwise looks for a workspace root in every folder above,
	// and would install there. --globalconfig: the file scanned above is the one
	// npm reads.
	args := append(slices.Clone(npmCIArgs), "--prefix="+wt.Abs, "--globalconfig="+globalRC)
	run := npm.run(ctx, wt.Abs, append(env, worktreeInstallExtraEnv...), args)
	res.ExitCode = &run.ExitCode
	res.OutputTail = installOutputTail(run.Output, tokens)

	reason := run.Reason
	if reason == "" {
		reason = ensureInstalledTree(trees[0].Abs, lock.NeedsTree)
	}
	if reason != "" {
		res.Outcome, res.Reason = installOutcomeFailed, reason
		if err := removeInstalledTrees(wt, trees); err != nil {
			res.Reason, res.Detail = installReasonCleanupFailed, installDetail(err.Error())
		}
		return res, nil
	}

	res.Outcome = installOutcomeInstalled
	if err := markInstalledTrees(ctx, wt, trees, lock.Digest, &res); err != nil {
		res.Detail = installDetail(err.Error())
	}
	return res, nil
}

// ─── package.json and package-lock.json ─────────────────────────────────────

// installLock is what the checks keep of package-lock.json.
type installLock struct {
	Digest string
	// Folders are the workspace folders, outside node_modules. npm ci empties
	// and fills each one's own node_modules too.
	Folders []string
	// NeedsTree: at least one package has to be installed.
	NeedsTree bool
}

// addFolder keeps the workspace folder rel is, or is installed under. It
// reports false when a link is on the way to it.
func (l *installLock) addFolder(wt resolvedWorktreePath, rel string) bool {
	folder, _, _ := strings.Cut("/"+rel+"/", "/node_modules/")
	folder = strings.Trim(folder, "/")
	if folder == "" || folder == "." || slices.Contains(l.Folders, folder) {
		return true
	}
	if refuseLinkedComponents(wt.Abs, folder) != nil {
		return false
	}
	l.Folders = append(l.Folders, folder)
	return true
}

var errNotPlainFile = errors.New("not a regular file")

// readPlainFile reads a file that must not be a link.
func readPlainFile(p string, max int64) ([]byte, error) {
	info, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if isWorktreeLink(info, p) || !info.Mode().IsRegular() {
		return nil, errNotPlainFile
	}
	if info.Size() > max {
		return nil, fmt.Errorf("%s exceeds %d bytes", filepath.Base(p), max)
	}
	return readBoundedFile(p)
}

// jsonFields decodes one JSON object by its exact keys. encoding/json matches a
// struct's fields in any case and npm does not, so with a struct (lockfileDoc)
// a `"Resolved"` would hide the `"resolved"` that npm acts on.
func jsonFields(raw []byte) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	err := json.Unmarshal(raw, &fields)
	return fields, err
}

// jsonField reads one field of it; an absent or null field is the zero value.
func jsonField[T any](fields map[string]json.RawMessage, key string) (v T, err error) {
	if raw, ok := fields[key]; ok {
		err = json.Unmarshal(raw, &v)
	}
	return v, err
}

// installGitPrefixes are the `resolved` forms npm fetches with git.
var installGitPrefixes = []string{"git+", "git:", "git@", "ssh:", "github:"}

// installPlainSpec is `<name>@<version>`, which npm asks the registry for when
// an entry has no `resolved`. Anything else there is a URL or a folder.
var installPlainSpec = regexp.MustCompile(`^(@[^/@:\s]+/)?[^/@:\s]+@v?\d+\.\d+\.\d+[0-9A-Za-z.+-]*$`)

// checkInstallPackages checks package.json and package-lock.json.
func checkInstallPackages(wt resolvedWorktreePath) (installLock, *installRefusal) {
	var lock installLock
	raw, err := readPlainFile(filepath.Join(wt.Abs, worktreeInstallSpec.Lockfile), maxLockfileBytes)
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, errNotPlainFile):
		return lock, refuseInstall(installReasonLockfileMissing, "no package-lock.json file at the worktree root")
	case err != nil:
		return lock, refuseInstall(installReasonLockfileUnreadable, "%v", err)
	}
	sum := sha256.Sum256(raw)
	lock.Digest = hex.EncodeToString(sum[:])

	manifest, refusal := checkInstallPackageManager(wt)
	if refusal != nil {
		return lock, refusal
	}

	unreadable := func(what string, err error) (installLock, *installRefusal) {
		return lock, refuseInstall(installReasonLockfileUnreadable, "%s: %v", what, err)
	}
	doc, err := jsonFields(bytes.TrimPrefix(raw, utf8BOM))
	if err != nil {
		return unreadable("package-lock.json", err)
	}
	lockVersion, err := jsonField[float64](doc, "lockfileVersion")
	if err != nil {
		return unreadable("lockfileVersion", err)
	}
	packages, err := jsonField[map[string]json.RawMessage](doc, "packages")
	if err != nil {
		return unreadable("packages", err)
	}
	// Without `packages` npm reads the version 1 `dependencies`, whatever the
	// version says.
	if lockVersion < 2 || packages == nil {
		return lock, refuseInstall(installReasonLockfileTooOld, "lockfileVersion %v", lockVersion)
	}

	// Sorted, so a lockfile always gets the same answer.
	for _, key := range slices.Sorted(maps.Keys(packages)) {
		if key == "" {
			continue
		}
		// Go decodes half of a surrogate pair as U+FFFD and npm keeps it, so
		// two entries of npm's can be one here, the other one unchecked.
		if strings.ContainsRune(key, utf8.RuneError) {
			return unreadable(key, errors.New("not valid Unicode"))
		}
		entry, err := jsonFields(packages[key])
		if err != nil {
			return unreadable(key, err)
		}
		link, err1 := jsonField[bool](entry, "link")
		optional, err2 := jsonField[bool](entry, "optional")
		resolved, err3 := jsonField[string](entry, "resolved")
		name, err4 := jsonField[string](entry, "name")
		version, err5 := jsonField[string](entry, "version")
		if err := errors.Join(err1, err2, err3, err4, err5); err != nil {
			return unreadable(key, err)
		}

		rel, inside := lockPathInside(key)
		if !inside || !lock.addFolder(wt, rel) {
			return lock, refuseInstall(installReasonExternalLink, "%s", key)
		}
		packaged := strings.Contains("/"+rel+"/", "/node_modules/")
		if packaged && !optional {
			lock.NeedsTree = true
		}
		if binBehindLink(wt, rel, packaged, entry["bin"]) {
			return lock, refuseInstall(installReasonExternalLink, "the bin of %s", key)
		}

		if link {
			target, inside := lockPathInside(resolved)
			if !inside || refuseLinkedComponents(wt.Abs, target) != nil || !lock.addFolder(wt, target) {
				return lock, refuseInstall(installReasonExternalLink, "%s", key)
			}
			if target == "." && rootBinBehindLink(wt, manifest) {
				return lock, refuseInstall(installReasonExternalLink, "the bin of package.json, which %s leads to", key)
			}
			continue
		}
		source := strings.ToLower(resolved)
		switch {
		case source == "":
			if name == "" {
				name = "package"
			}
			if packaged && version != "" && !installPlainSpec.MatchString(name+"@"+version) {
				return lock, refuseInstall(installReasonNonHTTPSResolved, "%s", key)
			}
		case slices.ContainsFunc(installGitPrefixes, func(p string) bool { return strings.HasPrefix(source, p) }):
			return lock, refuseInstall(installReasonGitDependency, "%s", key)
		case !strings.HasPrefix(source, "https://"):
			return lock, refuseInstall(installReasonNonHTTPSResolved, "%s", key)
		}
	}
	return lock, nil
}

// binBehindLink reports whether a program of a packages entry is reached
// through a link, or through a node_modules, where npm may make one. npm makes
// every program executable: on macOS and Linux that would change the mode of
// whatever file of the owner's the link names.
func binBehindLink(wt resolvedWorktreePath, rel string, packaged bool, raw json.RawMessage) bool {
	var bin any
	if len(raw) == 0 || json.Unmarshal(raw, &bin) != nil {
		return false
	}
	var files []any
	switch bin := bin.(type) {
	case string:
		files = []any{bin}
	case []any:
		files = bin
	case map[string]any:
		files = slices.Collect(maps.Values(bin))
	}
	return slices.ContainsFunc(files, func(f any) bool {
		file, _ := f.(string)
		file = path.Join("/", strings.ReplaceAll(file, `\`, "/")) // as npm reads it: `..` stops at the folder
		return slices.ContainsFunc(strings.Split(file, "/"), isNodeModules) ||
			!packaged && refuseLinkedComponents(wt.Abs, rel+file) != nil
	})
}

// rootBinBehindLink is binBehindLink for the root, for a package that depends
// on itself. npm takes the root's programs from package.json, not from the
// lockfile. Without a bin they are the files under directories.bin, which some
// versions of npm also read through a link there, so that is never accepted.
func rootBinBehindLink(wt resolvedWorktreePath, manifest map[string]json.RawMessage) bool {
	directories, err := jsonField[map[string]json.RawMessage](manifest, "directories")
	return err == nil && len(directories["bin"]) > 0 || binBehindLink(wt, "", false, manifest["bin"])
}

// isNodeModules is true in any case: most Macs and every Windows take
// NODE_MODULES for the same folder.
func isNodeModules(name string) bool { return strings.EqualFold(name, "node_modules") }

// checkInstallPackageManager declines a repository that is not npm's, and
// answers the fields of package.json for one that is.
func checkInstallPackageManager(wt resolvedWorktreePath) (map[string]json.RawMessage, *installRefusal) {
	raw, err := readPlainFile(filepath.Join(wt.Abs, "package.json"), maxLockfileBytes)
	if err != nil {
		return nil, refuseInstall(installReasonNotCertified, "package.json: %v", err)
	}
	manifest, err := jsonFields(bytes.TrimPrefix(raw, utf8BOM))
	if err != nil {
		return nil, refuseInstall(installReasonNotCertified, "package.json: %v", err)
	}
	if manager, err := jsonField[string](manifest, "packageManager"); err != nil || (manager != "" && !strings.HasPrefix(manager, "npm@")) {
		return nil, refuseInstall(installReasonOtherPackageManager, "packageManager %s", manager)
	}
	for _, name := range []string{"yarn.lock", "pnpm-lock.yaml", "bun.lock", "bun.lockb"} {
		if _, err := os.Lstat(filepath.Join(wt.Abs, name)); err == nil {
			return nil, refuseInstall(installReasonOtherPackageManager, "%s", name)
		}
	}
	// npm reads it in place of package-lock.json, and nothing here checked it.
	if _, err := os.Lstat(filepath.Join(wt.Abs, "npm-shrinkwrap.json")); err == nil {
		return nil, refuseInstall(installReasonNotCertified, "npm-shrinkwrap.json")
	}
	return manifest, nil
}

// lockPathInside cleans a path of a lockfile, which is relative to the worktree
// with forward slashes, and reports whether it stays inside. A node_modules in
// another case is refused: npm takes it for a folder of the repository.
func lockPathInside(p string) (string, bool) {
	if strings.HasPrefix(p, "/") || strings.ContainsAny(p, `\:`) {
		return "", false
	}
	p = path.Clean(p)
	if slices.ContainsFunc(strings.Split(p, "/"), func(part string) bool { return part != "node_modules" && isNodeModules(part) }) {
		return "", false
	}
	return p, p != ".." && !strings.HasPrefix(p, "../")
}

// ─── node_modules ───────────────────────────────────────────────────────────

// checkInstallTrees declines unless every node_modules npm ci would empty, the
// worktree root's and each workspace folder's, is absent or provably this
// command's own, untouched. It returns them all by their paths in the worktree,
// the root's first.
func checkInstallTrees(ctx context.Context, wt resolvedWorktreePath, folders []string) ([]installTree, *installRefusal) {
	var trees []installTree
	for _, folder := range append([]string{""}, folders...) {
		rel := path.Join(folder, worktreeInstallSpec.Dir)
		tree := installTree{Rel: rel, Abs: filepath.Join(wt.Abs, filepath.FromSlash(rel))}
		exists, refusal := plainDirExists(tree.Abs)
		if refusal != nil {
			return nil, refusal
		}
		if exists {
			cand, err := resolveInsideWorktree(wt, rel)
			if err != nil {
				return nil, refuseInstall(installReasonUnmanagedDirectory, "%v", err)
			}
			if marker, err := readDepsMarker(cand.Abs); err != nil || marker == nil {
				return nil, refuseInstall(installReasonUnmanagedDirectory, "%s has no provenance marker", rel)
			}
			if v := evaluateEvictionCandidate(ctx, wt, rel, cand); v.Reason != evictReasonEvictable {
				return nil, refuseInstall(installReasonTreeChanged, "%s: %s: %s", rel, v.Reason, v.Detail)
			}
		}
		trees = append(trees, tree)
	}
	return trees, nil
}

// installTree is one node_modules npm ci fills.
type installTree struct {
	Rel string // slash-separated, in the worktree
	Abs string
}

// markInstalledTrees records what this install made, in a marker for each tree
// and in res. The root's marker is the one an ensure reads, so it comes last:
// an error on the way leaves the install unmarked. When ctx ends first the
// marker has no content digest: the install is ready, and never replaced.
func markInstalledTrees(ctx context.Context, wt resolvedWorktreePath, trees []installTree, lockDigest string, res *worktreeInstallDepsResult) error {
	files, size, complete := 0, int64(0), true
	for _, tree := range slices.Backward(trees) {
		if exists, _ := plainDirExists(tree.Abs); !exists {
			continue
		}
		spec := worktreeInstallSpec
		spec.Dir = tree.Rel
		marker, err := recordDepsMarker(ctx, wt, spec, tree.Abs, lockDigest)
		if err != nil {
			return err
		}
		complete = complete && marker.TreeDigestComplete
		for _, e := range marker.Baseline {
			if !e.Dir && !e.Link {
				files++
				size += e.Size
			}
		}
	}
	res.Marked, res.TreeDigestComplete, res.Files, res.SizeBytes = true, complete, files, size
	return nil
}

// plainDirExists reports whether dir is there. A link or a file there is not
// npm's to empty: npm ci deletes what a linked node_modules points at.
func plainDirExists(dir string) (bool, *installRefusal) {
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, refuseInstall(installReasonUnmanagedDirectory, "%v", err)
	}
	if isWorktreeLink(info, dir) || !info.IsDir() {
		return false, refuseInstall(installReasonUnmanagedDirectory, "%s is not a directory of its own", dir)
	}
	return true, nil
}

// ensureInstalledTree answers the failure of an npm ci that exited 0 without a
// node_modules. npm makes none for a project with no packages; an empty one
// then carries the marker that says so.
func ensureInstalledTree(nodeModules string, needsTree bool) string {
	exists, refusal := plainDirExists(nodeModules)
	switch {
	case refusal != nil:
		return installReasonNpmExit
	case exists:
		return ""
	case needsTree || os.Mkdir(nodeModules, 0o755) != nil:
		return installReasonNpmExit
	}
	return ""
}

// removeInstalledTrees deletes what a failed install left. Windows refuses a
// file something still has open, and a killed npm's files are let go a moment
// later, so it tries more than once: a tree left behind has no marker, and no
// later install would touch it.
func removeInstalledTrees(wt resolvedWorktreePath, trees []installTree) error {
	var err error
	for attempt := range 5 {
		if attempt > 0 {
			time.Sleep(500 * time.Millisecond)
		}
		err = nil
		for _, tree := range trees {
			rerr := refuseLinkedComponents(wt.Abs, path.Dir(tree.Rel))
			if rerr == nil {
				_, rerr = linkSafeRemoveAll(tree.Abs)
			}
			err = errors.Join(err, rerr)
		}
		if err == nil {
			return nil
		}
	}
	return err
}

// ─── .npmrc and the environment ─────────────────────────────────────────────

type npmrcLine struct {
	Key   string
	Value string
}

// readNpmrc reads an .npmrc as lines of key and value. An absent file has none.
//
// It trims only spaces and tabs: npm trims more, so a key behind any other
// blank reads here as one nobody allows.
func readNpmrc(p string) ([]npmrcLine, error) {
	if p == "" {
		return nil, errors.New("no home directory")
	}
	raw, err := readPlainFile(p, maxNpmrcBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var lines []npmrcLine
	for line := range strings.FieldsFuncSeq(string(raw), func(r rune) bool { return r == '\r' || r == '\n' }) {
		line = strings.Trim(line, " \t")
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		key, value, _ := strings.Cut(line, "=")
		lines = append(lines, npmrcLine{Key: strings.Trim(key, " \t"), Value: strings.Trim(value, " \t")})
	}
	return lines, nil
}

// npmrcRef is a reference to an environment variable, `${NAME}` or `${NAME?}`.
var npmrcRef = regexp.MustCompile(`\$\{([^${}]+)\}`)

func npmrcRefs(s string) []string {
	var names []string
	for _, m := range npmrcRef.FindAllStringSubmatch(s, -1) {
		// The system reads a name up to a NUL, so node gives npm NAME for
		// `${NAME<NUL>x}`.
		name, _, _ := strings.Cut(strings.TrimSuffix(m[1], "?"), "\x00")
		names = append(names, name)
	}
	return names
}

// installNpmrcKey is every key a repository's .npmrc may set. What is left out
// matters as much: `ignore-scripts`, `script-shell`, `git`, `proxy`, `cafile`.
var installNpmrcKey = regexp.MustCompile(
	`^(registry|@[A-Za-z0-9._~-]+:registry|//[A-Za-z0-9.-]+(:[0-9]{1,5})?/:_authToken|legacy-peer-deps|save-exact|engine-strict)$`)

// checkInstallNpmrc checks the worktree's .npmrc.
func checkInstallNpmrc(p string) *installRefusal {
	lines, err := readNpmrc(p)
	if err != nil {
		return refuseInstall(installReasonNpmrcUnreadable, ".npmrc: %v", err)
	}
	for _, line := range lines {
		// A line without `=` is all key, and may hold a value after a blank.
		name, _, _ := strings.Cut(strings.ReplaceAll(line.Key, "\t", " "), " ")
		// A backslash can spell a reference npm sees and npmrcRef does not.
		if !installNpmrcKey.MatchString(line.Key) || strings.Contains(line.Value, `\`) {
			return refuseInstall(installReasonNpmrcKeyNotAllowed, "%s", name)
		}
		// npm is given these whatever the token rule says, and a proxy's
		// address can hold a password.
		for _, ref := range npmrcRefs(line.Value) {
			if isInstallBaseEnv(ref) {
				return refuseInstall(installReasonNpmrcKeyNotAllowed, "%s", name)
			}
		}
		// The owner's token for a host goes to that host over whatever scheme
		// the registry names.
		if strings.HasSuffix(line.Key, "registry") &&
			!strings.HasPrefix(strings.ToLower(strings.Trim(line.Value, `"'`)), "https://") {
			return refuseInstall(installReasonNonHTTPSResolved, "%s", name)
		}
	}
	return nil
}

// installBaseEnvNames is what npm is given of the owner's environment. None of
// it is a secret, a proxy's address excepted (checkInstallNpmrc).
func installBaseEnvNames() []string {
	names := []string{"PATH",
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
		"npm_config_cache", "NPM_CONFIG_CACHE"}
	if runtime.GOOS == "windows" {
		// The last five are what Node needs to start.
		return append(names, "USERPROFILE", "HOMEDRIVE", "HOMEPATH", "APPDATA", "LOCALAPPDATA", "TEMP", "TMP",
			"SystemRoot", "SystemDrive", "WINDIR", "ComSpec", "PATHEXT")
	}
	return append(names, "HOME", "TMPDIR")
}

// envNameKey is a variable's name as the system compares it.
func envNameKey(name string) string {
	if runtime.GOOS == "windows" {
		return strings.ToUpper(name)
	}
	return name
}

func isInstallBaseEnv(name string) bool {
	return slices.ContainsFunc(installBaseEnvNames(), func(n string) bool { return envNameKey(n) == envNameKey(name) })
}

// installEnvValue reads one variable of an environment list.
func installEnvValue(env []string, name string) string {
	for _, kv := range env {
		if n, v, _ := strings.Cut(kv, "="); envNameKey(n) == envNameKey(name) {
			return v
		}
	}
	return ""
}

// installHome is the home directory npm works out from env.
func installHome(env []string) string {
	if runtime.GOOS == "windows" {
		return installEnvValue(env, "USERPROFILE")
	}
	return installEnvValue(env, "HOME")
}

// worktreeInstallEnv is npm's whole environment: of owner, the desktop app's
// own environment, the base list and then the registry tokens that the npmrc
// files may use (installTokenNames). Nothing else of the owner's gets in.
func worktreeInstallEnv(owner []string, npmrcs ...string) []string {
	var env, tokens []string
	allowed := installTokenNames(npmrcs)
	for _, kv := range owner {
		name, value, ok := strings.Cut(kv, "=")
		switch {
		case !ok || name == "": // Windows keeps a drive's directory in `=C:`
		case isInstallBaseEnv(name):
			if envNameKey(name) == "PATH" {
				// A relative entry would be looked up in the worktree.
				dirs := slices.DeleteFunc(filepath.SplitList(value), func(d string) bool { return !filepath.IsAbs(d) })
				value = strings.Join(dirs, string(os.PathListSeparator))
			}
			env = append(env, name+"="+value)
		case allowed[envNameKey(name)]:
			tokens = append(tokens, kv)
		}
	}
	if runtime.GOOS == "windows" {
		env = append(env, "NoDefaultCurrentDirectoryInExePath=1")
	}
	return append(env, tokens...)
}

// installTokenNames is the token rule: a variable reaches npm only when its name
// says that it is a credential (isTokenEnvName) and every reference to it, in
// the worktree's, the user's and the global npmrc, is in the value of an auth
// line of npm's own registry or GitHub's. A repository that also names it for
// another host gets nothing. A file that is there and cannot be read might hold
// such a reference, so then no variable is passed.
func installTokenNames(npmrcs []string) map[string]bool {
	names := map[string]bool{}
	withheld := map[string]bool{}
	for _, p := range npmrcs {
		lines, err := readNpmrc(p)
		if err != nil {
			return nil
		}
		for _, line := range lines {
			for _, ref := range npmrcRefs(line.Key) {
				withheld[envNameKey(ref)] = true
			}
			for _, ref := range npmrcRefs(line.Value) {
				if isTokenRegistryAuthKey(line.Key) && isTokenEnvName(ref) {
					names[envNameKey(ref)] = true
				} else {
					withheld[envNameKey(ref)] = true
				}
			}
		}
	}
	maps.DeleteFunc(names, func(name string, _ bool) bool { return withheld[name] })
	return names
}

// isTokenEnvName is whether a variable's name says that it is a credential. A
// repository can write any name on an auth line, and some change what node and
// npm do before the guard loads: NODE_OPTIONS and LD_PRELOAD name code to run,
// and npm reads every npm_config_ variable as a setting. So the names that may
// pass are listed, not the ones that may not.
func isTokenEnvName(name string) bool {
	name = strings.ToUpper(name)
	if strings.HasPrefix(name, "NPM_CONFIG_") {
		return false
	}
	return strings.Contains(name, "TOKEN") || slices.ContainsFunc(strings.Split(name, "_"), func(word string) bool {
		return slices.Contains([]string{"AUTH", "KEY", "PASSWORD", "PAT", "SECRET"}, word)
	})
}

func isTokenRegistryAuthKey(key string) bool {
	key = strings.ToLower(key)
	return (strings.HasPrefix(key, "//npm.pkg.github.com/") || strings.HasPrefix(key, "//registry.npmjs.org/")) &&
		(strings.HasSuffix(key, ":_authtoken") || strings.HasSuffix(key, ":_auth"))
}

// ─── node and npm ───────────────────────────────────────────────────────────

// installGuardScript is loaded into npm's process before npm (--require) and
// refuses every attempt to start a program. --ignore-scripts alone does not:
// npm 9 and 10 run the `prepare` script of a dependency they take from git
// whatever it says (measured on 9.9.4 and 10.8.3), and the lockfile checks
// cannot see every way to name one: an https address on a git host, or a
// package that brings its own npm-shrinkwrap.json.
const installGuardScript = `'use strict'
const childProcess = require('child_process')
const refuse = () => { throw new Error('AI Expedite: this install may not start a program') }
childProcess.ChildProcess.prototype.spawn = refuse
for (const name of ['spawn', 'spawnSync', 'exec', 'execSync', 'execFile', 'execFileSync', 'fork']) {
  childProcess[name] = refuse
}
require('module').syncBuiltinESMExports()
`

// installNpm is the real node, the npm-cli.js it runs and the guard.
type installNpm struct {
	Node  string
	CLI   string
	Guard string
}

// findInstallNpm finds node on pathList and the npm it runs. Both are started
// by their real paths: never npm.cmd, a shell, or a version manager's shim,
// which would read the repository's own files to choose what to run.
func findInstallNpm(pathList string) (installNpm, *installRefusal) {
	dirs := filepath.SplitList(pathList)
	exe := "node"
	if runtime.GOOS == "windows" {
		exe = "node.exe"
	}
	node := ""
	for _, dir := range dirs {
		if p, err := exec.LookPath(filepath.Join(dir, exe)); err == nil {
			node = p
			break
		}
	}
	if node == "" {
		return installNpm{}, refuseInstall(installReasonNpmNotFound, "no node on PATH")
	}
	node, err := filepath.EvalSymlinks(node)
	if err != nil {
		return installNpm{}, refuseInstall(installReasonNpmNotFound, "%v", err)
	}
	if isVersionManagerShim(node) {
		return installNpm{}, refuseInstall(installReasonNpmShim, "%s", node)
	}
	cli := npmCLIOf(filepath.Dir(node))
	if cli == "" && isNodeDistribution(filepath.Dir(node)) {
		// Homebrew keeps npm outside node's own folder, and nvm-windows leaves
		// a folder without one when npm was upgraded globally. Only for a node
		// that is provably Node itself: a shim has no npm beside it either.
		for _, dir := range dirs {
			if cli = npmCLIOf(dir); cli != "" {
				break
			}
		}
	}
	if cli == "" {
		return installNpm{}, refuseInstall(installReasonNpmNotFound, "no npm for %s", node)
	}
	if isVersionManagerShim(cli) {
		return installNpm{}, refuseInstall(installReasonNpmShim, "%s", cli)
	}
	return installNpm{Node: node, CLI: cli}, nil
}

func isVersionManagerShim(p string) bool {
	p = strings.ToLower(filepath.ToSlash(p))
	return strings.HasPrefix(path.Base(p), "volta-shim") ||
		slices.ContainsFunc(strings.Split(p, "/"), func(seg string) bool {
			return seg == "volta" || seg == ".volta" || seg == "corepack"
		})
}

// npmCLIOf is the real path of the npm-cli.js that belongs to the folder a node
// or npm program is in, or "".
func npmCLIOf(bin string) string {
	if runtime.GOOS == "windows" {
		return npmCLIAt(filepath.Join(bin, "node_modules", "npm", "bin", "npm-cli.js"))
	}
	if cli := npmCLIAt(filepath.Join(filepath.Dir(bin), "lib", "node_modules", "npm", "bin", "npm-cli.js")); cli != "" {
		return cli
	}
	// Debian's and Ubuntu's own package keeps npm under share/nodejs, and only
	// the program, a link, says so.
	return npmCLIAt(filepath.Join(bin, "npm"))
}

// npmCLIAt is the npm-cli.js that p is or links to, or "" when that is anything
// else: a version manager's shim is a script, or a link to its own program.
func npmCLIAt(p string) string {
	cli, err := filepath.EvalSymlinks(p)
	if err != nil || filepath.Base(cli) != "npm-cli.js" {
		return ""
	}
	if info, err := os.Stat(cli); err != nil || !info.Mode().IsRegular() {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(cli)), "package.json"))
	if err != nil {
		return ""
	}
	manifest, _ := jsonFields(raw)
	if name, _ := jsonField[string](manifest, "name"); name != "npm" {
		return ""
	}
	return cli
}

// isNodeDistribution reports whether bin is the program folder of a real Node
// install: one that ships Node's headers, or on Windows its nodevars.bat.
func isNodeDistribution(bin string) bool {
	proof := filepath.Join(bin, "nodevars.bat")
	if runtime.GOOS != "windows" {
		proof = filepath.Join(filepath.Dir(bin), "include", "node", "node.h")
	}
	info, err := os.Stat(proof)
	return err == nil && info.Mode().IsRegular()
}

// globalConfig is the global npmrc npm reads: under `prefix`, which npm's own
// npmrc or the user's may set. It is passed back to npm (--globalconfig), so a
// wrong answer here loses a setting of the owner's, never a check.
func (n installNpm) globalConfig(userRC string, env []string) string {
	prefix := filepath.Dir(n.Node)
	if runtime.GOOS != "windows" {
		prefix = filepath.Dir(prefix)
	}
	config := ""
	for _, rc := range []string{filepath.Join(filepath.Dir(filepath.Dir(n.CLI)), "npmrc"), userRC} {
		lines, _ := readNpmrc(rc)
		for _, line := range lines {
			value := npmrcRef.ReplaceAllStringFunc(strings.Trim(line.Value, `"'`), func(ref string) string {
				return installEnvValue(env, npmrcRefs(ref)[0])
			})
			if rest, ok := strings.CutPrefix(value, "~/"); ok {
				value = filepath.Join(installHome(env), rest)
			}
			if !filepath.IsAbs(value) {
				continue
			}
			switch line.Key {
			case "prefix":
				prefix = value
			case "globalconfig":
				config = value
			}
		}
	}
	if config != "" {
		return filepath.Clean(config)
	}
	return filepath.Join(prefix, "etc", "npmrc")
}

// command is node running npm with args, the guard loaded first. It is killed
// with everything it started when ctx ends.
func (n installNpm) command(ctx context.Context, dir string, env, args []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, n.Node, append([]string{"--require", n.Guard, n.CLI}, args...)...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.WaitDelay = wtGitWaitDelay
	detachControllingTTY(cmd)
	hideWindow(cmd)
	configureCommandCancellation(cmd)
	kill := cmd.Cancel
	cmd.Cancel = func() error {
		_, _ = killProcessTreePinned(cmd.Process)
		return kill()
	}
	return cmd
}

var npmVersionPattern = regexp.MustCompile(`^(\d+)\.\d+\.\d+`)

// probeVersion asks npm for its version, in an empty folder.
func (n installNpm) probeVersion(ctx context.Context, dir string, env []string) (string, *installRefusal) {
	ctx, cancel := context.WithTimeout(ctx, npmVersionProbeLimit)
	defer cancel()
	out, err := n.command(ctx, dir, env, []string{"--version"}).Output()
	version := strings.TrimSpace(string(out))
	m := npmVersionPattern.FindStringSubmatch(version)
	if m == nil {
		return "", refuseInstall(installReasonNpmNotFound, "%s gave no version: %v", n.CLI, err)
	}
	if major, err := strconv.Atoi(m[1]); err != nil || major < minInstallNpmMajor {
		return version, refuseInstall(installReasonNpmTooOld, "npm %s", version)
	}
	return version, nil
}

// ─── the run ────────────────────────────────────────────────────────────────

type installRun struct {
	Reason   string // empty when npm exited 0
	ExitCode int
	Output   []byte
}

var errInstallIdle = errors.New("npm printed nothing for too long")

// run runs npm in the worktree until it exits, prints nothing for the idle
// limit, or ctx ends.
func (n installNpm) run(ctx context.Context, dir string, env, args []string) installRun {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	idle := time.AfterFunc(worktreeInstallIdleLimit, func() { cancel(errInstallIdle) })
	defer idle.Stop()
	out := &installOutput{onWrite: func() { idle.Reset(worktreeInstallIdleLimit) }}

	cmd := n.command(ctx, dir, env, args)
	cmd.Stdout, cmd.Stderr = out, out
	err := cmd.Start()
	if err == nil {
		globalProcessRegistry.Register(cmd.Process.Pid, "worktree-install")
		err = cmd.Wait()
		globalProcessRegistry.Deregister(cmd.Process.Pid)
	}

	run := installRun{ExitCode: -1, Output: out.bytes()}
	if cmd.ProcessState != nil {
		run.ExitCode = cmd.ProcessState.ExitCode()
	}
	switch {
	case run.ExitCode == 0:
	case errors.Is(context.Cause(ctx), errInstallIdle):
		run.Reason = installReasonIdleTimeout
	case ctx.Err() != nil:
		run.Reason = installReasonTimeout
	default:
		run.Reason = installReasonNpmExit
		if cmd.ProcessState == nil {
			run.Output = append(run.Output, err.Error()...)
		}
	}
	return run
}

// installOutput keeps the end of what npm prints, more than is answered so that
// a token cut by the answer's own limit is still found and taken out.
type installOutput struct {
	onWrite func()
	mu      sync.Mutex
	buf     []byte
}

func (o *installOutput) Write(p []byte) (int, error) {
	o.onWrite()
	o.mu.Lock()
	defer o.mu.Unlock()
	o.buf = append(o.buf, p...)
	if over := len(o.buf) - 16*installOutputTailSize; over > 0 {
		o.buf = append(o.buf[:0], o.buf[over:]...)
	}
	return len(p), nil
}

func (o *installOutput) bytes() []byte {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.buf)
}

// installOutputTail is the last whole lines of npm's output that fit the
// answer, without the values of the tokens npm was given.
func installOutputTail(out []byte, tokens []string) string {
	s := strings.ToValidUTF8(string(out), "")
	for _, kv := range tokens {
		if _, value, _ := strings.Cut(kv, "="); value != "" {
			s = strings.ReplaceAll(s, value, "[REDACTED]")
		}
	}
	if len(s) > installOutputTailSize {
		s = s[len(s)-installOutputTailSize:]
		if _, rest, ok := strings.Cut(s, "\n"); ok {
			s = rest
		}
		s = strings.ToValidUTF8(s, "")
	}
	return s
}
