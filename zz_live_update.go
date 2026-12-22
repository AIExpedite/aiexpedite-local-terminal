// THROWAWAY (branch test/cli-update-live, never merged): runs the real
// __cli_update__ flow against real installers.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

func init() {
	if os.Getenv("LIVE_CLI") == "" {
		return
	}
	cli, method, from, to := os.Getenv("LIVE_CLI"), os.Getenv("LIVE_METHOD"), os.Getenv("LIVE_FROM"), os.Getenv("LIVE_TO")
	refreshMachineInfoAfterCatalogUpdate = func() {}
	failures := 0
	check := func(name string, ok bool, r cliUpdateResult) {
		raw, _ := json.Marshal(r)
		word := "PASS"
		if !ok {
			word = "FAIL"
			failures++
		}
		fmt.Printf("LIVE %s %-22s %s\n", word, name, raw)
	}
	provider := cliSmokeProviders[cli]
	path := provider.resolvePath()
	install, ok := detectCLIInstall(cliUpdateHost(), cli, path)
	fmt.Printf("LIVE launcher=%q real=%q method=%q pkg=%q manager=%q ok=%v version=%q\n", path, install.real, install.method, install.pkg, install.manager, ok, probeInstalledCLIVersion(provider))
	if !ok || install.method != method {
		fmt.Printf("LIVE FAIL detect want %s\n", method)
		os.Exit(1)
	}
	ctx := context.Background()
	grokBefore, _ := os.ReadFile(cliUpdateHost().homeFile(grokConfigRel))
	r := runCLIUpdate(ctx, []string{cli, "0.0.1"})
	check("downgrade", r.Outcome == "refused" && r.Diagnostic == "downgrade_refused", r)
	parts := strings.Split(from, ".")
	missing := parts[0] + ".999.0"
	r = runCLIUpdate(ctx, []string{cli, missing})
	check("missing-version", r.InstalledVersion == from && (r.Outcome == "refused" || r.Outcome == "rolledBack"), r)
	if method != "brew" || os.Getenv("LIVE_BREW_BROKEN") == "1" {
		real := cliUpdateSmoke
		cliUpdateSmoke = func(context.Context, string) cliSmokeResult {
			return cliSmokeResult{CliID: cli, Status: cliSmokeStatusFailed, Diagnostic: cliSmokeDiagnosticNoOutput}
		}
		r = runCLIUpdate(ctx, []string{cli, to})
		if method == "brew" {
			check("broken-no-way-back", r.Outcome == "failed" && r.Diagnostic == "rollback_unavailable" && r.InstalledVersion == to, r)
		} else {
			check("broken-rolls-back", r.Outcome == "rolledBack" && r.Diagnostic == "smoke_failed" && r.InstalledVersion == from, r)
		}
		cliUpdateSmoke = real
	}
	if os.Getenv("LIVE_BREW_BROKEN") != "1" {
		r = runCLIUpdate(ctx, []string{cli, to})
		check("update", r.Outcome == "updated" && r.InstalledVersion == to, r)
	}
	r = runCLIUpdate(ctx, []string{cli, to})
	check("again", r.Outcome == "alreadyCurrent", r)
	after, ok := detectCLIInstall(cliUpdateHost(), cli, provider.resolvePath())
	check("still-recognised", ok && after.method == method, cliUpdateResult{CliID: cli, Method: after.method})
	if cli == "grok" {
		grokAfter, _ := os.ReadFile(cliUpdateHost().homeFile(grokConfigRel))
		if string(grokAfter) != string(grokBefore) {
			fmt.Printf("LIVE config before %q\nLIVE config after  %q\n", grokBefore, grokAfter)
		}
		check("grok-config-kept", string(grokAfter) == string(grokBefore), cliUpdateResult{CliID: cli})
	}
	if _, err := os.Stat(savedOpenCodeCopy(after.real)); cli == "opencode" && err == nil {
		check("no-leftover-copy", false, cliUpdateResult{CliID: cli})
	}
	os.Exit(failures)
}
