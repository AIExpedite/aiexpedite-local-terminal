// Package signingrunner tests how the releases use the Windows signing runner:
// the two CI scripts that watch it, the wiring in release-nonprod.yml that keeps
// every other channel independent of it, and the check that an incomplete build
// is not published.
package signingrunner

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
)

const (
	checkScript = "check-signing-runner.sh"
	alertScript = "signing-runner-alert.sh"

	signingLabels = `[{"name":"self-hosted"},{"name":"Windows"},{"name":"X64"},{"name":"yubikey"}]`
)

// runScript runs one of the CI scripts with the shell code fakeGH as `gh`. It
// returns the exit code, the output, and the calls gh got, one per line.
func runScript(t *testing.T, script, fakeGH string, env []string, args ...string) (int, string, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("CI runs these scripts on Linux only")
	}
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	// Newlines in arguments (an issue's body) are folded: one call, one line.
	gh := "#!/usr/bin/env bash\nprintf '%s' \"$*\" | tr '\\n' ' ' >>\"" + calls + "\"\necho >>\"" + calls + "\"\n" + fakeGH + "\n"
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", append([]string{repoFile(".github", "scripts", script)}, args...)...)
	cmd.Env = append(cmd.Environ(),
		"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GH_TOKEN=test-token",
		"GITHUB_REPOSITORY=owner/repo",
		"GITHUB_STEP_SUMMARY="+filepath.Join(dir, "summary"),
		"GITHUB_OUTPUT="+filepath.Join(dir, "output"),
	)
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	if err != nil && cmd.ProcessState == nil {
		t.Fatalf("%s did not start: %v", script, err)
	}
	if script == checkScript {
		// What the check says reaches the summary and the alert as one line.
		for _, name := range []string{"summary", "output"} {
			data, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil || strings.Count(string(data), "\n") != 1 {
				t.Errorf("%s = %q, %v; want one line", name, data, err)
			}
		}
	}
	got, err := os.ReadFile(calls)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return cmd.ProcessState.ExitCode(), string(out), string(got)
}

func repoFile(parts ...string) string {
	return filepath.Join(append([]string{"..", ".."}, parts...)...)
}

func runner(name, status, busy, labels string) string {
	return `{"name":"` + name + `","status":"` + status + `","busy":` + busy + `,"labels":` + labels + `}`
}

func page(runners ...string) string {
	return `{"total_count":1,"runners":[` + strings.Join(runners, ",") + `]}`
}

func TestCheckSigningRunner(t *testing.T) {
	answer := func(pages ...string) string { return "cat <<'JSON'\n" + strings.Join(pages, "\n") + "\nJSON" }
	online := runner("signer", "online", "false", signingLabels)
	offline := runner("signer", "offline", "false", signingLabels)
	partial := runner("builder", "online", "false", `[{"name":"self-hosted"},{"name":"Windows"},{"name":"X64"}]`)

	for name, tc := range map[string]struct {
		gh       string
		env      []string
		wantExit int
		want     string
	}{
		"online":          {gh: answer(page(online)), want: "Signing runner online: signer"},
		"online but busy": {gh: answer(page(runner("signer", "online", "true", signingLabels))), want: "online: signer"},
		"labels in another case": {
			gh:   answer(page(runner("signer", "online", "false", strings.ToLower(signingLabels)))),
			want: "online: signer",
		},
		"one of two online": {
			gh:   answer(page(runner("spare", "offline", "false", signingLabels), online)),
			want: "online: signer",
		},
		// gh prints one object per page, and only the first without --paginate.
		"on the second page": {
			gh:   `case " $* " in *" --paginate "*) ;; *) echo '` + page(partial) + `'; exit 0 ;; esac` + "\n" + answer(page(partial), page(online)),
			want: "online: signer",
		},
		"offline": {
			gh: answer(page(offline)), wantExit: 1,
			want: "self-hosted,Windows,X64,yubikey is online, so nothing can be signed. Registered but offline: signer.",
		},
		"none registered":     {gh: answer(page()), wantExit: 1, want: "No runner with these labels is registered"},
		"only some labels":    {gh: answer(page(partial)), wantExit: 1, want: "No runner with these labels is registered"},
		"refused by the API":  {gh: "echo 'gh: Bad credentials (HTTP 401)' >&2; exit 1", wantExit: 2, want: "gh: Bad credentials (HTTP 401)"},
		"refused on page two": {gh: answer(page(online)) + "\nexit 1", wantExit: 2, want: "GitHub refused the runner list"},
		"not JSON":            {gh: "echo '<html>'", wantExit: 2, want: "could not be understood"},
		"no runner list":      {gh: `echo '{"message":"ok"}'`, wantExit: 2, want: "could not be understood"},
		"empty answer":        {gh: "exit 0", wantExit: 2, want: "could not be understood"},
		"no token": {
			gh: answer(page(online)), env: []string{"GH_TOKEN="}, wantExit: 2,
			want: "The secret SIGNING_RUNNER_STATUS_TOKEN is not set",
		},
	} {
		t.Run(name, func(t *testing.T) {
			exit, out, _ := runScript(t, checkScript, tc.gh, tc.env)
			if exit != tc.wantExit {
				t.Errorf("exit = %d, want %d", exit, tc.wantExit)
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("output lacks %q", tc.want)
			}
			if got := strings.Contains(out, "::error "); got != (tc.wantExit != 0) {
				t.Errorf("error annotation = %v at exit %d", got, exit)
			}
			if t.Failed() {
				t.Logf("output:\n%s", out)
			}
		})
	}
}

func TestSigningRunnerAlert(t *testing.T) {
	const issueURL = "https://github.com/owner/repo/issues/7"
	// gh with the given open issues, and an assignee it accepts or refuses.
	gh := func(open, onEdit string) string {
		return `case "$1 $2" in
  "issue list") ` + open + ` ;;
  "issue create") echo ` + issueURL + ` ;;
  "issue edit") ` + onEdit + ` ;;
esac`
	}
	owner := []string{"SIGNING_RUNNER_OWNER=someone", "RUNNER_DETAIL=Registered but offline: signer."}

	for name, tc := range map[string]struct {
		gh       string
		env      []string
		status   string
		wantExit int
		// The gh commands that change something, in order.
		wantChanges []string
		want        string
	}{
		"offline opens one": {
			gh: gh("true", "true"), env: owner, status: "1",
			wantChanges: []string{"label create", "issue create", "issue edit"},
		},
		"offline and already open": {gh: gh("echo 7", "true"), env: owner, status: "1", want: "Already reported in issue 7"},
		"back online":              {gh: gh("echo 7", "true"), env: owner, status: "0", wantChanges: []string{"issue close"}},
		"online, nothing open":     {gh: gh("true", "true"), env: owner, status: "0"},
		"assignee missing": {
			gh: gh("true", "true"), env: []string{"SIGNING_RUNNER_OWNER="}, status: "1",
			wantChanges: []string{"label create", "issue create"}, want: "::warning title=Signing runner watch::The repository variable",
		},
		"assignee refused": {
			gh: gh("true", "exit 1"), env: owner, status: "1",
			wantChanges: []string{"label create", "issue create", "issue edit"}, want: "could not be assigned to 'someone'",
		},
		// Opening blind could add an issue every half hour.
		"issues cannot be listed": {gh: gh("exit 1", "true"), env: owner, status: "1", wantExit: 1},
		"state unknown":           {gh: gh("echo 7", "true"), env: owner, status: "2", wantExit: 1, want: "state is unknown"},
		"no state":                {gh: gh("echo 7", "true"), env: owner, status: "", wantExit: 1, want: "state is unknown"},
	} {
		t.Run(name, func(t *testing.T) {
			exit, out, calls := runScript(t, alertScript, tc.gh, tc.env, tc.status)
			var changes []string
			for _, call := range strings.Split(strings.TrimSpace(calls), "\n") {
				if words := strings.Fields(call); len(words) > 1 && words[1] != "list" {
					changes = append(changes, words[0]+" "+words[1])
				}
			}
			if exit != tc.wantExit || !slices.Equal(changes, tc.wantChanges) || !strings.Contains(out, tc.want) {
				t.Errorf("exit %d, changes %q; want %d, %q and output with %q:\n%s", exit, changes, tc.wantExit, tc.wantChanges, tc.want, out)
			}
			if slices.Contains(changes, "issue create") && len(tc.env) > 1 && !strings.Contains(calls, "Registered but offline: signer.") {
				t.Errorf("the issue does not say what the check found:\n%s", calls)
			}
			// The label is how the next run finds the issue; the assignee is who is told.
			for change, arg := range map[string]string{"issue create": "--label signing-runner-offline", "issue edit": "--add-assignee someone", "issue close": "issue close 7 "} {
				if slices.Contains(changes, change) && !strings.Contains(calls, arg) {
					t.Errorf("%s without %q:\n%s", change, arg, calls)
				}
			}
		})
	}
}

// The channel jobs run even when a build failed, so this check alone keeps an
// incomplete build from replacing a release that works.
func TestPublishChannel_StopsBeforeDeletingWhenAFileIsMissing(t *testing.T) {
	data, err := os.ReadFile(repoFile(".github", "actions", "publish-channel", "action.yml"))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	before, after, found := strings.Cut(text, "\n    - name: Check that every ")
	if !found || strings.Contains(before, "gh release delete") || !strings.Contains(after, "gh release delete") {
		t.Fatal("publish-channel does not check its files before it deletes the old release")
	}
	step, _, _ := strings.Cut(after, "\n    - name: ")
	if strings.Contains(step, "continue-on-error") {
		t.Error("the file check cannot stop the publish")
	}
	_, script, found := strings.Cut(step, "      run: |\n")
	if !found {
		t.Fatal("the file check has no script")
	}
	if runtime.GOOS == "windows" {
		t.Skip("CI runs this script on Linux only")
	}

	files := []string{"app.exe", "setup.exe", "intel.dmg", "arm.dmg", "app.AppImage"}
	for _, missing := range append([]string{""}, files...) {
		t.Run("missing "+missing, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, "dist"), 0o755); err != nil {
				t.Fatal(err)
			}
			for _, file := range files {
				if file == missing {
					continue
				}
				if err := os.WriteFile(filepath.Join(dir, "dist", file), []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("bash", "-eo", "pipefail", "-c", script)
			cmd.Dir = dir
			cmd.Env = append(cmd.Environ(), "CHANNEL=dev", "EXE="+files[0], "INSTALLER="+files[1],
				"DMG_INTEL="+files[2], "DMG_ARM="+files[3], "APPIMAGE="+files[4])
			out, err := cmd.CombinedOutput()
			if (err != nil) != (missing != "") {
				t.Errorf("err = %v:\n%s", err, out)
			}
			if missing != "" && !strings.Contains(string(out), missing+" was not built, so latest-dev keeps its last release") {
				t.Errorf("the missing file is not named:\n%s", out)
			}
		})
	}
}

var (
	jobStart = regexp.MustCompile(`(?m)^  ([\w-]+):\n`)
	comment  = regexp.MustCompile(`(?m)^\s*#.*\n`)
	needs    = regexp.MustCompile(`(?m)^    needs: \[?([^\]\n]*)\]?$`)
	runsOn   = regexp.MustCompile(`(?m)^    runs-on: (.*)$`)
)

// releaseJobs returns the text of every job in release-nonprod.yml, without
// comments. It reads the file by its indentation, so that the app's go.mod
// needs no YAML parser for a test.
func releaseJobs(t *testing.T) map[string]string {
	t.Helper()
	data, err := os.ReadFile(repoFile(".github", "workflows", "release-nonprod.yml"))
	if err != nil {
		t.Fatal(err)
	}
	text := comment.ReplaceAllString(strings.ReplaceAll(string(data), "\r\n", "\n"), "")
	_, text, found := strings.Cut(text, "\njobs:\n")
	if !found {
		t.Fatal("no jobs in release-nonprod.yml")
	}
	jobs := map[string]string{}
	starts := jobStart.FindAllStringSubmatchIndex(text, -1)
	for i, m := range starts {
		end := len(text)
		if i+1 < len(starts) {
			end = starts[i+1][0]
		}
		jobs[text[m[2]:m[3]]] = text[m[1]:end]
	}
	return jobs
}

func jobNeeds(job string) []string {
	m := needs.FindStringSubmatch(job)
	if m == nil {
		return nil
	}
	return strings.Split(strings.ReplaceAll(m[1], " ", ""), ",")
}

// An offline signing runner once held every channel's release for 24 hours,
// because the signed build shared a matrix with dev and stg.
func TestReleaseNonprod_OnlyBetaWaitsForTheSigningRunner(t *testing.T) {
	const signed, check = "build-beta-windows", "check-signing-runner"
	jobs := releaseJobs(t)
	for _, name := range []string{signed, check, "build-nonprod", "release-channel", "release-nonprod", "release-beta"} {
		if jobs[name] == "" {
			t.Fatalf("release-nonprod.yml has no job %s", name)
		}
	}

	for name, job := range jobs {
		if got := strings.Contains(job, "yubikey"); got != (name == signed) {
			t.Errorf("job %s mentions the yubikey label: %v", name, got)
		}
	}
	if !slices.Contains(jobNeeds(jobs[signed]), check) {
		t.Errorf("%s is queued without %s", signed, check)
	}
	if !strings.Contains(jobs[signed], "        timeout-minutes: ") {
		t.Errorf("%s has no step time limit, so an unanswered PIN dialog holds it for 6 hours", signed)
	}
	if !slices.Contains(jobNeeds(jobs["release-beta"]), signed) {
		t.Errorf("release-beta does not need %s", signed)
	}

	// Everything dev and stg publishing waits for, directly or not.
	for _, publish := range []string{"release-channel", "release-nonprod"} {
		seen := map[string]bool{}
		queue := jobNeeds(jobs[publish])
		if len(queue) == 0 {
			t.Errorf("%s needs nothing; is its needs: still on one line?", publish)
		}
		for len(queue) > 0 {
			name := queue[0]
			queue = queue[1:]
			if seen[name] {
				continue
			}
			seen[name] = true
			if name == signed || name == check {
				t.Errorf("%s waits for %s", publish, name)
			}
			queue = append(queue, jobNeeds(jobs[name])...)
		}
	}

	// The check looks for the labels the signed build is queued with.
	script, err := os.ReadFile(repoFile(".github", "scripts", checkScript))
	if err != nil {
		t.Fatal(err)
	}
	m := runsOn.FindStringSubmatch(jobs[signed])
	if m == nil {
		t.Fatalf("%s has no runs-on", signed)
	}
	labels := strings.ReplaceAll(strings.Trim(m[1], "[]"), " ", "")
	if !strings.Contains(string(script), `labels="`+labels+`"`) {
		t.Errorf("%s does not look for the labels %s runs on (%s)", checkScript, signed, labels)
	}
}
