# CLI Agent Integration — Claude Code

This document records the canonical contract for how `aiexpedite-local-terminal`
launches Claude Code as a child process, and why the launch shape matters
for billing. **Maintainers: read the "Do not reintroduce `claude -p`" section
before changing anything here.**

## TL;DR

- Claude Code is launched as an **interactive `stream-json`** subprocess.
- The prompt is delivered as an NDJSON `{type:"user", …}` envelope on stdin;
  it never appears on argv.
- Any user-supplied `-p` / `--print` (and the equals-form variants `-p=…` /
  `--print=…`) is **stripped** in `buildClaudeInteractiveArgs`
  ([session.go](session.go) — `buildClaudeInteractiveArgs`).
- The child process environment is filtered by `sanitizeClaudeChildEnv`
  ([session.go](session.go)) so spawned Claude Code falls back to the stored
  `/login` subscription credential.
- The integration is **intentionally not based on `claude -p` or the Claude
  Agent SDK**.

## Launch model

`SessionManager.StartSession` in [session.go](session.go) is the single
entry point. For Claude it:

1. Resolves `claude` (or the platform shim) via `resolveExecutable`.
2. Builds argv via `buildClaudeInteractiveArgs` ([claude_argv.go](claude_argv.go)), which always sets:
   ```
   --output-format stream-json
   --input-format  stream-json
   --verbose
   --include-partial-messages
   --dangerously-skip-permissions
   ```
   and strips any user-supplied `-p` / `--print` (incl. equals-form).
3. Sanitises the child env via `sanitizeClaudeChildEnv` (see "Environment
   policy" below) and logs the stripped variable names.
4. Spawns the process with stdin/stdout/stderr pipes.
5. Writes the prompt as a single NDJSON line
   (`{"type":"user","message":{"role":"user","content":"…"},…}`) on stdin.
6. Keeps stdin **open** so the orchestrator can send follow-up turns via
   `SendInput`. `shouldCloseStdinAfterStart` in [session.go](session.go)
   returns `false` for `claude` regardless of whether the initial prompt was
   non-empty.

Stdin closes only when Claude emits a terminal `{"type":"result"}` event
(detected in `detectResultEvent` / `detectCLITerminalEvent`).

## Why not `claude -p` / Agent SDK

`claude -p` (print mode) and the Claude Agent SDK both put Claude in a
one-shot mode that exits after the first response. That breaks the
kickoff → `SendInput` handoff this driver depends on for multi-turn
sessions.

Starting **2026-06-15**, the choice also becomes a billing concern:

- On Pro / Max / Team subscriptions, **`claude -p` and Agent SDK usage will
  draw from a separate Agent SDK credit pool**, not the user's normal
  subscription allowance.
- Plain interactive Claude Code (the launch shape this driver uses)
  continues to draw from the normal subscription allowance.

Reintroducing `claude -p` here would silently move every session this
driver runs onto the Agent SDK credit pool — a real money leak with no UI
signal. The print-flag strip and the supporting tests in
[claude_argv_test.go](claude_argv_test.go) exist to make this regression
impossible to ship.

**Do not reintroduce `claude -p` for Claude Code agent sessions.** If you
need a one-shot Claude call, use `buildClaudeNonInteractivePrintArgs` — the
sanctioned, tested shape described in the next section — never this builder.

## The sanctioned non-interactive shape (CLI-maintenance smoke)

The paragraph above says "use a non-session execute path that builds its own
argv" — that path now **exists, is tested, and is the only sanctioned one**:
`buildClaudeNonInteractivePrintArgs` in [claude_argv.go](claude_argv.go),
driven by `runClaudeCodeSmoke` in
[cliagent_smoke_claudecode.go](cliagent_smoke_claudecode.go). The
provider-agnostic half of the probe — the closed `cliSmokeDiagnostic*` set,
the metric-only `cliSmokeResult`, the cooldown, the singleflight collapse and
the per-binary resolved-shape cache — lives in
[cliagent_smoke.go](cliagent_smoke.go) and is shared with the Grok smoke
(see the Grok section below). `runCLISmoke` routes a `cliId` through the
`cliSmokeProviders` table (`claudeCode`, `grok`); anything else is
`provider_unavailable` / `unknown_cli` without spawning.

Why it had to exist: while `buildClaudeInteractiveArgs` was the only Claude
argv builder, a print-mode probe pushed through it **lost its `--print`**,
inherited `--input-format stream-json`, and then had stdin closed with no
NDJSON envelope written. Claude 2.1.x rejects that combination before any
assistant turn —

```
Error: --input-format=stream-json requires output-format=stream-json.
```

— exits 1, and no marker can ever come back. That is the `errorCategory:
protocol` failure the CLI-maintenance smoke reported on **both** sides of an
upgrade.

**`-p` / `--print` is stripped ONLY on the session path.** The rule is about
sessions and billing, not about the flag itself: an interactive multi-turn
session must never be one-shot, and (see above) `claude -p` bills against the
Agent SDK credit pool. A single, bounded probe that spends one turn to prove
the binary still works is a deliberate, accounted-for exception — not a
loophole to route agent work through.

Resolved 2.1.x flag set (verified against **2.1.247**):

```
--print
--output-format json          # ONE terminal {"type":"result",…} envelope
--tools ""                    # claude's documented "disable all tools"
--max-turns 1
--strict-mcp-config           # preferred shape only …
--mcp-config {"mcpServers":{}}   # … so user MCP config cannot inject a server
```

- `--input-format` is left at its default (`text`) — pairing `stream-json`
  input with anything but `stream-json` output is the framing violation above.
- `--verbose` / `--include-partial-messages` apply only to `stream-json`
  output and are omitted.
- `--dangerously-skip-permissions` is **not** passed: it is refused outright in
  some sandbox/root contexts (a protocol-shaped exit 1 of its own) and is
  meaningless when no tool can run.
- The prompt (and the `AIEXPEDITE_CLI_SMOKE_OK_<8 hex>` marker nonce it
  carries) goes on **stdin as plain text**, closed immediately — never on argv,
  which would put it in a process listing and under the Windows
  `CreateProcess` ceiling.
- Two shapes are tried in order and the winner is cached per
  `(binary path, mtime, size)` — the same key `cachedProbeVersion` uses. The
  second rung is attempted **only** when the CLI positively rejected a flag the
  fallback drops (`unknown option '--strict-mcp-config'`), because option
  parsing precedes inference and is therefore the one failure a retry cannot
  double-charge for. Any other failure — malformed output, an undocumented
  error envelope, a timeout — stops after the first attempt, since a turn may
  already have been spent. The retryable-flag list is derived from the shapes
  themselves (`claudeRetryableArgvFlags`), never hand-listed.
- The per-attempt deadline is read from the **attempt's own context**, not the
  parent's. `exec.CommandContext` kills the child and then reports an
  `*exec.ExitError` ("signal: killed"), NOT an error wrapping
  `context.DeadlineExceeded`, so judging by the parent context read a timeout
  as `protocol` and sent the ladder off to burn a second full timeout.

Exit classification, mapped onto the closed `errorCategory` enum in
[cli_usage_refresh_receipt.go](cli_usage_refresh_receipt.go):

| Observation | `errorCategory` | `diagnostic` |
| --- | --- | --- |
| Binary absent, `--version` non-zero | `provider_unavailable` | `binary_missing` |
| `auth status --json` reports logged out | `not_authenticated` | `not_logged_in` |
| Result envelope carries an auth error | `not_authenticated` | `auth_error` |
| Provider refused the turn (API error status, overloaded, usage limit) | `provider_unavailable` | `provider_error` |
| The attempt's deadline killed the child | `provider_timeout` | `timeout` |
| CLI rejected one of our optional flags | `protocol` | `flag_rejected` |
| CLI rejected the input/output framing | `protocol` | `framing_rejected` |
| Exit non-zero with no `result` envelope, or unparseable JSON | `protocol` | `no_envelope` |
| Valid `result` envelope whose text is not exactly the marker | `parse_failed` | `marker_mismatch` |

The last two rows are the important distinction: a chatty model ("Sure! …") is
a **healthy** CLI answering unexpectedly (`parse_failed`), while a broken
invocation contract is ours to fix (`protocol`). Collapsing them would have
hidden this very regression.

Cost and privacy posture:

- One real inference turn per smoke, against the user's own subscription
  window. `--version` and `auth status --json` pre-checks short-circuit
  **before** a turn is spent; the ladder retries only on a pre-inference flag
  rejection; and a 15-minute per-CLI cooldown replays the last verdict —
  invalidated by a binary change, so the post-upgrade smoke is never answered
  from the pre-upgrade cache.
- The published `__cli_smoke_result__` carries
  `{cliId, version, status, errorCategory, markerMatched, durationMs,
  argvShapeId, diagnostic}` and nothing else. **No text the CLI authored is
  published — or retained anywhere.** `diagnostic` is a value from a closed set
  we define (`cliSmokeDiagnostic*`); the child's stdout and stderr are read only
  to choose between those constants and are then discarded.
- **The device's own log is not an exception.** Two earlier revisions got this
  wrong in the same way: the first published a 400-byte redacted stderr tail,
  the second merely moved that tail into the agent log. Neither is sound. The
  agent log rotates to disk and can be uploaded on request, and a denylist
  redactor only removes the secret shapes it anticipates — it does not catch
  `{"password":"…"}`, a raw settings fragment, a private path with no
  credential marker, or an unfamiliar key format. "Local" is not a safety
  property; not retaining the bytes is. The failure log line is rendered by
  `claudeSmokeFailureLogLine`, which takes the stderr **length** rather than the
  bytes — a function that cannot receive vendor text cannot leak it however a
  future caller wires it up — and emits only `shape=`, `category=`,
  `diagnostic=` and `stderrBytes=`.
- The marker, the prompt, the resolved argv, `~/.claude.json`, `settings.json`
  and any credential material are never published or logged at any severity.

## Usage capture across a CLI upgrade

A Claude upgrade rewrites `~/.claude/settings.json` and can drop our
`statusLine` command with it. That is handled independently of the smoke:
`ensureClaudeStatusLineHookIfStale` ([statusline_install.go](statusline_install.go))
re-verifies the hook at every run start (throttled, opt-out aware), and the
bounded utilization probe ([cliagent_usage_claudecode_probe.go](cliagent_usage_claudecode_probe.go))
refreshes a reading that has aged past the staleness TTL. The smoke only
contributes `cliSmokeBinaryStamp` (path, mtime, size, version), which keys its
own cooldown so a verdict cached before an upgrade is never served for the
post-upgrade binary.

### Runs the agent did not spawn (`SessionEnd` hook)

The agent books a post-run refresh only for the Claude runs it spawns (direct
chat, a `claude` session, `__cli_smoke__`). A `claude -p` from the maintenance
controller's own shell, a user's shell, or a `claude` started inside an
agent-managed PowerShell / bash session books nothing, and `--print` mode never
renders the status line. So next to `statusLine` the agent registers a
`SessionEnd` command hook, `<agent binary> claude-run-end-hook`
([claude_run_end_hook.go](claude_run_end_hook.go),
[claude_run_end_hook_install.go](claude_run_end_hook_install.go)):

- **What it does:** drains and discards stdin, then records a refresh debt in
  `claude_rate_limits.json` (the scoped, monotonic owe every run uses; numbers
  only, no network, no output, exit 0). The resident agent's 10 s Claude tick
  (stat-gated, `cliagent_usage_propagate.go`) adopts the debt and pays it
  through the ordinary bounded ladder; the generation hint then carries the
  reading to terminal-service. Within about 90 s of any Claude run ending the
  card shows fresh numbers.
- **Skip rules:** an env credential is active (the run billed an account this
  card is not); `AIEXPEDITE_CLAUDE_RUN_OWNER=agent` is set
  (`prepareClaudeChildEnv` marks every `claude` child the agent spawns, which
  books its own debt — a second owe would reset the request budget). A recent
  status-line reading is not a skip rule: the cache is shared, so it may be
  another session's and predate this run. A reading observed after the run's
  end still settles the debt without a request (the attempt's coverage check).
- **Cost bound:** at most one debt per instant, 4 requests per debt, 6 h
  age-out, the probe's 60 s floor, and a burst of runs coalesces into one debt:
  a loop of `claude -p` calls costs at most one OAuth usage request a minute per
  device.
- **Survives updates:** the debt is persisted, so the startup replay pays one a
  hook wrote while the agent was down; the command is re-pointed at the current
  binary on every startup and run start; and the tick re-runs the settings.json
  reconcile, so a Claude upgrade that drops the hook is repaired without
  waiting for an agent-run session.
- **Opt-out:** installed only while `disable_claude_status_line_hook` and
  `disable_claude_usage_probe` are both false; either one removes it (only our
  matcher group — every other hook, event and key is preserved).
- **Not captured:** a session that ends while the agent binary is being
  replaced, and a run whose user hooks are off (`disableAllHooks`, managed
  `allowManagedHooksOnly`, or `--setting-sources` without `user`). Those are
  left to the next run or gather.

## Environment policy

`sanitizeClaudeChildEnv` ([session.go](session.go)) splits the strip set
into two named lists:

### `claudeAlwaysStripped` (every spawned session)

| Prefix         | Why                                                       |
| -------------- | --------------------------------------------------------- |
| `CLAUDECODE=`  | Tells nested claude it is already inside a Claude session |
| `CLAUDE_`      | IDE-context vars (`CLAUDE_CODE_ENTRYPOINT`, `CLAUDE_AGENT_SDK_VERSION`, …) and `CLAUDE_CODE_OAUTH_TOKEN` (see note) |

**`CLAUDE_CODE_OAUTH_TOKEN` is intentionally swept by the `CLAUDE_` prefix.**
The integration relies on the user's interactive `/login` credentials
stored in `~/.claude/.credentials.json`; there is no current code path that
needs a headless OAuth token injected via env. If a future maintainer
wants subscription-safe headless token support, add an explicit whitelist
in `sanitizeClaudeChildEnv` rather than discovering the strip by accident.

### `claudeBillingStripped` (only when `isClaudeCommand(command)` is true)

| Prefix                  | Why                                                                                              |
| ----------------------- | ------------------------------------------------------------------------------------------------ |
| `ANTHROPIC_API_KEY=`    | Anthropic SDK precedence puts this ahead of the stored `/login` token — silent API-wallet billing |
| `ANTHROPIC_AUTH_TOKEN=` | Same precedence rule — silent API-wallet billing                                                  |

**Policy: force subscription billing.** There is no opt-in API-key escape
hatch from inside the driver. A developer who keeps `ANTHROPIC_API_KEY`
in their shell for unrelated SDK work would otherwise silently bill their
company API wallet for every interactive session this driver launches,
with no visible signal in the UI. If a user genuinely wants API-key
billing for a one-off, they can run `claude` directly outside the driver.

Stripped variable names are logged per session as a yellow
`[session] Stripped env vars from session <id>: …` line so the policy is
auditable, not hidden. Non-claude commands (codex, gemini, arbitrary
shells) are unaffected by the billing strip and keep their existing auth.

### Pinned entrypoint (claude only)

After the strip, `prepareClaudeChildEnv` ([session.go](session.go)) sets
`CLAUDE_CODE_ENTRYPOINT=cli` on the child env for claude commands. The
`CLAUDE_` sweep above first removes any **inherited** entrypoint (which would
be `claude-vscode` / `sdk-ts` if this agent was itself launched from a host
IDE or the Agent SDK); we then pin the honest `cli` value so the spawned
session self-identifies as the interactive CLI session it actually is.

This is load-bearing for the **2026-06-15** split: Anthropic classifies the
separate Agent SDK credit pool in part by entrypoint, so pinning `cli` makes
the favourable *interactive* classification deterministic instead of relying
on claude's default-when-unset. It is the truthful tag for this launch shape
— it is **not** spoofing; we never set `claude-vscode` or `sdk-ts`. The pin is
claude-specific: codex / gemini / shells never receive it.

## Enforcement points

- [`claude_argv.go` — `buildClaudeInteractiveArgs`](claude_argv.go) — strips
  `-p` / `--print` / `-p=` / `--print=` and forces the `stream-json`
  flag set. (Moved out of `session.go`, unchanged, so the two Claude argv
  shapes share one print-flag classifier and cannot drift.)
- [`claude_argv.go` — `buildClaudeNonInteractivePrintArgs`](claude_argv.go) —
  the ONLY sanctioned one-shot shape: keeps `--print`, never requests
  `stream-json` framing, runs with no tools.
- [`session.go` — `sanitizeClaudeChildEnv`](session.go) — strips the env
  prefixes above.
- [`session.go` — `prepareClaudeChildEnv`](session.go) — wraps the sanitiser
  and pins `CLAUDE_CODE_ENTRYPOINT=cli` for claude commands.
- [`session.go` — `shouldCloseStdinAfterStart`](session.go) — returns
  `false` for `claude` so multi-turn `SendInput` works. The print path
  deliberately does not route through it.
- [`claude_argv_test.go`](claude_argv_test.go) — pins BOTH shapes: the
  print-flag strip (incl. equals-form variants) on the session path, and
  `--print` presence / no-stream-json / no-tools on the probe path.
- [`cliagent_smoke_claudecode_test.go`](cliagent_smoke_claudecode_test.go) —
  pins the exit classification, the pre-checks that spend no quota, the
  one-turn retry bound, the cooldown, and the fact that neither the published
  result nor the device log carries any text the CLI authored.
- [`session_env_test.go`](session_env_test.go) — pins the env strip
  behaviour (billing vars, always-vars, non-claude carve-out, log payload).

---

# CLI Agent Integration — xAI Grok Build CLI (ACP)

xAI Grok Build CLI is integrated via its **ACP (Agent Client Protocol)
JSON-RPC** interface (`grok agent stdio`), not via the interactive TUI. The
implementation mirrors the Codex app-server manager — same JSON-RPC stdio
contract, same fail-fast policy, same lifecycle — but with auth posture and
naming specific to Grok.

## TL;DR

- Manager: [`GrokACPManager`](grok_acp.go) — spawns `grok agent stdio` and
  forwards every JSONL frame back to the orchestrator as `grok_acp_message`
  (stdout) / `grok_acp_stderr` (stderr) / `grok_acp_error` (protocol
  violation) / `grok_acp_ended` (process exit).
- Pub/Sub command types: `grok_acp_start`, `grok_acp_send`, `grok_acp_end`.
- **Auth preference**: orchestrator selects `cached_token` from the
  `initialize` response's `authMethods` so usage ties to the terminal
  computer user's local `grok login`. `xai.api_key` / `XAI_API_KEY` is an
  opt-in fallback only.
- Approval posture: **conservative by default**. The driver does NOT auto-
  enable always-approve / autonomous tool execution; the orchestrator must
  explicitly request it per workspace.

## How to install / login

```bash
# Install Grok Build CLI (xAI) — official installer
# Drops the `grok` binary at ~/.grok/bin/grok and prints the PATH export
# you'll need so the local terminal's `exec.LookPath("grok")` finds it.
curl -fsSL https://x.ai/cli/install.sh | bash

# Alternative (kept for environments without curl access):
#   npm install -g @xai/grok

# Subscription-bound auth — preferred by AI Expedite
grok login

# Optional API-key fallback (only if no cached_token is available)
export XAI_API_KEY="xai-..."
```

> The official `install.sh` drops the binary under `~/.grok/bin`. macOS
> GUI/launchd-spawned agents inherit a sparse PATH that often excludes that
> dir, so both `gatherCLIAgents` and `GrokACPManager.Start` automatically
> fall back to `$GROK_BIN_DIR` (the override `install.sh` itself reads) or
> `$HOME/.grok/bin` when `exec.LookPath("grok")` misses — no shell rc edit
> required for detection or session startup.

The agent detects `grok` via `gatherCLIAgents` in [systemInfo.go](systemInfo.go)
and reports installed-status + version on the auth/token uplink. The CLI
Agents tab reads from `cliAgents[]` (see
[cliagent_usage_grok.go](cliagent_usage_grok.go)); when the user hasn't run
`grok login`, the entry still appears with empty account + dashed capacity
gauges so the user sees they need to authenticate.

## Model and effort discovery (Ship B5)

Every provider snapshot in `cliAgents[]` also carries what the CLI itself says
about its models — `modelDetails[{id, label, efforts, defaultEffort, noEffort}]`
and `modelsExhaustive` — probed once per binary and cached for 30 minutes
([cliagent_models.go](cliagent_models.go)): Codex from `~/.codex/models_cache.json`
plus the top-level `model` in `config.toml` (a cache written by a different
Codex build, or one missing the configured model, is reported non-exhaustive —
two Codex clients share that file); Antigravity from `agy models`, folding the
effort-suffixed slugs (`gemini-3.8-flash-high`) into one family with a scale
and marking unsuffixed slugs `noEffort` (`agy` refuses `--effort` for them);
Grok from `grok models` (order and default) enriched from `~/.grok/models_cache.json`,
which listing refreshes when signed in and which carries the per-model
`reasoning_efforts` menu the TUI's `/model` picker shows; Claude
Code as its alias set with the scale from `claude --help`, non-exhaustive;
OpenCode re-shaped from its readiness probe, non-exhaustive. A user-initiated usage refresh
resets the cache. The signed refresh receipt canonicalises both fields
(`testdata/cli_usage_refresh_receipt_vectors.json`, vector 4, mirrored in
terminal-service), so **terminal-service must deploy first**.

**Quota pool per model (Ship B6, v1.0.21).** A detail row also carries `pool`
when the device can SAY which quota pool the model spends: a model the
provider meters under its own window — the usage snapshot has a metric naming
that model (Claude Code's weekly Fable window or any other model-scoped window
Claude reports, a Codex per-model pool such as
`GPT-5.3-Codex-Spark`) — reports the window's key, the model id lower-cased,
which is exactly how shared-constants keys a nested sub-limit
(`nestedPoolNameFor`). The annotation is re-derived on every gather from THAT
gather's snapshot (`annotateModelPoolsFromUsage`), so the 30-minute probe cache
holds the raw discovery only. Every other model is reported WITHOUT a pool and
the backend falls through to the catalog rule (`cliAgents/<id>.modelPools`):
Antigravity's family groups stay there — `agy models` prints no group, and the
quota RPC meters groups ("Gemini Models", "Claude and GPT models") without
saying which model belongs to which, so the device does not guess a mapping
that would outrank the authored rule. A group named for ONE model (Gemini 4
Argon) is keyed by that model's id, so that one family reports its pool (see
"Rows: one-model groups" below). Antigravity's `model` is the saved `/model`
choice, resolved to a discovered family or not reported. Bounded to 64 bytes
(`cliUsageMaxModelPoolLength` = shared `MODEL_POOL_NAME_MAX`); an over-long
name is dropped rather than truncated, since a name truncated on one side only
matches no verdict and routes the model fail-open. Vector 5 of the shared
receipt file pins the `pool` byte layout; terminal-service's receipt allowlist
must carry `pool` before a device running this build reports it (a receipt
field the verifier does not know rejects the whole refresh).
`AIX_B5_HARNESS_OUT=<file> go test -run TestB5ModelDiscoveryHarness -v` runs the
real probes on this machine and writes the snapshot.

Three rules keep a probe from doing damage on the way:

- **A probe's deadline is derived, never fresh.** `runCLIAgentModelProbe` takes
  the caller's gather context and layers its own 20s cap on top, so
  `GatherCLIAgentUsageOnly` — which runs every provider serially under one 10s
  deadline — can never be held past that by a slow `agy models`. An
  inconclusive probe whose context expired is NOT cached, or one refresh that
  ran out of time would hide the agent's models for the whole 30-minute TTL.
  Under a bounded gather the probes are rationed by ONE
  `cliAgentDiscoveryBudget` shared across every provider (4s of time actually
  spent per gather, at most 2s per probe), and a probe never takes what the
  providers still to be polled need — 3s (one utilization probe) for each
  later parser that performs bounded I/O (Claude — one window per serial child
  it declares — Codex, OpenCode and Antigravity, whose loopback quota request
  also derives from the gather; only Grok reads purely local state), summed by
  `cliAgentUsageGatherReservesAfter`
  over the ordered run, so the first provider on a fully loaded box gets a
  short probe and the last gets the full cap. A probe the gather cannot afford is skipped
  and the cache answers; a cold cache reports nothing and the next gather asks.
  Discovery as a whole is therefore bounded under the refresh deadline. The
  same rule reaches OpenCode's readiness probes: `openCodeUsageParser`
  implements `ParseContext`, so `opencode models` and `opencode auth list`
  derive their 3s caps from the gather context (the earlier deadline wins) and
  an answer the deadline cut is returned uncached with the forced re-probe
  intact, instead of pinning "unknown" to the card for the readiness TTL. The
  optional `auth list` gets only what the gather can spare beyond the same 3s
  reserve (`optionalOpenCodeProbeContext`) and is skipped otherwise — the
  provider names then derive from the listed model ids — so a stall there can
  never have the conclusive `models` answer discarded as canceled. Claude's
  `claude auth status --json` (`claudeAuthStatusProbe`) takes the gather
  context the same way, so both of Claude's probes end with the gather.
- **`grok models` describes the same service, config and login as an ACP
  session.** `sanitizeGrokModelListEnv` starts from the maintenance-smoke
  sanitizer (every `GROK_*` stripped, telemetry / Rust noise dropped, the
  `grokNeutralisedIntegrationSwitches` pinned to 0) and restores an explicit
  allowlist — `grokModelListRoutingEnv`: `GROK_HOME` (the login and cache
  directory the merged cache is read from), `GROK_CONFIG_PATH`, the endpoint
  overrides (`GROK_API_BASE_URL`, `GROK_MODELS_BASE_URL`,
  `GROK_MODELS_LIST_URL`, `XAI_API_BASE_URL`) — plus `XAI_API_KEY` ONLY when
  `Config.EnableGrokAPIKeyFallback` is on, the same opt-in the ACP launch
  honours. Not the whole `GROK_*` family: `GROK_LOG_FILE` and
  `GROK_FUTURE_EXECUTION_OVERRIDE` change what a headless child DOES (a raw
  diagnostics sink outside the isolated home, a swapped execution path) and
  the smoke suite pins that no such sink is ever written. Listing with the
  routing vars stripped would ask the default service for a catalog the
  configured sessions never use, or list logged-out on a key-authenticated
  host, and publish that as exhaustive. And the list runs against an
  ISOLATED home built by `setupIsolatedGrokHomeFrom` exactly as a managed
  session's is — cached login copied in, the persisted `[model] api_key` only
  under the same opt-in — so a key the user never opted into cannot
  authenticate the list and publish another account's catalog; the cache the
  list just refreshed there is read first, the real home's cache is the
  fallback. If the isolated home cannot be built the list is NOT run against
  the real home — it fails closed like a managed session, and the cache alone
  answers. The isolated home is seeded with the ACP default runtime model
  (`grokACPDefaultModel`) so a key kept in the per-model
  `[model.<runtime>] api_key` form rides along under the opt-in as it does for
  a session. **Grok discovery is ALWAYS a floor** (`mergeGrokDiscovery` never
  raises `Exhaustive`): which account a session runs as is decided per
  session — the opt-in key, a per-model persisted key, an external
  `GROK_CONFIG_PATH` (possibly relative to the session's cwd), and the
  project's own `.grok/config.toml` found upward from that cwd — and a
  device-level probe has no session cwd, so it cannot prove it listed the
  catalog a given session will see; an exhaustive claim would let routing
  veto a model that session accepts. A backend catalog entry
  with its own id reaches discovery through its
  `capabilities.utilization.parserKey`, as the usage parser does; OpenCode's
  legacy `models` list drops an id past its own 2048-byte receipt bound (as
  the detail rows drop one past 256) and collapses repeated ids, which the
  receipt rejects as duplicate identities. **OpenCode discovery is ALWAYS a
  floor too**, for the same reason as Grok's: `opencode models` runs with the
  daemon's cwd, while a session runs in its repo, where a project-level
  `opencode.json` can add providers and models the device-level probe never
  lists.
- **Codex without a models cache still reports its configured model.** A fresh
  install or a cleared cache reports the top-level `model` from `config.toml`
  (basic `"…"` or literal `'…'` string) as a one-model, non-exhaustive floor,
  not nothing.
- **A Codex cache is ALWAYS a floor.** `models_cache.json` is server-fetched
  and only a `codex` run refreshes it, so the catalog can gain a model with no
  binary upgrade and a same-`client_version` cache would not know; Codex
  discovery is therefore never exhaustive (the writer-version comparison still
  drives Grok, whose list probe refreshes its cache live). And a model whose
  listed levels are all outside the shared union has an UNKNOWN scale —
  `noEffort` is reported only when Codex listed no levels at all, because
  `noEffort` tells the resolver to drop the flag.
- **Cache-only Grok discovery is a floor.** When the list command fails but the
  cache reads, `modelsExhaustive` is false regardless of the build-version
  match — Grok fetches this catalog from its backend, so it can gain a model
  with no binary upgrade and an exhaustive claim would let routing veto a model
  the CLI accepts.

Both `modelDetails` and the legacy `models` list are truncated to
`cliUsageMaxModelsPerProvider`; the receipt rejects a provider that exceeds it
on either field, so an over-cap vendor answer must never reach `canonicalProvider`
whole. Three more bounds follow from the same rule (Codex round 2 on #147):

- **A detail row the receipt would reject is dropped, not carried.** A model id
  over 256 bytes (the `modelDetails[].id` bound — the legacy `models` list
  allows 2048) or an empty id is filtered by `boundedModelDetails` before the
  cap, so a user-configured OpenCode provider id or a long vendor slug cannot
  turn the whole refresh into `usage result rejected`.
- **A capped or filtered list is not exhaustive — for any CLI.** OpenCode's
  readiness probe stops reading AT the cap, so a list of exactly that length
  may be truncated, and an id dropped from the details was still listed
  (OpenCode is never exhaustive anyway — see the floor rule above); for
  Codex / Antigravity / Grok the generic branch compares the bounded details
  against what the probe returned. In every such case `modelsExhaustive` is
  false, or routing would veto a model the CLI runs. The same bound guards
  `model`: a configured or reported default past 256 bytes is left unset
  rather than copied into a field `canonicalProvider` would reject.
- **A reset invalidates probes already in flight.** The cache carries a
  generation that every reset advances; a probe stores its answer only under
  the generation it started in. Otherwise the six-hour gather mid-probe when a
  user forces a refresh would repopulate the cache with its pre-reset list and
  the refresh would read that for the whole TTL.

## The no-tools maintenance smoke (`__cli_smoke__`, cliId `grok`)

Grok runs on the **same signed `__cli_smoke__` channel as Claude**:
`runGrokSmoke` in [cliagent_smoke_grok.go](cliagent_smoke_grok.go), argv from
[grok_argv.go](grok_argv.go), shared core in
[cliagent_smoke.go](cliagent_smoke.go). The harness dispatches
`__cli_smoke__` with `["grok"]` as the (HMAC-signed) first arg and receives one
correlated `__cli_smoke_result__`.

**Do not use `session_start` for a Grok `-p` / no-tools smoke.** The signed
`session_start` maintenance transport (`--tools "" --disable-web-search
--no-subagents --max-turns 1 --verbatim <marker prompt>`, promoted by
`sessionStartArgsForCommand`) is kept working for older publishers, but it is
a thin caller of the same builder: `StartSession` validates the wire request
with `validateGrokSmokeRequest`, stages the prompt in a file, and spawns the
**same canonical argv** below (`validateGrokSmokeShape` at both call sites).
It returns streamed frames, not a structured verdict. `grok agent stdio`
(the ACP path) refuses every root-only one-shot flag outright — silently
dropping `--tools ""` would turn a no-tools smoke into a fully tooled session —
and its error names `__cli_smoke__`.

Why this exists: the previous contract was a hand-frozen **12-token** child
argv re-asserted in two places, and it carried an **empty argv element**
(`--tools ""`). On Windows the `grok` on PATH is frequently an npm `.cmd` shim,
and a `cmd.exe` re-parse of the shim's `%*` can drop an empty operand, leaving
`--tools` to swallow `--disable-web-search` as its value. The child then exits
non-zero **during option parsing, before inference**, so no marker is ever
echoed and the pre- and post-update smokes fail identically — while `grok
models` (no empty operand, none of the contested flags) stays healthy, and the
post-update usage refresh replays the pre-update observation because the
smoke never fetched credits.

Canonical shape (rung 0, `streaming-notools-prompt-file`):

```
--output-format=streaming-json   # per-event NDJSON frames; `end` is the terminal envelope
--tools=                         # THE FIX: equals-form empty value, no separate empty argv element
--disable-web-search
--no-subagents
--max-turns=1
--prompt-file <0600 temp file>   # the marker prompt; never inline -p
```

- **No argv element is ever the empty string**, `--tools` is **always the
  equals form**, and the **marker nonce never appears in argv** — Grok's
  headless mode does not read a piped stdin, and `-p <nonce>` would sit in a
  process listing any local user can read, so the prompt is staged by
  `writeGrokPromptFile` (owner-only, under `~/.ai-expedite/grok-prompts/`) and
  removed exactly once after the child is reaped. All three are pinned by
  [grok_argv_test.go](grok_argv_test.go).
- `--no-auto-update` is **dropped from rung 0** (current builds reject it at
  the root command — exactly the pre-inference exit being reported — and the
  isolated home already pins `auto_update = false`) and `--verbatim` is gone
  (not a documented root flag; the prompt asks for a verbatim echo). Rung 1
  (`streaming-notools-prompt-file-legacy`) drops the two isolation switches
  and carries `--no-auto-update`, the flag set an older build documented.
- **Walk order follows the installed version** (`grokSmokeArgvShapesForVersion`):
  a build reporting a version below `grokSmokeHardenedFlagsMinVersion`
  (1.0.13, the first release documenting the isolation switches) tries the
  legacy rung first; everything else — including an unparseable version —
  keeps the canonical order. Every rung is always present, so a wrong guess
  costs one free pre-inference spawn, not the verdict. The legacy
  `session_start` smoke streams ONE child and cannot walk, so the
  version-ordered first entry **is** its resolution of a compatible rung: an
  older publisher's pre-update smoke against a pre-1.0.13 build is no longer
  rejected during option parsing before it can bless the upgrade.
- The ladder retries **only** on `flag_rejected` naming a flag another rung
  drops (`grokSmokeRetryableFlags`, derived from the shapes in both
  directions, never hand-listed): option parsing precedes inference, so a
  rejected rung costs no quota. A rejection of a flag every rung carries is
  reported as `flag_rejected` without a second child. The winning rung is
  cached per `(path, mtime, size)`; the session_start smoke takes its rung
  from the same cache.
- **Windows `.cmd` / `.bat` shim:** the smoke routes the launch through
  `cmd.exe` with an explicit command line (`grokSmokeShimCommand` →
  `configureGrokWindowsCommandLine`): `call "%AIEXPEDITE_GROK_SMOKE_SHIM%"
  <fixed flags> --prompt-file "%AIEXPEDITE_GROK_SMOKE_PROMPT_FILE%"`. Both
  paths ride in the environment, the script carries only the ladder's fixed
  flag tokens, and `HideWindow` survives. A native `grok.exe` is spawned
  directly. [cliagent_smoke_grok_windows_test.go](cliagent_smoke_grok_windows_test.go)
  (`//go:build windows`) round-trips every token through a real batch shim.

Pre-inference checks, all free (no turn spent, never pinned by the cooldown):
the binary must answer `--version` (`binary_missing`); the version must be
parseable and `detectGrokMaintenanceSmokeSystemConfig` must accept the system
config posture (`internal`, via the typed `grokSmokePreflightError` — the layer's
contents are never published); the auth-only, MCP-disabled isolated home from
`setupIsolatedGrokSmokeHomeFrom` must build (`internal`); and
`assessIsolatedGrokLaunch` must find a usable login (`not_logged_in`). The child
runs with `sanitizeGrokMaintenanceSmokeEnv` (every `GROK_*` / `OTEL_*` / Rust
diagnostic stripped, the integration switches pinned off), `GROK_HOME` /
`HOME` / `USERPROFILE` / `PWD` redirected into the isolated tree, and an empty
workspace as cwd.

Classification, onto the same closed sets as Claude:

| Observation | `errorCategory` | `diagnostic` |
| --- | --- | --- |
| Binary absent, `--version` non-zero | `provider_unavailable` | `binary_missing` |
| Unparseable version, refused system config, isolation setup failed | `internal_error` | `internal` |
| Isolated login unusable (`assessIsolatedGrokLaunch`) | `not_authenticated` | `not_logged_in` |
| `error` frame reporting auth | `not_authenticated` | `auth_error` |
| `error` frame reporting a limit / credit / outage | `provider_unavailable` | `provider_error` |
| The attempt's deadline killed the child | `provider_timeout` | `timeout` |
| Option-parse rejection of one of our flags | `protocol` | `flag_rejected` |
| Rejection of `--output-format` / `streaming-json` / `--prompt-file` | `protocol` | `framing_rejected` |
| Exit with no terminal `end` frame (non-zero, or clean with no frames) | `protocol` | `no_envelope` |
| `end` frame whose concatenated `text` deltas are not exactly the marker | `parse_failed` | `marker_mismatch` |

`text` frames are incremental deltas (`text`, or `data` from 1.0.13) and are
concatenated with **no separator** — the same rule `readOutputStream` applies
for the session smoke — because a separator at a frame boundary corrupts the
exact marker.

Cost and privacy posture match Claude's: one real inference turn per smoke
against the user's own Grok window, the 15-minute per-CLI cooldown keyed on
the binary stamp (`cliSmokeBinaryStamp`), `singleflight` collapse of concurrent
callers, at most one retry child per smoke and only on a pre-inference
rejection. Worst case per upgrade: 2 spent turns + 2 free rejected spawns. The
published result carries `{cliId, version, status, errorCategory,
markerMatched, durationMs, argvShapeId, diagnostic}` and nothing else; the
child's stdout/stderr, the prompt, the nonce, the resolved argv and the
isolated home's contents (`auth.json`, `config.toml`, the private log) are
never published or logged (`grokSmokeFailureLogLine` takes the stderr
**length**, not the bytes).

### Post-update freshness

"Usage freshens after upgrade" holds because three things hold together:

1. The cooldown is keyed on the binary stamp, so an upgrade **invalidates** the
   pre-update verdict and the post-update smoke actually executes.
2. The smoke child writes its `billing: fetched credits config` record into
   the isolated home; `runGrokSmoke` calls the existing
   `persistGrokManagedBillingSnapshot(isolatedHome, persistentHome,
   producerContested)` after the last child exits — whatever the verdict — and
   before the isolated home is removed. Same merge `waitForExit` performs for
   the session path; a contested producer still refuses the merge.
3. `grokNewestBillingObservation` ([cliagent_usage_grok.go](cliagent_usage_grok.go))
   resolves the card's observation as the **newest** of the persistent log tail
   (a direct run's own record, or a merged smoke / ACP record) and the live
   billing cache, so a direct (ACP) run, a terminal (session) run and a smoke
   all advance `latestObservedAt`. The account gate is upstream of that choice:
   a foreign record or a foreign live entry never ages the observation forward.
   One exception: when the newest observation carries no percentage (a log
   record, or a live read xAI answered without one) and the older source does,
   and both name the **same, still-open** billing period
   (`grokBillingSnapshot.samePeriod`, ends compared to the second), the number
   wins with its own older `observedAt` (a newer percent-less log record also
   owes a refresh). Across a
   period rollover the newer record still wins, so an empty new pool never
   borrows the old figure.

### Run-completion refresh

Grok ≥ 1.0.40 TUI records carry no `creditUsagePercent`, and headless Grok
(smoke, ACP, PTY `grok -p`) logs no billing record at all — every managed exit
merges `no-record`. The only source of a number is the live billing read
(below), so every finished Grok run owes one
([cliagent_usage_grok_freshness.go](cliagent_usage_grok_freshness.go)), the
same bounded run-completion refresh Codex and Antigravity have:

- **Arm / settle.** `runGrokSmoke`, `GrokACPManager.Start` and the PTY `grok`
  path (the managed `-p` argv or a maintenance smoke; subcommand carve-outs such
  as `grok login` spend nothing) call `armGrokUsageRunFloor` before the child
  spawns, and `grokUsageRunSettled` at exit, after
  `persistGrokManagedBillingSnapshot`. A run is covered when a reading for the
  signed-in account was taken at or after it **completed**; otherwise a debt is
  saved to `grok_usage_freshness.json` and the worker starts. Each live run
  gets its own floor (a taken millisecond moves it earlier), so runs armed in
  the same millisecond keep their own account. A smoke disarms only when every
  rung failed **provably before inference** (a spawn that never started, a
  rejected flag or framing, an auth refusal); a timeout, a no-envelope exit or
  a provider error may have been charged, so it settles like any other run.
- **Pay.** A process-wide single-flight worker spends at most 4 outbound reads
  per debt on the shared ladder (1 m / 2 m / 8 m / 30 m), at least 60 s apart.
  The read goes through `grokBillingReadOnce`, one `singleflight` flight per
  account shared with the Refresh click. Only a **numeric** reading — a
  percentage, or an on-demand pool with usage, each at its own time — pays:
  an `ok` that names a period alone is booked as `unmetered`, spends an
  attempt and stays on the ladder. `http_error` / `bad_response` spend budget;
  `login_busy` / `write_failed` / offline, and a caller that stopped waiting on
  the shared flight (`timeout` — the flight's own `ok` still pays), book free
  rungs. `no_login` / `no_account` / `unauthorized` spend one attempt each and
  book no rung: the gather's nudge only starts a booked rung, so a rejected
  login cannot cost a billing GET (and, for `unauthorized`, a `grok models`
  renewal) on every gather, while the next run that settles still reads. A
  newer run moves the debt forward but keeps its attempt count, and an
  exhausted debt re-opens only after the longest rung has passed since its
  last read. A debt whose account is no longer signed in is retired unpaid;
  one older than 6 h ages out.
- **Smoke.** The smoke waits for its first read up to
  `grokSmokeUsageSettleBudget` — two whole read budgets, login renewal
  included, because a Refresh flight sent just before the smoke completed
  must be outwaited before the smoke's own read; bounded by its own context — because terminal-service only
  asks for Grok usage on its own wakes: the signed `__cli_usage_refresh__` sent
  right after the smoke result must already find the number, even on a device
  whose token expired. That read bypasses the 60 s spacing, and a smoke that
  finished after the last read gets it even when the budget is spent, so an
  earlier transient refusal cannot leave the card stale after a green smoke.
  The verdict never depends on it.
- **Direct runs.** A run this agent did not spawn — `grok -p` or the TUI in the
  user's own shell, an IDE, the maintenance controller's shell, or an unarmed
  interactive PTY TUI in the persistent home — is found by Grok's own
  turn-completion line, `shell.turn.inference_done`, in the persistent home's
  `logs/unified.jsonl` (`grokBillingLogPath(grokPersistentHome())`, so
  `GROK_HOME` is honoured; isolated homes are never scanned — managed runs
  settle their own debts). `grokDirectRunScanIfChanged`
  ([cliagent_usage_grok_direct.go](cliagent_usage_grok_direct.go)) runs on the
  usage propagator's fallback poll (10 s), and `grokDirectScanAtStartup` once
  as the propagator starts, so a turn finished while the agent was down or
  mid-update is found at once:
  - **Bounds.** One `os.Stat` per poll; a read only when size or mtime moved,
    of at most 256 KiB of appended bytes from the in-memory offset
    (Stat-then-`ReadFull`). A rotation, a truncation, a changed log path or the
    first scan of a process reads only the newest 256 KiB; a partially written
    last line waits until it completes.
  - **Match.** A `bytes.Contains` pre-check, then a decode into `{msg, ts}`
    only (`ctx` is never decoded) and an exact `msg` match against the closed
    `grokDirectRunMarkers` set. A `ts` more than `grokBillingMaxClockSkew` ahead
    is ignored; a nearer future one is clamped to now.
  - **Owed rule (stateless).** The newest marker is owed a read when it is
    newer than the account's newest **numeric** live observation (an unmetered
    answer never covers a turn). The rule needs only the log and the cache, so
    it survives restarts and update hand-offs with no new persisted state.
  - **Gates.** The cursor advances while Grok is detected, the refresh is
    enabled and the agent is online and not draining or shutting down. The
    nudge additionally needs a signed-in account, no live armed run and the
    cooldown: a marker they defer is kept and re-evaluated on every later poll
    (including the first one after login), even with an unchanged log.
  - **Owner.** Every poll records the login it sees in a short in-memory
    sign-in timeline (`grokDirectMarkerOwnerLocked`), and a turn is paid only
    under the account that timeline places at its `ts`: a turn that closed
    before a switch (or a sign-out) belongs to the earlier account, never to
    whoever is signed in when the scan finds it. Only a process that has seen
    no login yet lets the next login adopt the turn; a turn written while the
    polls saw nobody signed in is never paid. Each account keeps its own
    pending turn (`grokDirectAttributeLocked`), and when two or more turns
    land between two polls that saw different logins the newest is paid under
    the later login, so turns on both sides of a switch are each paid.
  - **Cost.** `nudgeGrokUsageRefreshFor(now, turnTime, fp)` opens one debt
    whose completion is the turn's own time, so a reading already taken since
    pays it for free. The debt's budget, 60 s spacing and 30 min exhausted
    cooling bound continuous direct use to about one read a minute. A marker
    handed to the debt is never re-nudged: the debt's ladder owns it.
  - **Drift.** The marker is vendor-internal; a Grok release that renames it
    makes the detector go quiet, leaving the billing-record nudge below and the
    maintenance smoke's freshness gate as the alarm.

  The gather also nudges when `Parse` finds a percent-less billing record newer
  than every live answer (a TUI's own fetch), with that record's time as the
  completion.
- **Survive.** `StartAgent` calls `payOwedGrokUsageRefresh`, which re-arms a
  booked rung, pays one attempt for a debt with none, and owes one read for a
  floor the previous process never settled; `gracefulShutdown` stops the timer
  first and then drains in-flight arms and settles (`drainGrokUsageWrites`,
  bounded like Antigravity's), so an update hand-off cannot exit before the
  debt is on disk. Offline sends nothing and keeps the debt. Every mutation
  that must land — an arm's floor, a settle, a read's charge, a landed
  reading's retirement, a booked rung and a resumed debt's claim — goes through
  `grokUsageFreshnessTxn` and is retried (`grokRetryRefusedFreshness`) when
  another process's lock refuses it. A debt adopted at startup has no rung to
  claim, so it persists `workerClaimAtMs` (good for one payment pass) before
  its worker starts: two processes sharing the file never both read for it.
- **Redaction.** The state file holds epoch-ms integers, a counter, the hashed
  account fingerprint and a closed outcome code; log lines are
  `[cli-usage] grok refresh: <label> attempts=<n>`.

### Propagation to terminal-service

`grok` is a usage-hint provider (`cliagent_usage_propagate.go`, mirrored by
terminal-service's `CLI_USAGE_HINT_PROVIDERS`), so a reading that lands after
the session-end wake still reaches the card:

- `grok_billing_live.json` gains an additive `generation {epoch, counter}`
  (schema stays 1). `saveGrokBillingLive` is a read-merge-write transaction: a
  numeric read that commits a newer numeric `observedAt`, a changed
  `usedPercent` or a new period bumps the generation on this process's epoch
  and sends one `POST /device/:id/cli-usage/observed` hint. An unmetered read
  never bumps it, and inside the same open period it keeps the numeric
  reading (`numericObservedAt`) instead of erasing it; past the period end the
  kept number is never returned, covers no debt and is never recovered. A
  numeric on-demand pool (cap plus used) is versioned on its own: a newer or
  changed pool bumps the generation even when the credits window is
  unmetered, and keeps its own `observedAt` beside a kept percentage. A
  clear is versioned too: an unmetered answer that drops the account's
  number (a new period, or a kept figure whose period ended) bumps the
  generation once and marks the entry `cleared`, so the switch to Unknown
  is hinted like any other change.
- `grokUsageParser.ParseContext` publishes `usageGeneration` only for a
  numeric metric (credits or on-demand), or a versioned clear, the live
  cache won, on this process's epoch, once the cache
  has rotated (`grokGenerationRotated`), and reserves it for the signed
  refresh receipt (`observeCLIUsageGeneration`). Hints wait for that rotation.
- Startup recovery (`recoverGrokUsageGeneration`) moves a cache that still
  holds a numeric reading (or a versioned clear) for the signed-in account
  in an open period onto
  this epoch in one write and hints it once, so a reading captured just before
  an update is propagated after the hand-off. A recovery that must wait — for a
  refused write, or for a future-dated figure to become trusted — stays bound
  to that account: while another login is signed in it neither hints (a receipt
  under it could not carry the generation) nor ends, and it re-checks until the
  account is back or another account's read commits over the cache.

Pinned by [cliagent_smoke_grok_test.go](cliagent_smoke_grok_test.go)
(classification, budget, cooldown, redaction, prompt file),
[cliagent_usage_grok_freshness_test.go](cliagent_usage_grok_freshness_test.go)
(newest-source selection, same-period numeric preference),
[cliagent_usage_grok_run_debt_test.go](cliagent_usage_grok_run_debt_test.go)
(debt bounds),
[cliagent_usage_grok_refresh_restart_test.go](cliagent_usage_grok_refresh_restart_test.go)
(restart / self-update),
[cliagent_usage_grok_direct_test.go](cliagent_usage_grok_direct_test.go)
(direct-run marker scan),
[cliagent_usage_grok_direct_run_test.go](cliagent_usage_grok_direct_run_test.go)
(direct and managed runs end to end to a hint) and
[cliagent_usage_grok_post_update_freshness_test.go](cliagent_usage_grok_post_update_freshness_test.go)
(the upgrade end to end across the smoke and usage layers). The end-to-end
"real grok binary echoes the marker" case, and a numeric Grok row whose
`observedAt` follows a passing smoke against the real xAI endpoint, stay
manual pre-release checks on a Windows device.

## Why ACP, not TUI scraping

`grok` (no subcommand) launches an interactive TUI built around terminal
escape sequences. Scraping that output is fragile — Grok ships TUI redesigns
frequently and there are no stable parse anchors. ACP is the supported
machine-to-machine entry point and offers:

- Stable JSON-RPC 2.0 framing (newline-delimited stdio).
- First-class `authenticate` method that surfaces `cached_token` so we don't
  need to grovel through dotfiles ourselves.
- Streaming `session/update` notifications for assistant deltas, tool calls,
  and approval requests.
- Clean cancellation via `session/cancel` + stdin-close.

`buildGrokACPArgs` in [grok_acp.go](grok_acp.go) strips any caller-supplied
`agent` / `stdio` / `chat` / `tui` / `run` tokens that would re-enter the TUI
path, so orchestrator typos can't accidentally fall back to TUI scraping. It
also always injects `--no-auto-update` (and strips any caller-supplied
`--auto-update`) — the xAI headless/scripting docs recommend this for
automated ACP children so a background update worker can't race the
JSON-RPC handshake and pollute stdout with non-protocol bytes (which would
surface as `grok_acp_error` and fail the in-flight `initialize` call).

## Environment policy

[`sanitizeGrokACPEnv`](grok_acp.go) strips the same nested-IDE markers as
the Codex sanitiser (`CLAUDECODE=`, `CLAUDE_*`, `CODEX_IDE_*`) so downstream
tooling doesn't think it's running embedded inside another IDE. **`XAI_API_KEY`
is stripped by default** — the user must explicitly enable API-key fallback
for this agent via `enable_grok_api_key_fallback` in
[`config.go`](config.go) before the env var (and any caller-supplied
`--api-key*` / `--auth*` args) flow through to the child. Without that
opt-in:

- A developer with `export XAI_API_KEY=...` in their shell rc can NOT
  accidentally bill their xAI API wallet for Grok sessions launched by this
  agent.
- A misbehaving orchestrator can NOT override the cached-token preference
  by passing `--api-key`/`--auth` via `cmd.Args` — both
  [`buildGrokACPArgs`](grok_acp.go) and [`sanitizeGrokACPEnv`](grok_acp.go)
  enforce the gate.

`GROK_*` config dir vars (notably `GROK_HOME`) are always preserved so the
local `grok login` cached token remains discoverable.

## Approval policy

Per-tool permission prompts are **on by default**. xAI documents
`--always-approve` as the flag that skips them, and the design doc treats
`--auto-approve` as an equivalent name. Both flags — and the equivalent
config knobs `approval.mode=always|auto` and
`tools.always_approve=true` / `tools.auto_approve=true` — are stripped from
`cmd.Args` unless the workspace has explicitly opted into autonomous
execution via `enable_grok_always_approve` in [`config.go`](config.go).
Without that opt-in, a signed `grok_acp_start` cannot flip Grok onto
autonomous tool execution even if the orchestrator tries to forward the
flag (directly or through `-c|--config`). When approval needs to happen,
the orchestrator should route a JSON-RPC `permission/request` back through
the existing per-workspace approval gate and answer with
`permission/response`; the desktop never auto-allows.

A signed `permissionMode` on the START now decides it too (see "Coding agent
permission modes" at the end of this file): `fullAuto` adds `--always-approve`,
`ask` strips every spelling of it. `enable_grok_always_approve` stays as a
local way to make Grok's built-in level full auto.

## Workspace containment

Containment is **session-rooted**: [`GrokACPManager.Start`](grok_acp.go)
resolves symlinks on the requested cwd and stores the resolved path as the
session's own workspace root. Later `session/new` / `session/load` frames —
whose `params.cwd` originates in the orchestrator's LLM tool loop and is
model-suppliable — must resolve inside that root (`validateGrokACPSendCwd`),
so a session cannot be re-pointed outside the directory the start named,
including via symlink-escape paths under the workspace.

Start itself accepts any absolute, existing directory. It deliberately does
NOT compare the cwd against `Config.WorkingDirectory`: the server derives the
start cwd from its repo mappings (terminal-service `contributedPaths.util.js`),
and the device home is not a superset of those — the earlier device-home jail
refused directories the server itself had chosen (every repo checked out
outside the device home), while defending against nothing the same signed
command channel didn't already allow via claude/codex/exec. The antigravity
manager applies the same session-rooted model, re-resolving the cwd each turn
against the root captured at start (TOCTOU symlink-swap protection).

## Per-session timeout

`cmd.TimeoutMs` from the inbound `grok_acp_start` is threaded into
`GrokStartOptions.TimeoutMs`. When non-zero, Start arms a `time.AfterFunc`
that — on fire — publishes a typed `grok_acp_error` (`"timed out after Xms"`)
and kills the child; [`waitForExit`](grok_acp.go) then publishes the
terminal `grok_acp_ended`. Requested values above `grokACPMaxLifetime`
(6 h, same as the stale GC) are clamped so a misbehaving orchestrator
can't request a longer session than our GC tolerates.

## Lifecycle

`Start` spawns the child, registers it with the global process registry,
launches stdout + stderr reader goroutines, and synchronously acks
`grok_acp_started`. `End` closes stdin (ACP's documented graceful-exit
path), then escalates to SIGINT → SIGKILL on the 5s timeout cascade.
`CleanupStale` ends sessions older than 6 h so an orchestrator crash that
drops `grok_acp_end` can't leak grok children indefinitely.

Frames are **never silently dropped**: oversize frames, escape-amplified
envelopes, stalled publish queues, or scanner errors all surface a fatal
`grok_acp_error` and force-kill the child, then publish the terminal
`grok_acp_ended`. The orchestrator's JSON-RPC state machine relies on
seeing every frame in `Seq` order; a silent drop would deadlock.

## Enforcement points

- [`grok_acp.go` — `buildGrokACPArgs`](grok_acp.go) — forces the `agent
  stdio` entry-point argv, strips TUI / chat / run tokens, and (when
  `allowAPIKey=false`) strips caller-supplied `--api-key*` / `--auth*`
  args; (when `allowAlwaysApprove=false`) strips caller-supplied
  `--always-approve` / `--auto-approve` and the equivalent
  `-c approval.mode=always|auto` / `-c tools.always_approve=true` /
  `-c tools.auto_approve=true` config overrides.
- [`grok_acp.go` — `sanitizeGrokACPEnv`](grok_acp.go) — strips nested-IDE
  env markers; strips `XAI_API_KEY` unless `Config.EnableGrokAPIKeyFallback`
  is set; preserves `GROK_*` so the local cached-token path stays
  discoverable.
- [`grok_acp.go` — `grokACPRootOnlyArg`](grok_acp.go) — rejects (never
  strips) every root-only one-shot flag (`--tools`, `--max-turns`,
  `--prompt-file`, `-p`, …) and points the caller at `__cli_smoke__`.
- [`grok_argv.go`](grok_argv.go) — `grokSmokeArgvShapes` /
  `buildGrokNoToolsSmokeArgs` / `validateGrokSmokeShape` /
  `validateGrokSmokeRequest` / `sanitizeGrokMaintenanceSmokeEnv`: the ONLY
  source of the maintenance-smoke argv, for both `__cli_smoke__` and the
  `session_start` transport.
- [`cliagent_smoke_grok.go` — `runGrokSmoke`](cliagent_smoke_grok.go) — the
  probe: preflight → isolated home → prompt file → ladder → classify → billing
  merge → cleanup; `grokSmokeShimCommand` for Windows `.cmd` shims.
- [`grok_acp.go` — `pathInsideRoot`](grok_acp.go) — workspace containment
  helper (symlink-resolved, `filepath.Rel`-based, no `HasPrefix` shortcut).
- [`grok_acp.go` — `Start` deadline timer](grok_acp.go) — per-session
  TimeoutMs handling, clamped at `grokACPMaxLifetime`.
- [`pubsub.go` — `isGrokACPCommand` / `handleGrokACPCommand`](pubsub.go) —
  dispatches `grok_acp_*` commands; sources `GrokStartOptions` from
  `Config` + `cmd.TimeoutMs`; allowlist-gates `grok_acp_start` against the
  synthesised `grok agent stdio …` argv.
- [`grok_acp_test.go`](grok_acp_test.go) — pins the argv builder, env
  sanitizer, Send validation, full ACP handshake (initialize →
  authenticate → session/new → session/prompt → session/update →
  session/cancel → end), bad-frame surfacing, and missing-binary error.
- [`cliagent_usage_grok.go`](cliagent_usage_grok.go) +
  [`cliagent_usage_test.go`](cliagent_usage_test.go) — pins the
  cached-token discovery (auth.json + cached_token.json layouts,
  `$GROK_HOME` override) and the missing-login baseline entry.

# CLI Agent Integration — Google Antigravity (`agy`) native chat

Antigravity native chat is documented in full in
[`docs/antigravity-native-chat.md`](docs/antigravity-native-chat.md).

Summary:

- **Process model:** one-shot `agy` stream-json process per native turn; prompt
  is sent as an NDJSON user event on stdin and stdin is then closed.
- **Resume:** exact `--conversation <uuid>` only — never `--continue`.
- **Model and effort:** the START's `--model` / `--effort` ride on every turn
  (`antigravityNativeLaunchArgs`); every other START arg is dropped.
- **Native ID capture:** after first turn, from
  `~/.gemini/antigravity-cli/cache/last_conversations.json` (cwd key) with a
  conversations-dir snapshot fallback.
- **Manager:** [`AntigravityNativeManager`](antigravity_native.go).
- **Pub/Sub:** `antigravity_native_{start,send,end}` →
  `antigravity_native_{started,message,stderr,error,ended}`.
- **Minimum version:** agy ≥ 1.1.15 (stream-json stdin support).
- **Permissions:** `--dangerously-skip-permissions` on native-chat and all
  session paths (remote users cannot answer local prompts). Native chat and the
  normal pipe-based session path use stream-json stdin; only the Unix PTY
  compatibility path retains `--print <prompt>` argv delivery.

## Grok login keeper (why `grok login` was needed every 6 hours)

Grok Build's login is a 6-hour access token plus a refresh token that
**rotates on every use**: a refresh answers with a new pair, and the old
refresh token stays redeemable only for a short grace window (measured on
2026-09-15 with `grok` 1.0.30: accepted 44 s after rotation, rejected 2.5 min
after). When a refresh is rejected the CLI signs that home out — it deletes
`auth.json` — and the user is back at `grok login`. The CLI itself refreshes
silently, inside `grok agent stdio` too, 5 min before expiry
(`GROK_AUTH_EARLY_INVALIDATION_SECS`), and hot-reloads `auth.json`.

Every Grok run this agent starts uses an isolated temp **copy** of the login
(`grok_isolated_home.go`) that is deleted when the run ends. The first copy to
reach the 6-hour mark refreshed, took the only live token with it, and left
the real home holding a refresh token xAI revoked two minutes later. The next
thing to touch the real home — the user's own `grok`, or a new copy taken
after the 6-hour mark — was signed out. Every computer running the agent
needed `grok login` every 6 hours, and the frontend had learnt to call a
Grok "refreshable" deadline a hard one.

`grok_login_keeper.go` applies one rule: **the newest credential of the
account wins everywhere.**

- Every 20 s the keeper reads the real home. Inside 30 min of expiry
  (`grokLoginKeepAhead`) it runs `grok models` against the real home with
  `GROK_AUTH_EARLY_INVALIDATION_SECS=1800`, so the CLI refreshes now. A copy
  therefore never reaches its own 5-minute refresh point while the keeper runs.
  A renewal that changes nothing (CLI missing, xAI unreachable) is retried
  every 5 min, not every tick.
- After every renewal — the keeper's or the live probe's — and on every tick,
  `reconcileGrokLogin` writes the newest same-account credential (ordered by
  the CLI's `create_time`) into the real home and every live copy, atomically
  (write beside, rename over). A copy that refreshed on its own is written
  BACK to the real home within one tick, inside the grace window; a renewed
  real home is fanned OUT to the copies, which hot-reload it. Copies of another
  account are never mixed in.
  Removing an isolated home reconciles first, so a short `grok models` run
  that refreshed hands its credential back before the file dies; and the tick
  reconciles BEFORE judging the real home, so a copy's newer credential is
  written back rather than the superseded real one being renewed. Renewal and
  reconciliation run under one login lock.
- `grokLoginGuard` still serializes renewals (two rotations minutes apart sign
  the loser out) and still keeps a copy from being taken mid-renewal, but a
  live copy no longer blocks a renewal: it receives the result instead.
- The keeper also sweeps `grok-acp-home-*` directories older than 24 h that no
  live process owns (178 had accumulated on one computer since July). Every
  agent process holds an exclusive lock on `aix-owner.lock` inside each home
  it created, released by the OS when it dies, so a second agent process on
  the same computer (the dev and the release channel) never sweeps a home
  whose session is still running, however old the directory looks. A
  candidate is registered as a copy before removal, so a newer credential an
  earlier process left in it is written back to the real home first; the
  removal goes through `removeIsolatedGrokHome` so a linked conversation
  store is unlinked, never deleted.
- Two agent processes can share one Grok home (the dev and the release
  channel on one computer). A renewal pass — write-back, CLI, fan-out — holds
  the cross-process `aix-renew.lock` beside the real home's `auth.json`, so
  their keepers never rotate one refresh token twice; the loser skips its
  tick (the probe reports `login_busy`). Before renewing, a keeper also
  looks at every `grok-acp-home-*` home in the temp dir it did not create —
  another process's live copies and the orphans of a process that died
  right after a child refreshed: a newer same-account credential one of them
  holds is written back to the real home instead of the superseded token
  being renewed. Those copies are read, never written. The keeper finds the
  CLI the way the launchers do (PATH, then the installer's `~/.grok/bin`).
- Every `auth.json` replacement stages its bytes in a uniquely named file
  beside the target (`os.CreateTemp`), never a fixed name: two agent
  processes reconciling one home must not rename each other's half-written
  bytes into place.

Frontend: `UNTRUSTED_AUTO_RENEWAL_PROVIDERS` (cliAgentAvailability.js) is empty
again from the same day; a genuine sign-out still reaches it as authState
`missing`, because the CLI deletes the file.

Never test rotation by reusing a real home's refresh token from a copy: the
real one is revoked two minutes later.

## Antigravity quota capture (why `agy` needs an active poller)

Claude and Codex leak their usage numbers passively — Claude prints a rate-limit
line on stdout that [`captureClaudeRateLimitLine`](cliagent_ratelimit.go) merges
into a fingerprint-scoped cache, Codex and Grok write files that outlive the run.
`agy` does neither. Its quota is served **only** by the language server each CLI
run starts on a random loopback port, and that server dies with the process.

The consequence: the `__cli_usage_refresh__` gather runs when nothing is
executing, so it never finds a port, replays the cached snapshot with its
*original* `observedAt`, and the CLI Agents card ages a day-old pool no matter
how many runs succeed. That is the `observed_stale` /
`latestObservedAt = 2026-08-28T05:13:22Z` symptom.

With the poller armed, that same replay carries the **in-run** `observedAt`: the
gather still finds no port, but the snapshot it loads was written while the run's
own server was alive. The gather adds no post-smoke probe of its own; the only
read that happens after the run releases is the capture's own 2s tail (below),
which is still an in-run read and can itself write a newer `observedAt` while the
server shuts down.

`ParseContext` replays that cache under three predicates, not one. Current
identity comes from `~/.gemini/antigravity-cli/settings.json`, or from legacy
`~/.agy/config.json` when the modern file is absent:

1. **Scoped load.** The cached `accountFingerprint` equals the fingerprint of the
   account that identity file names — replayed as stored.
2. **No identity on disk.** That is the usual case, since the account lives in
   the OS keyring, so the fingerprint is empty and `loadAntigravityQuotaSnapshot`
   refuses by construction. The cache is then replayed under the account that
   PRODUCED it (`loadAntigravityQuotaSnapshotByProducer`) and the card names that
   account. **No live probe is required for this.**
3. **A recent live probe outranks the file.** When the identity file names
   someone the cache does not match, a live probe from the last
   `antigravityLiveProducerTTL = 2m` (a Refresh click) whose own server named the
   cache's producer wins: the cache is replayed and the card takes the *probe's*
   account and plan, because that server's login is newer than the one the file
   still records. The probe is matched against the CACHE, never against
   `settings.json`. A **Code Assist** read (the click on a gated build, or the
   run-completion refresh below) was taken with the stored keyring login
   itself, so its attestation does not age out with that TTL: the reading carries
   it on disk (`storedLoginRead`) and it holds for as long as the cache still
   carries that reading (`antigravityProducerAttests`), across a restart or a
   self-update. Without that, a reading the refresh landed minutes before the
   next periodic gather fell back to `Unknown` rows whenever `settings.json`
   named a different account — or whenever the agent was replaced in between.

A file-named account with no such probe and no matching cache leaves the reading
unreplayed.

[`cliagent_usage_antigravity_capture.go`](cliagent_usage_antigravity_capture.go)
closes that gap by reading the server **while it exists**:

- **Armed at every spawn.** The arm sites are
  [`runOneShot`](antigravity_native.go) (native chat, `"native turn"`),
  [`runPTYCommand`](pty_session_unix.go) (tty=true session + `execute`,
  `"PTY session"`), [`StartSession`](session.go) (pipe session path,
  `"pipe session"`, released in `waitForExit`),
  [`runLocalCommandUnix`](pubsub.go) (tty=false `execute` — the bare-exec route,
  which a DIRECT `agy …` takes on Windows too, `"local execute"`) and
  [`runLocalCommandWindows`](pubsub.go) (the WRAPPED Windows transport chain,
  `"windows execute"`). Native chat calls
  `startAntigravityQuotaCapture` directly — it already knows it is spawning
  `agy`; every other site goes through `armAntigravityCaptureForCommand`, which
  pairs `commandRunsAntigravity` with the arm in one place so a site cannot drift
  out of step with the classifier. Windows has no PTY path, so capture there
  comes from native chat, the pipe path and `execute`.
  `commandRunsAntigravity`
  ([`cliagent_usage_antigravity_command.go`](cliagent_usage_antigravity_command.go))
  sees through every wrapper transport terminal-service emits
  (`wrapperScriptPayload` in [`headless_env.go`](headless_env.go)): the POSIX
  shells' `-c` / `-lc`, `cmd /c` and `/k`, PowerShell's `-Command` / `-c`, and
  `powershell`/`pwsh` `-EncodedCommand <base64>` — the wrapper flag is matched at
  ANY argument index, so `-NoProfile` / `-NonInteractive` / `-OutputFormat Text`
  ahead of it change nothing. That includes the `scriptMode: "file"` launcher whose
  outer payload carries the real script as a nested base64 literal. The decoded
  script is a classification input and nothing else — it is never logged,
  persisted or returned, and the only value that leaves that file is a bool. A
  payload over `antigravityClassifyMaxPayloadBytes` (256 KB) classifies as *not*
  Antigravity rather than growing the decode budget, and that cap is applied to
  an `-EncodedCommand` argument BEFORE it is decoded
  (`encodedCommandFitsClassifyBudget`): the payload is base64 of UTF-16LE, so an
  argument whose base64 already exceeds the bound cannot decode under it, and
  refusing on the encoded length keeps an oversized argument from allocating the
  base64 buffer, the UTF-16 slice and the decoded string on the way to being
  rejected. The nested file-mode literal needs no separate check — it is only
  reached from a script that already passed the cap.
- **One shared, refcounted poller.** Concurrent `agy` runs join the same
  goroutine; it stops when the last one releases it.
- **Timing is everything.** The server dies *with* the child, so a post-exit
  probe cannot be relied on to find anything. The poller therefore probes
  **immediately at arm**, then ramps
  (`antigravityCaptureInitialPollInterval = 250ms` ×
  `antigravityCaptureInitialPolls = 12`, covering server bind time and short
  turns) down to `antigravityCapturePollInterval = 3s`. Arm timing is per path:
  native chat, PTY, the pipe session and the Unix `execute` arm **after a
  successful `Start`**, so the immediate probe cannot run before the process
  exists, and a failed spawn arms nothing at all.
  `runLocalCommandWindows` is the exception. It has no single post-`Start` hook —
  each transport in the chain (encoded-argument PowerShell, temp `.ps1`, a
  dedicated one-shot process, `runViaShell`, the persistent instance and its
  fallbacks) owns its own process — so it takes one `defer` arm at **function
  entry**, before any child exists. What that costs is not one wasted probe:
  PowerShell startup alone is 300–800ms, and until a port is memoized every tick
  is a full discovery attempt that walks both install trees. So the pre-server
  window is several log scans — the immediate probe plus a 250ms tick for as long
  as the ramp lasts (`antigravityCaptureInitialPolls = 12` discovery attempts,
  ≈3s), then one every 3s. Those attempts are bounded by the same
  `antigravityCaptureMaxAttempts = 200` / `antigravityCaptureMaxDuration = 15m`
  caps, after which the poller parks (or, with no port memoized, returns and
  waits for release). **An early arm is not a guarantee of capture:** a server
  that binds and exits entirely inside a gap between ticks is never sampled, and
  with `memoPort == 0` there is no tail to catch it either, so that smoke still
  finishes stale. What the entry-time arm does buy is that a sequential failover
  through the chain cannot double-arm.
  Arming is still gated on the classifier: a **classified** Windows execute arms
  once at entry and releases on return even when no transport ever starts a
  child; an **unclassified** one gets `armAntigravityCaptureForCommand`'s no-op
  release and arms nothing at all (`antigravityCaptureArms` stays 0 —
  `TestAntigravityFreshness_NonAgyWindowsExecuteArmsNothing`).
  Note the route split: a DIRECT `agy …` on Windows never reaches that defer.
  `runLocalCommand` sends it to `runLocalCommandUnix` on the `isAntigravityCommand`
  predicate (the CLI streams, and wrapping it in PowerShell breaks the stream), so
  it arms `"local execute"` after a successful `Start` like the Unix path.
  `runLocalCommandWindows` owns only the WRAPPED transports.
- **Bounded discovery, continuous live-port reads.**
  `antigravityCaptureMaxAttempts = 200` and
  `antigravityCaptureMaxDuration = 15m` bound attempts that may scan logs. Once
  either cap is reached, a memoized live port continues receiving cheap 3s
  loopback reads until the run ends; no further log scans occur. If no port was
  found, the poller parks until release.
- **A short tail after the last release.** A turn's quota is debited at the END
  of the turn, and the execute path releases the instant `Wait` returns while the
  server is still shutting down and still answering. So after the last armed run
  releases, the poller keeps reading for `antigravityCaptureTailGrace = 2s` —
  memoized port only, no discovery and no log scanning. A run that exits with no
  memoized port, or one stopped by the CSRF gate, skips the tail entirely. That
  tail is the last in-run read, not a second gather.
- **Cheap.** The expensive part of a probe is log scanning (4 files ×
  2×128 KB), not the RPC, so the winning port is memoized for the life of the run
  and rediscovered only after an RPC failure. One HTTP client/transport is reused
  for the poller's lifetime and its idle connections are closed on shutdown.
  Install bases are re-resolved on each discovery attempt, so an `agy` self-update that migrates `~/.agy` →
  `~/.gemini/antigravity-cli` mid-flight is picked up without a restart.
- **Monotonic writes.** `saveAntigravityQuotaSnapshotIfNewer` never lets a
  slower in-flight probe age the card backwards for the same account; an account
  switch always wins regardless of timestamps.
- **Redaction allowlist.** Only `observedAt`, `accountFingerprint`, `account`,
  `plan`, the numeric buckets, the disabled ones (`disabledBuckets`) and the
  unobserved ones (both identity-only — `bucketId`, `group`, `displayName`,
  `window`, `resetTime`, never a fraction, description or remaining amount;
  see "Rows" below) are persisted
  (`sanitizeAntigravityQuotaSnapshot`, which also drops unplottable windows and
  length-clamps every string). Discovered ports, log text, argv, prompts and
  `settings.json` contents are never written to the cache and never logged. A
  reading the server could not attribute (`GetUserStatus` failed) is retried on
  the next tick rather than cached under a settings-file account.
- **Test seam.** `AIEXPEDITE_AGY_CAPTURE_INTERVAL` shortens the tick and
  `AIEXPEDITE_AGY_CAPTURE_TAIL` the tail window (both mirror
  `AIEXPEDITE_AGY_QUOTA_CACHE`); a non-positive or unparseable value falls back
  to the shipped constant.

### Antigravity ≥ 1.2.2 refuses loopback quota reads (the CSRF gate)

Everything above assumes the language server answers a bare loopback POST. From
`agy` 1.2.2 (first seen 2026-09-11) it does not: a CSRF interceptor in front of
every RPC answers

```
401 {"code":"unauthenticated","message":"missing CSRF token"}
```

on the HTTP and the TLS port alike, before and after the server has
authenticated its account. The per-run `x-codeium-csrf-token` value is
generated by the CLI and handed only to its own tool subprocesses
(`ANTIGRAVITY_CSRF_TOKEN` + `ANTIGRAVITY_LS_ADDRESS`). Established on a 1.2.3
install on 2026-09-15, and worth not re-deriving: print mode (`agy -p`, the
only headless mode) loads `hooks.json` but fires no hook event
(SessionStart / PreInvocation / PostInvocation / Stop / PreToolUse); a
user-level `mcp_config.json` stdio server does start in print mode but
receives no `ANTIGRAVITY_*` variable; an `ANTIGRAVITY_CSRF_TOKEN` set on the
`agy` spawn is not adopted ("invalid CSRF token"); the value is composed per
child spawn, not kept in the process environment block; and no Origin /
Referer / Sec-Fetch variant is exempt. Workspace-level `.agents/hooks.json`
and `.mcp.json` never load from an untrusted directory.

The server was only ever a proxy for Google's Code Assist API, and the OAuth
token it uses is on the machine: `agy` keeps it in the OS keyring (Credential
Manager `gemini:antigravity` on Windows, Keychain service `gemini` / account
`antigravity` on macOS, secret-service on Linux) as JSON of the shape
`{"auth_method", "id_token", "token": {access_token, token_type, refresh_token,
expiry}}` — read off a real entry's key names on 2026-09-15; a bare OAuth2
token JSON is accepted too, and an entry in any other shape is logged by its
key names only. **On macOS the Keychain returns that JSON inside go-keyring's
base64 envelope** (`go-keyring-base64:<base64>` — the Go library `agy` stores
through encodes before `security add-generic-password`), which v1.0.24-26
logged as "not a JSON object" and reported `codeassist_no_login` on every
Refresh while Windows, whose Credential Manager blob is unencoded, worked;
v1.0.27 strips the prefix and decodes (`decodeAntigravityKeyringEnvelope`,
prefix-driven so the Windows / Linux paths are untouched). So a gated build is read the way the Grok and Claude
probes read theirs — the CLI's own stored credential against the vendor's
endpoint ([`cliagent_usage_antigravity_codeassist.go`](cliagent_usage_antigravity_codeassist.go),
keyring readers in `antigravity_keyring_*.go`):
`POST https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary`
(**the `daily-` host `agy` itself uses**: the production host `cloudcode-pa`
answers the same request with an unspent pool, every bucket at 1.0 with
`resetTime` = now + window, which showed "0 % used" on every Antigravity row
until the host was corrected on 2026-12-02) with `Authorization: Bearer` **and agy's own `User-Agent`**
(`antigravity/cli/<version> (aidev_client; os_type=…; arch=…; auth_method=consumer)`,
`antigravityCodeAssistUserAgent`): Google licenses the endpoint per client and
identifies the client by that header — the same token with Go's default
User-Agent is answered `403 PERMISSION_DENIED / SUBSCRIPTION_REQUIRED` ("You
do not have a valid license of this product"), which is what v1.0.24-25 logged
as `codeassist_unauthorized` on every Refresh (found and verified on AIE2,
2026-09-15; v1.0.26 carries the header). The account is named by the stored `id_token` else
Google's userinfo, persisted through the same allowlisted snapshot path under
that account's fingerprint. Only the Refresh click runs it, only once the
loopback route is known gated; the agent never refreshes the token itself (an
expired token gets `renewAntigravityStoredLogin` — an uncached `agy models`,
since `agy` refreshes its keyring token on every run — then one retry; still
expired is reported as `codeassist_token_expired`). A token inside the 15 s
skew is first waited out to its expiry + 1 s, and the click renews only when
its remaining budget, after that wait, still covers the child's 20 s cap —
the renewal starts the device's shared 5-minute spacing clock, so a child the
click's budget would cancel is left to the debt worker instead. Each probe's
expiry note travels in its own context, so a click and a debt read running
together never take each other's. Endpoint overrides are loopback-only, redirects
are refused, no proxy is inherited, the refresh token is never decoded.
Outcomes are the `codeassist_*` codes in the device log; a non-2xx status is
logged by number so a moved request shape (400) is distinguishable from
Google being down (5xx).

What the agent does instead ([`cliagent_usage_antigravity_gate.go`](cliagent_usage_antigravity_gate.go)):

- `antigravityPostJSONOutcome` classifies the refusal (`antigravityRPCGated`)
  apart from every other failure; `fetchAntigravityQuotaOnPortOutcome` and
  `fetchAntigravityQuotaDetailed` carry it up.
- **The run-scoped poller stops at the first refusal** and parks until the run
  ends (no 15-minute log scan collecting 401s, no tail window).
- **The Refresh click stops at the first refusal**, kills the probe `agy`
  before its model turn, and records the build in the gate marker
  (`antigravity_quota_gate.json` in the agent's data dir;
  `AIEXPEDITE_AGY_QUOTA_GATE` relocates it). Later clicks on the same build
  spawn no `agy` at all (outcome `gated`). The marker is per build — an
  `agy` update is tried the first time it is seen — and expires after
  `antigravityQuotaGateRecheck` (24 h); a successful reading clears it.
- **The card says why, only while it has to.** The parser keeps the last
  snapshot with its original `observedAt`; while no reading newer than the
  gate marker exists it sets `notice` / `noticeSeverity: warning` naming the
  build and that reading's date, instead of striped bars with no explanation.
  A reading the Code Assist route took after the refusal outranks the marker
  (`antigravityGateOutranksReading`; the poller re-noting the same refusal
  keeps the marker's first `observedAt`). The "a run completed after the last
  observation" log line is suppressed while the build is gated — nothing could
  have captured it.

### Run-completion freshness: the debt a finished `agy` run owes

The gate above leaves a hole the poller cannot fill. On **every current build**
the in-run capture reads nothing, so a finished direct or terminal `agy` run
left `observedAt` exactly where it was — and the one route that still returns
numbers, the Code Assist read, was wired to the Refresh click only. A passing
CLI-maintenance smoke was therefore still followed by a days-old reading.
[`cliagent_usage_antigravity_freshness.go`](cliagent_usage_antigravity_freshness.go)
gives Antigravity the run-completion path Codex
([`cliagent_usage_codex_freshness.go`](cliagent_usage_codex_freshness.go)) and
Claude (`triggerClaudeUsageProbeAfterRun`) already have, at a fraction of the
size: no rollout scanning, no cursor, one outbound read.

- **Arm.** `startAntigravityQuotaCapture` calls `armAntigravityUsageRunFloor(now)`
  and keeps the returned floor in the run's capture handle. All five spawn sites
  inherit it, because they all reach that function — no new call sites. The
  floor is returned immediately and PERSISTED on a goroutine, like
  `armCodexUsageRunFloor`: this is the spawn path (the Windows chain arms at
  function entry), and arming must never block the run. A write that loses the
  race with its own settle costs nothing — the arm only raises the floor, and a
  floor left behind for a run that did get its reading is dropped by the
  payment's cached-reading check before any request is sent.
- **Settle.** The handle's `Finish` runs `antigravityUsageRunSettled(floor, pid,
  captured, gated)` on its own goroutine, inside its `sync.Once`. It must **not**
  wait for the poller: the poller is refcounted and exits only when the LAST
  armed run releases, so settling there would park a finished run's refresh
  behind a long interactive session sharing it. The decision is a time
  comparison, never a flag — and the instant compared against is the run's
  **completion**, not its start: a turn's quota is debited at the END of the
  turn (`antigravityCaptureTailGrace`), so a snapshot taken while the run was
  still going (a Refresh click mid-run, an overlapping run's Code Assist read)
  does not contain this run's usage and must not count as coverage. The debt
  therefore asks for, and clears on, a reading
  (`cachedAntigravityObservedMs`) taken at or after that completion, compared
  EXACTLY. `observedAt` is RFC3339 seconds (the card's wire format), so the
  cached snapshot also carries `observedAtMs` — local only, never on a metric —
  and `antigravitySnapshotObservedMs` resolves a reading without it (cached by
  an older agent) to the START of its second. No grace is added: rounding a
  reading up to the next second is exactly how a Refresh click a few hundred
  milliseconds before completion used to pass as the run's own reading. The
  cache's newer-than guard orders two readings in the same second by the same
  instant, so a post-completion reading is not refused as "not newer".
  `captured` (`antigravityCaptureLastPersistedMs`) is a hint that the poller
  reached a server while the run was going, and appears in the log line. It is
  never coverage by itself — that snapshot predates the turn's debit — but it
  does mean the post-release tail is being paid, so an UNGATED run waits for it
  (`antigravityAwaitPostRunReading`, bounded by `antigravityCaptureTailGrace +
  antigravityPostRunReadingGrace`, polling the cache and never the ref-counted
  poller). That wait is what keeps an ungated build spending no outbound read
  per run. On a gated build no tail is paid and nothing waits, so every current
  build decides immediately on the comparison above.
- **Pay.** One `probeAntigravityQuotaCodeAssist` per debt, then one retry after
  `antigravityRefreshAfterRunRetryDelay` (5 s) — `antigravityRefreshAfterRunMaxAttempts
  = 2`, each under `antigravityCodeAssistTimeout` (8 s), under a process-wide
  single flight, with one debt at a time (a later run's floor REPLACES the
  pending one rather than queueing). A settle that finds the flight held
  records a **re-arm** rather than dropping its request, and the running worker
  takes another pass — without it, a run that finished while the worker was one
  read from returning (its read succeeded, the login is gone, the interval
  blocked it, or it was the startup replay's single attempt) would have nobody
  working its debt and would wait for the NEXT run, or the next agent start, to
  be refreshed at all. Attempts are booked against the debt GENERATION they
  were spent on (`antigravityDebtID`), so a run that settles between a read and
  its write keeps the full budget its own floor is owed. Both mirror
  `codexRunDebtWorker`'s `claimWorker` / `takeRearm` / `releaseWorker` and
  `codexDebtID`. A new debt's first read is spaced by
  `antigravityRefreshMinInterval` (60 s); a retry within one pass is the same
  unpaid run and bypasses it, as does the startup adoption. A debt the interval
  blocks is KEPT and handed to the refresh schedule below, which comes back for
  it once the interval lapses. The Refresh click does not go through this
  worker, so a user-initiated refresh is never throttled by it — but its Code
  Assist read does record `lastPaidAtMs` (`antigravityRecordClickRead`, and
  nothing else: no attempt, no clear, no floor), so a nudge in the click's own
  follow-up gather cannot send a second read seconds later. **Ceiling: one
  outbound call per minute, whatever the run volume** — 200 short runs in an
  hour still spend at most 60.
- **It never runs a model turn, and it renews an expired login once.** Since
  `agy` 1.2.2 the debt is the only route that returns numbers, so an expired
  stored login that nothing renews inside the controller's 90 s + 30 s window
  is a stale card. `codeassist_token_expired` with the token already PAST its
  expiry stamps `loginRenewedAtMs` on the debt (persisted BEFORE the child
  starts, so a restart or self-update loop cannot renew twice for one debt),
  runs `renewAntigravityStoredLogin` — an uncached `agy models` through
  `refreshCLIAgentModelDiscovery`, i.e. the same child model discovery already
  runs every 30 minutes, registered as an own child (`beginAntigravityOwnChild`)
  so its log never owes, its list stored back into the model-probe cache — and
  on `renewed` reads again in the SAME attempt (the expired read spent nothing,
  so the second one is neither spaced nor charged twice; a scheduled pass with
  one attempt still takes it). The renewal is single-flighted and spaced
  `antigravityLoginRenewMinInterval` (5 min) per device, shared with the
  Refresh click; it maps its closed result (`renewed` / `still_expired` /
  `spaced` / `unavailable`) from the keyring expiry before and after the child,
  and never reads, logs or persists the token. Anything but `renewed` keeps the
  debt on the free rung, as before. A token INSIDE the 15 s skew but not yet
  expired (`agy` still considers it valid, so `agy models` would not renew it)
  books `antigravityRetryLoginRenew` at its expiry + 1 s (clamped to
  [now + 1 s, now + the free rung]). Offline, uninstalled, shutdown and
  `codeassist_no_login` are decided before any renewal and never spawn one; the
  token is never refreshed with `agy`'s client secret. The renewal relies on
  `agy` writing a renewed token back to the keyring, which only a real device
  can prove — the device log line `Stored login renewal finished (renewed |
  still_expired | …)` shows it. The build the request
  identifies itself as comes from `antigravityCodeAssistBuildVersion` — the same
  cached `--version` detection already ran, shared with the click; on a cold
  cache that is one short `<agy> --version` child (bounded by
  `machineInfoProbeTimeout`), which warms the cache the next gather needs. An
  unresolvable build is fine: `antigravityCodeAssistUserAgent` falls back to the
  pinned build the licence rule was verified on.
- **Skipped entirely while offline** (`IsOffline`): an offline agent makes no
  outbound request, and the debt is kept — with its budget — on the schedule's
  free rung rather than retiring, because offline is temporary. An **uninstalled** `agy` retires it without an
  attempt — no retry and no notice for a provider the card no longer shows.
  "Uninstalled" resolves the ACTIVE catalog's command for the provider
  (`antigravityCatalogCommand`, falling back to `agy`) through PATH and the
  installer bin dir, exactly as `gatherCLIAgents` does, so a catalog that points
  Antigravity at another spelling cannot have the card detect the CLI while the
  worker retires its debt as missing.
- **Clear.** `settleAntigravityRunFreshness` is called from inside
  `writeAntigravityQuotaSnapshotLocked`, so EVERY route that lands a reading is
  a settler: the in-run loopback, the Code Assist read, a Refresh click, a
  concurrent run's poller. The lock order is cache → freshness → live runs;
  nothing under the freshness lock may read the cache. A covering reading also
  retires the run FLOOR — but only down to the oldest floor still protected
  (`antigravityOldestProtectedFloorMs`: the managed runs
  `armAntigravityUsageRunFloor` registers and the settle releases, plus live
  direct-run candidates — see Run discovery below). A reading taken
  while a run is going does not hold the usage that run is still spending, so
  dropping the marker outright would leave a crash or self-update before that
  run's settle with neither a floor nor a debt, and no recovery refresh.
- **Survive.** The debt is a file (`antigravity_quota_freshness.json` in the
  agent's data dir; `AIEXPEDITE_AGY_FRESHNESS` relocates it, and every rewrite
  is temp-file + rename like the quota snapshot's, because a truncate-in-place
  interrupted by exactly the kill or self-replace this record exists for would
  read back as invalid JSON, i.e. no debt at all), so `StartAgent`'s
  `payOwedAntigravityUsageRefresh` re-arms a retry the previous process booked
  and that is not yet due (for its remainder, paying nothing — a restart loop
  must not burn the budget in seconds), or else pays ONE bounded read for a run
  the previous process never settled (crash, restart, self-update) and puts any
  remainder back on the ladder — placed after `isOffline`
  is published so the first attempt honours offline mode, and run entirely off
  the boot goroutine. It adopts only a floor stamped BEFORE that call's own
  instant: the replay is spawned, so a session of this process can arm first,
  and converting a live run's floor would book a completion time for a run
  still going — the reading it triggered, taken at the run's start, would then
  satisfy that run's own settle and leave it with no refresh at all.
  (`codexOweInterruptedRun` guards the same race with `armedLocally`.) A floor further than
  `antigravityRunFloorLocalSkew` (30 s) ahead of `now` is a clock rollback and is
  discarded rather than parked in the future; a debt older than
  `antigravityRefreshOwedMaxAge` (6 h) retires, so an unpayable one can never
  pin a worker or a warning forever. Until then a spent debt keeps its
  `outcome`, so the notice can say why the figure is behind.
- **Report.** `antigravityFreshnessNotice(lastObservedAt, now) (notice, pending)`
  is the single accessor — no caller reads the state file. `notice` is empty
  until the debt's budget (`antigravityRefreshDebtMaxAttempts`) is spent, except
  for an expired stored login, which is worded at once ("the next Antigravity
  run renews it", or — once the debt's own renewal ran and did not help — "could
  not be renewed; sign in again with the CLI if the next run does not restore
  the reading"). The three causes are a missing
  login, an expired one, and a read that kept failing. It is worded on a gated
  build too: `ParseContext` lets the gate banner own the card while the gate is
  the newer fact, and renders this notice in the gated arm otherwise — before,
  every current (gated) build's spent debt could never say anything. `pending`
  doubles as the "is a debt owed" query, and suppresses `antigravityMissedRun`
  for the same run so the pair cannot double-report it.
- **Close-out.** Each debt the worker sees end (paid, `no_login`, or out of
  budget) prints one line: `Run refresh closed (route=settle|nudge|adopted
  outcome=<code> runToReadSec=<int> attempts=<n> renewals=<n>)`. `route` is in
  memory only (a generation nobody noted, e.g. after a restart, reports
  `adopted`); `runToReadSec` is the reading's instant less `refreshOwedFloorMs`
  (-1 when no reading paid it), `renewals` comes from `loginRenewedAtMs`.
- **Redaction.** The state file holds `schemaVersion`, six epoch-millisecond
  fields (the fifth is the schedule's `nextAttemptAtMs`, the sixth the debt's
  `loginRenewedAtMs`), an attempt count, the `gated` bool, the hashed `accountFingerprint`
  (written by the PAYMENT — at arm time no server has named an account; it is
  diagnostic only, since clearing is decided by time alone) and a closed-set
  `codeassist_*` outcome. Never a token, a keyring payload, `settings.json`
  contents, an account email, a command line, a prompt, a port or log text.
- **Not covered, deliberately:** `commandRunsAntigravity` still does not peel an
  interpreter nested inside a composite statement (`cd repo && powershell
  -EncodedCommand <b64>`), so such a run arms nothing. Widening the classifier
  now costs an outbound Google call per false positive, so it belongs in its own
  change with its own false-positive review.
- **Test seams.** `AIEXPEDITE_AGY_FRESHNESS` relocates the state file;
  `antigravityRefreshAfterRunRetryDelay`, `antigravityRefreshMinInterval`,
  `antigravityRunDebtRetryLadder`, `antigravityRunDebtFreeRetryDelay` and
  `antigravityRefreshNudgeCooldown`, `antigravityLoginRenewMinInterval`,
  `antigravityExitWatchInterval` and `antigravityExitStableFor` are vars so a
  test pins them small; `renewAntigravityStoredLoginFn`,
  `refreshCLIAgentModelDiscoveryFn` and `antigravityLoginRenewDetectedFn` drive
  the renewal without a real `agy`;
  `antigravityUsageRefreshWaitIdle` waits the single-flight worker (and a firing
  rung) out, and `stopAntigravityRunDebtRetry` cancels a pending rung. The mock CLI mode `antigravity-quota-gated`
  (`session_integration_test.go`) is a child-owned language server that refuses
  every RPC — the shape every current build has.

### Refresh schedule: a kept debt always comes back

The worker above used to have no clock of its own. The minimum-interval defer,
`IsOffline()`, `codeassist_token_expired` and a transient miss that spent the
pass's attempts all left the debt on disk with nothing scheduled to return to
it, and the (then 30-minute) age-out discarded it unpaid and unmentioned — so a
maintenance pass that ran `agy` twice inside a minute ended green with a day-old
reading. [`cliagent_usage_antigravity_refresh_schedule.go`](cliagent_usage_antigravity_refresh_schedule.go)
gives the debt a bounded schedule and a second, state-independent trigger.

- **One process-wide timer.** Every pass that keeps the debt hands it to
  `antigravityScheduleRunDebtRetry`, which persists `nextAttemptAtMs` beside the
  debt and REPLACES the single `time.AfterFunc`, so concurrent settles cannot
  multiply attempts. Each firing re-reads the debt first (a rung for a debt
  another route paid, or a generation a newer run replaced, does nothing) and
  runs the worker with ONE attempt; the 2-attempt / 5 s same-pass retry stays
  on the settle-driven pass only.
- **The ladder.** By attempts already booked: 60 s, 2 m, 8 m, 30 m, clamped at
  the last rung, at most `antigravityRefreshDebtMaxAttempts = 5` outbound Code
  Assist reads over the debt's life (the per-pass cap stays
  `antigravityRefreshAfterRunMaxAttempts = 2`). The first rung equals the
  minimum interval on purpose, and every rung is pushed out to
  `lastPaidAtMs + antigravityRefreshMinInterval` so an attempt never fires only
  to defer. A refusal that spent no outbound read spends no budget. A deferral
  on the minimum interval alone cannot recur, so it waits the 30 s rung or the
  interval's remainder, whichever is later. Offline and an expired login CAN
  recur, and the budget cannot bound them, so their free rung grows with the
  debt's age (30 s, then as long as the debt has been owed, capped at the 30 m
  rung): a device that stays offline or keeps an expired login costs a couple
  of dozen local checks over the 6 h age-out rather than one every 30 s (each of
  which is a `security` / `secret-tool` child on macOS / Linux).
  `codeassist_no_login` is terminal and books nothing. A spent budget books
  nothing and clears `nextAttemptAtMs`.
- **Survives restart and self-update.** `nextAttemptAtMs` has its own rebase
  rule — it is legitimately up to 30 minutes ahead, which the floors' 30 s skew
  ceiling would discard — and a value past any rung the ladder can book is a
  backwards clock step that resolves to "due now". `gracefulShutdown` stops the
  timer (before the update-handoff return, so a rung cannot fire into an exiting
  process); the next process re-arms it from the file.
- **The gather's nudge.** After the notice/gate switch, `ParseContext` calls
  `nudgeAntigravityUsageRefresh(now, observedAt, owedLog)` — the discovery tick
  calls the same entry point. It arms the worker when a pending debt's booked
  rung is due (a timer lost to sleep), or — with no debt pending — creates one
  floored at the newest OWE-READY run (a finished foreign run as the log index
  classifies it; see Run discovery below) when that floor postdates the
  replayed reading. That second trigger is what makes a run
  converge when no spawn path classified it, including an `agy` the user ran in
  their own shell: it reads the user's own quota with the login `agy` already
  stored, exactly as the Refresh click does. Both the nudge and the
  `antigravityMissedRun` diagnostic use one predicate,
  `antigravityRunBehindObservation(observedAt, newestLog, slack)`: the
  diagnostic keeps `antigravityMissedRunSlack` (60 s), while the nudge passes 0
  — both instants are fixed once a run ends, so a run that finished inside the
  slack would be invisible to it forever — and instead requires the log to be at
  least `antigravityRefreshMinInterval` old (the settle guard) UNLESS the log
  index proved the run's exit (`nudgeAntigravityUsageRefreshFloor` with
  `antigravityOwedFloor.Proven`; `nudgeAntigravityUsageRefresh` is the
  non-proven wrapper), compares at the
  card's one-second resolution, and skips while a run of this process is still
  live. Bounded by the minimum interval (which a click's read now feeds) and
  `antigravityRefreshNudgeCooldown` (60 s); it never touches an existing debt,
  never lowers `runFloorMs`, and a device with nothing owed makes no request.
  The backstop depends on `agy` writing run logs under `antigravityQuotaBases`,
  re-resolved per gather so the `~/.agy` → `~/.gemini/antigravity-cli`
  migration keeps working; the spawn-site arm stays the primary trigger.
- **Gated builds stop paying for refused reads.** `startAntigravityQuotaCapture`
  reads `antigravityQuotaGateFor("", now)` once at arm time. A matching marker
  still arms the run floor and still settles with `gated: true` (reusing that
  one read), but starts no poller goroutine and scans no logs; the gather on
  such a build skips port discovery and the loopback fetch; its owe-ready run
  comes from the log index like every other build's. A
  same-version server-side fix is then picked up at the marker's 24 h recheck
  rather than on the next run — the gate's existing contract for the click,
  extended to the run path. `antigravityCaptureStopped` returns an
  already-closed channel when no poller has ever been armed.
- **Cost.** Nothing grows with workspace size. At most five reads per unpaid
  run, and at most one read per `antigravityRefreshMinInterval` per device
  whichever trigger fires; the retry lines log counters and durations only.

### Run discovery, managed-run evidence and the propagation bound

After an `agy` update the card could still show Antigravity with no numeric
metric although the post-update maintenance smoke passed. The debt machinery
above was sound; three gaps kept utilization unobservable. Every `agy` log was
treated as a finished run — including the agent's OWN `agy models` children, so
each model probe owed a read ("behindBy=1s; refresh owed") — a direct run was
judged finished after 60 s of log silence whether or not it was still running,
and nothing noticed a direct run until a gather happened. Google also OMITS
`remainingFraction` for a bucket with nothing left, so an account whose every
bucket is spent answered with nothing chartable.
[`cliagent_usage_antigravity_log_index.go`](cliagent_usage_antigravity_log_index.go)
closes the first three; managed-run evidence closes the last where it safely
can.

- **Own children.** `agy models` (`discoverCLIAgentModels`, which now runs
  Start → hook → Wait so `withProcessStartHook` hands it the PID) and the
  Refresh click's live probe call `beginAntigravityOwnChild(home)` before they
  start, with `defer child.done()` registered first (a start failure, an early
  return or a panic still releases it) and `setPID` after Start. `done()`
  reads at most 8 new files whole (under 256 KB) and OWNS a file only when its
  SOLE PID block is the child's and its `{size, mtime}` did not change while it
  was read. While an own child runs, `ParseContext` skips the missed-run
  diagnostic and the nudge, and the nudge returns without stamping its
  cooldown. The index remembers the last 64 own and 64 managed PIDs with their
  start tokens, so a PID the OS reuses for a user's `agy` reads as a direct run,
  not as ours. When a token is unreadable (the user's run has already exited),
  the PID still matches only a log named no later than the remembered run's
  exit, which `Finish` and `done()` record: a run that started after ours ended
  cannot be it.
- **Discovery tick.** One process-wide 60 s timer (`startAntigravityDiscovery`,
  from `StartAgent`; stopped by `gracefulShutdown`) runs while `agy` is
  installed. Each tick lists names only, per base, and classifies the names the
  previous tick did not have. It re-stats a bounded watched set — the newest 32
  names, up to 32 owned files, 8 candidates and up to 32 `noPID` logs — plus a
  collision-grace list of at most 64, and reclassifies any file whose size or
  mtime changed: an owned file that grows becomes foreign (a direct run started
  in the same second appended its block), a `noPID` file that gains a block
  becomes a candidate. An owned or `noPID` entry evicted by its cap stays in
  the grace list until its name-second is more than 2 min old
  (`antigravityCollisionGrace`): after that no new run can share the name.
  Gathers use the same pass (`antigravityNewestOwedLog`) and stat at most the
  newest 32 names plus the candidates — never all of `agy`'s unpruned logs.
- **Candidates.** A foreign log newer than the reading holds up to 4 foreign
  PIDs (a 5th sets `pidOverflow`) with their `processStartToken`s. Managed and
  own PIDs never count. A live PID (`probeRecordedProcess`: ours or unknown)
  keeps the run live and arms its first-seen instant as a protected floor
  (`armAntigravityCandidateFloor`, persisted as `runFloorMs` so a restart
  adopts it); `antigravityOldestProtectedFloorMs` (managed runs plus
  candidates) replaces the managed-only floor wherever a reading rolls the
  floor back. Once every PID is gone (a recycled PID is gone) the run is owed
  — floor `max(log mtime, exit seen)` — or released without a read when a
  reading lands after the exit. It is owed AT ONCE, and marked proven, when its
  exit is proven (`antigravityExitProvenLocked`): every PID was recorded live
  with its start token and is gone now, or every PID was already gone at first
  sight (a short `agy -p` smoke that started and ended between passes) and the
  log's size and mtime stayed unchanged across two observations at least
  `antigravityExitStableFor` (5 s) apart — an append inside that window (a run
  still writing its startup lines, a same-second run sharing the file) restarts
  the check — or was last written a whole 60 s before. An unreadable PID or
  `pidOverflow` is never proof. A log that keeps changing after its run is gone
  keeps the old bound (60 s after the exit was seen), as do `noPID` logs, the
  sentinel and hold-limit owes. A process-only PID tracked by its token is
  proven the same way. A proven floor reaches the nudge as
  `antigravityOwedFloor{At, Proven: true}`, which skips the nudge's 60 s settle
  guard (cooldown and read spacing still apply). A run held only by unreadable or overflowing PIDs is owed at
  6 h with one counter line. Past 8 candidates, live PIDs move to
  process-only tracking (up to 64); past that a sentinel keeps the oldest floor
  armed and is released only by an OK `ScanCLIProcessesChecked` showing no
  untracked unmanaged `agy`, or at 6 h. A `noPID` log is owed after 60 s idle
  and is never dropped silently.
- **Fast exit watch.** On the discovery tick's own goroutine, a second ticker
  (`antigravityExitWatchInterval`, 5 s) exists only while a candidate (live, or
  exited and awaiting its stability check), a process-only PID or an unpaid
  proven floor is tracked (`antigravityExitWatchWanted`); a pass outside the
  tick (a gather, the startup scan, a detached hand-off) wakes it to re-decide.
  Each poll (`antigravityExitWatchPass`) probes the tracked PIDs by start token
  and stats each tracked candidate file — at most 8 × 4 `OpenProcess` checks
  plus 8 stats, and the process-only PIDs (≤ 64) — under the index lock, with no
  directory listing and no sentinel scan; a changed file is re-read only once
  none of its PIDs is live. When it owes a run it drops the lock, runs one
  discovery pass and nudges with `proven`. While a proven floor is unpaid each
  poll re-nudges it, so a nudge refused by the cooldown, the read spacing or a
  running own child (the renewal's own `agy models`) is retried within 5 s; a
  nudge that starts the worker stamps the cooldown, so this cannot multiply
  reads. Once a debt covers the floor the watch stops tracking it
  (`pendingOwedProven` cleared) and the debt's own schedule owns it, so a
  terminal `no_login` debt leaves no 5 s polling behind. It stops with the tick.
- **Freshness bounds (direct and managed).** A managed run with a valid login is
  read at settle, ~1–8 s after the run, or by `max(now + 30 s, lastRead + 60 s)`
  under the read spacing (≤ ~60 s). An expired login is renewed and read again
  in the same pass (≤ ~35 s); a token inside the skew band is retried at its
  expiry + 1 s (≤ ~50 s). A direct run is first seen by the next listing (the
  60 s tick, or a gather every 15 s while the maintenance controller polls),
  proven within one 5 s watch poll and nudged: ≤ ~35 s with the controller
  polling, ≤ ~70 s on ticks alone, ≤ ~90 s once the 60 s read spacing or the
  nudge cooldown applies. Budgets are unchanged: ≤ 5 outbound reads per debt,
  the 6 h age-out and the ladder; a renewal is a local child, capped at one per
  debt (persisted) and one per 5 min per device.
- **Startup scan.** `adoptAndPayOwedAntigravityRunDebt` runs the first pass
  before adopting: every name whose `cli-YYYYMMDD_HHMMSS` start (local time,
  less 1 h of DST slack) is at or after the cached reading, capped at the newest
  256, plus live unmanaged `agy` from an OK checked scan. Its floors are applied
  only after the previous process's floor was adopted, so a candidate armed now
  cannot mask it.
- **Checked scans.** `ScanCLIProcessesChecked` and
  `ScanProcessAncestryChecked(rootPID)` (processes_windows.go, rules in
  processes_parse.go) return `ok=false` for a failed query: PowerShell must
  print the `AIX_SCAN_OK` trailer from inside `try { … -ErrorAction Stop }`;
  WMIC's CSV header or `No Instance(s) Available.` is a valid empty result
  whatever its exit code; no backend is never ok. Off Windows,
  `ScanCLIProcessesChecked` is never ok; `ScanProcessAncestryChecked` reads
  `/proc` on Linux and `sysctl kern.proc.all` on macOS
  (processes_ancestry_*.go) and lists the root itself first, since a POSIX
  shell given one simple command execs it in place. `ScanCLIProcesses` wraps
  the checked scan, so the orphan scanner's allowlist is unchanged.
- **Capture handle.** `startAntigravityQuotaCapture` /
  `armAntigravityCaptureForCommand` return `*antigravityRunCapture` (nil for a
  command that is not agy; every method of a nil handle is a no-op). Native and
  pipe-session call `SetPID(cmd.Process.Pid)` after Start. PTY and Unix execute
  call `SetStarted(cmd, pid)`: `SetPID` for a direct `agy`, `SetWrapper` for a
  shell wrapper such as `bash -c "agy …"`. The wrapped Windows chain (`runLocalCommandWindows`: encoded, file-mode,
  shell, fallback and the persistent host via `HostPID`) calls
  `SetWrapper(pid)` as each transport starts. The wrapper resolver scans the
  wrapper's tree at once, then 5 more times 0.5 s apart (so an `agy` that
  fails fast is still seen alive), then every 5 s, at most 60 scans in all,
  only while the command runs,
  takes the first `agy.exe` (`agy` off Windows) within 3 levels whose start is not before the
  capture floor (the persistent host outlives every command), marks it managed
  and stops. `Finish` stops it and settles with the PID. An `agy` still alive
  at `Finish` (same start token) was launched asynchronously
  (`Start-Process agy`, `agy … &`): `handOffAntigravityDetachedManagedPID`
  moves it from the managed ring to process-only discovery with a candidate
  floor, so it is owed after its own exit rather than settled with its wrapper.
- **Managed-run evidence (in memory only).** The settle reads the run's OWN
  PID block (`antigravityPIDBlock`) and, when that block names both
  `authenticated successfully as <email>` and a `RESOURCE_EXHAUSTED … Resets in
  X` of at least 2 min, keeps `{resetAtMs, fingerprint, atMs}` — at most 4
  events, each kept until its reset passes or the 6 h debt horizon ends, whichever is first; the email is reduced to its fingerprint at once.
  Both quota routes resolve the reply's account BEFORE converting buckets
  (Code Assist through `antigravityCodeAssistIdentity`; loopback through
  `GetUserStatus`, after the CSRF-gated quota check). An OMITTED fraction
  (`antigravityWireFraction` keeps omitted, null, valid and invalid apart) is
  charted as fully consumed only against an event with the same fingerprint
  whose reset is within 2 min of the bucket's (otherwise it is kept for
  diagnosis and never published, see "Rows" below); null and invalid are
  skipped; a
  failed identity lookup applies no evidence. Direct runs never contribute (a
  login switch between two direct runs could attribute one account's
  exhaustion to another).
- **Propagation bound.** Local cache, from run exit to a persisted reading,
  with the tick running: a managed run lands by exit + 70 s (exit + 3 min when
  the first read fails and the 60 s rung succeeds); a direct run by
  exit + 2.5 min (exit + 3.5 min). The ladder's worst case is about 41 min,
  after which the notice reports the failure. The card then follows the
  existing active loop (`__cli_usage_refresh__` about every 5 min for 45 min
  after a wake): managed runs wake the device, so their reading reaches the
  card within about 5.5 min; a direct run does not, so its landed reading is
  published at the next wake or when the CLI Agents tab is opened.
- **Update survival.** `gracefulShutdown` stops the tick and drains in-flight
  writes for up to 5 s (`drainAntigravityUsageWrites`), so a settle or arm
  racing an update handoff lands; a write still stuck is abandoned and the
  floor its arm persisted at spawn is adopted by the next process.
- **Notices.** `codeassist_unauthorized` is worded "Google refused the stored
  login's quota read, so the reading could not be updated." A spent
  `codeassist_bad_response` debt uses the unplottable wording only while the
  latest in-memory attempt on THAT debt generation got a 200 with nothing
  chartable (`antigravityCurrentAttempt`); another outcome, a new generation or
  a retirement clears it. The persisted outcome set is unchanged.
- **Strict redaction.** Nothing new is persisted: the freshness file keeps its
  fields and outcome values, and the signed refresh gains no field. New log
  lines are fixed labels plus integer counters only —
  `[antigravity-quota] quota reply shape: groups=N buckets=N …` once per
  distinct shape (at most 8 per process), the discovery hold counter and the
  shutdown drain line. Google's status / reason strings, bucket keys, windows,
  paths, PIDs and emails are never logged; only the HTTP status is, as before.
- **Acceptance limitations (recorded).** Each stays at "no chartable windows"
  or an older reading: an all-exhausted reply after a DIRECT run only; an
  all-exhausted reply across an agent self-update (evidence is in memory); an
  all-exhausted wrapped run whose `agy` exits before any resolver scan sees it
  (after exit nothing ties its log to the wrapper rather than a direct run); a
  direct run that started and ended while no agent ran, with more than 256 logs
  started since the last reading; on macOS / Linux, a direct session still live
  across an agent restart whose log is not in the startup listing gets only the
  adopted reading; and more than 64 owned / `noPID` evictions inside one 2-min
  collision window, where a same-second direct run appended to an overflowed
  file is missed until another run owes a read.
- **Cost.** `agy` never prunes its logs (3,706 after 11 weeks on the reporting
  device, about 50 a day). A tick is one name-only `ReadDir` per base (O(n), a
  few ms at that size; it starts to matter around tens of thousands of names
  per base), stats of new names, and at most 104 watched plus 64 grace stats.
  Process-only tracking needs no file stats. The wrapper resolver's
  `Get-CimInstance` scan (about 1 s) runs back to back for its opening ramp,
  then every 5 s, only while a wrapped managed
  `agy` run is live and unresolved, at most 60 times per run.
- **Test seams.** `antigravityCandidateProbe`, `antigravityProcessStartToken`,
  `antigravityProcessScan`, `antigravityDiscoveryInterval`,
  `antigravityAncestryScan`, `antigravityWrapperRampEvery`,
  `antigravityWrapperScanEvery`,
  `antigravityExhaustionEvidenceFn`, `antigravityShutdownDrain` and
  `runProcessScanCommand` (Windows); `antigravityLockOrderCheck` makes taking
  the live-runs or freshness lock while holding the index lock panic. The mock
  CLI mode `antigravity-pid-block` writes a real second-stamped log with its own
  PID block (and, with `TEST_MOCK_AGY_EXHAUSTED_AS`, a login and a 429).

### Rows: one-model groups, window spellings, disabled and unobserved buckets

`antigravityQuotaMetrics` renders one row per bucket, labelled
`<group without " Models"> — <window label>` exactly as before.

- **One-model groups (2026-11-02).** Paid Google AI Pro meters Gemini 4 Argon
  in a weekly group of its own. Sent without a model, shared-constants read
  that row as the account's own window, so one spent Argon week read "Limit
  reached" and routing skipped every Antigravity model. Every row of a group
  named for ONE model now carries `model` =
  `antigravityGroupModelKey(group)` ("Gemini 4 Argon" is `gemini-4-argon`,
  agy's own family id, so `annotateModelPoolsFromUsage` pools that family).
  No model for "Gemini" / "Claude and GPT" (`CODING_AGENT_INDEPENDENT_POOLS`),
  a plural "… Models" family group, a period or whole-account name
  (`NON_MODEL_GROUP_RE`, copied verbatim), a name with an em dash, or one with
  no ASCII letter or digit. Apart from the plural check, which only the device
  can make (the label drops the suffix), that is shared-constants'
  `codingAgentWindowModelScope` rule for a label-only row, so an older agent's
  row and this one are one window. The key function is pinned to
  [`testdata/antigravity_group_model_key_vectors.json`](testdata/antigravity_group_model_key_vectors.json),
  a byte-identical copy of shared-constants
  `tests/fixtures/antigravityGroupModelKeyVectors.json`: change both together.
  The group is clamped to 96 bytes before rendering, so a live reading and its
  replay give the same label and model.
- **Window spellings.** `5h`, `daily`, `weekly` and `monthly` are unchanged. A
  window spelled as one length (`7d`, `604800s`, `pt5h`, `1mo`) takes the
  canonical kind and label only inside a tight band (session 295–305 min,
  daily 1435–1445, weekly 10020–10140, monthly 28–31 days). Any other length
  gets an open kind, `window_<n><m|h|d>` ("4-hour window", "14-day window"),
  which the card cannot age by length yet. A word (`fortnightly`) is still
  skipped, so a reply of only such windows is still no observation.
- **One row per identity.** Rows sharing (kind, label, model), such as `weekly`
  and `7d` in one group, are published once, as the more constrained (a figure
  beats Unknown, less left wins): both receipt verifiers reject a whole refresh
  over a duplicate. Past the 32-row cap, the first rows in display order are
  kept.
- **Disabled buckets.** Google marks a bucket the account is not entitled to
  with `"disabled": true` (`agy`'s `QuotaSummaryBucket.GetDisabled`). It is
  classified FIRST, before its fraction or any exhaustion evidence is looked
  at: a disabled bucket is never a row and never a routing input, so a disabled
  one-model group (Argon) leaves its model unpooled, and an omitted fraction
  that evidence names can no longer read "Limit reached" for capacity the
  account never had. Only a literal JSON `true` disables; absent, `false`,
  `null` and any malformed value (string, number, object) leave the bucket
  enabled, so a reply-shape change can never suppress real capacity — if Google
  renames the field, disabled buckets reappear as rows until the decoder
  follows, and the `disabled` shape counter drops to 0 in agent.log. An enabled
  bucket, spent or not, is unchanged. A disabled bucket with a recognised
  window is cached by identity in `disabledBuckets` (never in `buckets`, which
  an older agent charts by fraction); an unrecognised one is dropped. The
  32-entry cap is shared: numeric buckets, then disabled, then unobserved.
- **All-disabled replies.** A reply holding a disabled bucket with a
  recognised window is an observation even with nothing to chart: it replaces
  the cached rows, settles a run's refresh debt (`codeassist_ok` on the Code
  Assist route), and the card shows the two Unknown placeholders, which stay
  fail-open server-side. A reply of only unrecognised-window disabled buckets
  is no observation and leaves the cache alone.
- **Schema 2.** The cache is written under `schemaVersion: 2`. A replayed
  reading from an older schema may chart a disabled bucket, so a gather that
  replays one (no fresh reading, no own child running) hands the nudge an aged
  floor at now (`antigravityOutdatedSchemaFloor`) unless a run floor the
  reading does not cover, or a gated build's aged floor, already applies. It
  costs one Code Assist read per computer with a stored login, bounded by the
  nudge cooldown, the minimum read interval, the retry ladder, the attempt
  limit and the debt's age-out; it never replaces a terminal debt, so a
  computer with no stored login keeps its v1 rows until a run brings a new
  reading. The version is still never a read gate.
- **Unobserved buckets.** An enabled bucket's omitted fraction that no evidence
  names, with a recognised window and a reset, is cached in `unobservedBuckets`
  (never in `buckets`) for diagnosis only. It is never published as a row and
  never counts toward an observation. Google omits a SPENT bucket's fraction
  (proto3 drops a zero). An Unknown row would read server-side as an open,
  fail-open pool: a fully spent account would read Partial, and as the newest
  sample it would displace another computer's evidence that the bucket is
  spent. Shape counters `windowsGeneric`, `omittedUnobserved` and `disabled`
  count these cases — integers only, never a bucket identity or a figure.
- **Saved default model.** `agy` runs its saved `/model` choice whenever no
  `--model` is passed. The agent reads only the `model` key of
  `~/.gemini/antigravity-cli/settings.json`, or of `~/.agy/config.json` when the
  modern file does not exist. It reports the result as `model` only when it
  resolves to a discovered family: an exact id, a slug (`gemini-4-argon-medium`)
  or a label matching exactly one family ("Gemini 4 Argon (Medium)"). Anything
  else reports nothing.

# Live usage probe — the Refresh click on the CLI Agents card

Passive capture only ever reports what the last run left behind, so a CLI that
was not used for a day showed a day-old pool whose windows had since reset
(every row striped). A **click** on the card's Refresh button now asks each
provider for its current figures before the gather runs
([`cliagent_usage_live_probe.go`](cliagent_usage_live_probe.go)).

- **Only a click.** terminal-service adds the first arg `live-probe` to the
  `__cli_usage_refresh__` it sends for `source: manual_refresh`. Args are inside
  the command HMAC, so the flag cannot be added in transit. Tab-open wakes, the
  active-refresh loop and heartbeats never carry it, and an older agent ignores
  it. Automatic refreshes also stopped resetting the model-probe cache — that
  reset relaunched `agy models` every five minutes while the tab was open.
- **What each probe does** (all in parallel, one 30 s budget, then the normal
  10 s gather):
  - Claude Code — nothing extra; the gather's OAuth usage request is already
    forced on every refresh.
  - Codex — a private `codex app-server --listen stdio://` answers
    `account/rateLimits/read`. It fetches from
    `chatgpt.com/backend-api/wham/usage` (it fails when offline), so the reading
    is live, and no turn is spent. Codex omits the `jsonrpc` member, so the
    probe re-wraps its own response before `captureCodexRateLimitLine`.
  - Grok — GET `cli-chat-proxy.grok.com/v1/billing?format=credits` with the
    token Grok's resolver presents ([`cliagent_usage_grok_live.go`](cliagent_usage_grok_live.go)).
    Headless Grok (`grok -p`, ACP) never fetches credits, so the same read is
    also owed once by every finished run, managed or direct (see "Run-completion
    refresh"), and a
    click joins a debt's read already in flight for the account rather than
    sending a second one. The agent never renews the login itself; an expired token or
    a 401 runs `grok models` once against the real home so Grok renews, then the
    request is retried once.
  - Antigravity — `agy -p` in an empty temp dir, only to start its language
    server; the quota RPC forces a fresh fetch and the run is killed as soon as
    the reading is persisted (~1.5 s, normally before any model output). The
    server is found by the PID `agy` logs, so a run the user has open is never
    read. `agy` names its log by the SECOND it started, so `agy models` waits
    for the probe instead of sharing that log file. On a build that refuses
    the RPC (≥ 1.2.2, see the CSRF gate above) the probe stops at the first
    refusal and later clicks skip the spawn.
  - OpenCode — reads OpenCode's own store for runs the agent did not spawn
    (see "Usage ledger: two producers" below), under the reader's 2 s cap. No
    turn is spent and nothing is started.
  - Grok's token is the freshest one for the account across the real home AND
    every live isolated copy (`grokFreshestPresentedToken`). A renewal takes
    its turn for at most `grokLoginRenewGap` (2 s) when the login keeper is
    mid-renewal — never the whole probe budget, which turned "the login is
    busy" into a transport error — reports `login_busy` when it could not,
    and fans the renewed file out to every live copy (see "Grok login keeper").
- **Model lists** are re-listed in the same window with the time the slowest
  list needs; the bounded gather's 2 s discovery slot never fits `agy models`.
- **Concurrency.** Clicks share one running probe (singleflight) and a click
  within 15 s of a finished probe reuses it. Probes are not CLI sessions: they
  take no reservation or session slot and never touch a running session.
- **No window, on either console host.** Every background child goes through
  `hideWindow`, which sets BOTH `HideWindow` (SW_HIDE, honoured by conhost)
  and `CREATE_NO_WINDOW`. On a Windows 11 machine whose default terminal
  application is Windows Terminal, a new console created by a windowless
  parent is handed to Windows Terminal, which ignores SW_HIDE and opens a
  visible tab titled with the child's path — `agy models` flashed one on every
  refresh (confirmed with a `SetWinEventHook` watcher, 2026-09-15).
  `CREATE_NO_WINDOW` creates the console without a window, so nothing is
  delegated. `TestNoHandRolledHideWindow` fails any file that sets
  `HideWindow` by hand instead of calling the helper.

## Codex rows follow what Codex reports

`account/rateLimits/read` is a full snapshot, so once one has been seen
(`fullSnapshotAtMs` in the cache) the main pool renders only the windows the
account has — a weekly-only plan shows one row, not a striped 5-hour
placeholder. An account reporting no window at all keeps both placeholders
(the spent-quota shape). Each named limit (`limitName`, e.g. `codex_bengalfox`
→ "GPT-5.3-Codex-Spark") renders as its own rows labelled with the pool name
and carrying the model id, instead of being folded into the main rows where
its 0 % session window stood in for a main pool that had none. Routing still
sees those rows in Codex's shared pool (no `metric.pool` on the wire yet —
the B6 device half), exactly as the folded rows were before.

## Claude rows follow what Claude reports

Anthropic renamed its plans on 2026-10-30 (Max 20x → **Ultra**, Max 5x →
**Max**), and a verified Ultra account has **no five-hour window** — only a
weekly all-models limit and a separate weekly Fable limit. The card kept a
"5-hour session window" row anyway: the rows were a fixed layout of three, and
nothing told the cache a window was gone (a Max-era `five_hour` reading taken
with no reset never rolls over, and a claude.ai login's empty fingerprint never
prunes). That phantom 0 % row also made every consumer read the account's
capacity as unknown. The plan chip said "Max", because the credential's
`subscriptionType` is still `max` for Ultra.

- **The window set is the provider's.** The usage endpoint's `limits[]` is, in
  Claude Code's own schema, "the server's usage rows … as sent … a new meter
  needs no client release". A reply is **authoritative** when `limits` is an
  array and it is non-empty or no legacy window produced a reading
  (`claudeUsageReplyWindows`). The probe then persists the set it reports —
  every window a `limits[]` entry names, with or without a readable value, plus
  every legacy window that produced a reading — as
  `reportedWindows` / `reportedWindowsAtMs` / `reportedAccount` in
  `claude_rate_limits.json`, in the same locked merge as its readings, replaced
  only by a newer set and cleared on a fingerprint change. `limits: []` is an
  answer (no meters): a success, no backoff, no rows. `limits: null` / absent,
  `limits: []` beside readable legacy windows, a malformed entry (no kind, an
  unreadable scope) and a list longer than the schema's 64 rows are **not**
  authoritative: a partial read never removes a row. It can still ADD one: a
  reading of a window the agent never modelled carries the row it renders as
  (`buckets.<limit:…>.row`), so a new meter read beside a malformed entry
  shows (and constrains routing) with or without a set, until an
  authoritative reply that omits it hides it again.
- **Rows** (`claudeCodeMetricsFromView`). No set known — never probed, or a
  cache from an older agent — gives the old three rows, then any reading of a
  window the agent never modelled that this login took (a partial reply's new
  meter; an older agent's cache holds none). With a set:
  the session row only if `five_hour` is shown, "Weekly quota" only if a weekly
  window is, "Weekly Fable" (model `fable`) only if a Fable window is, then the
  windows the agent never modelled in the server's order. A window is shown when
  the set names it, or when a reading of it was observed **after** the set (a
  stream event or status-line render — an unverified account's temporary
  session limit shows at once). Hidden buckets are never pruned: another
  channel's cache or an import would resurrect them.
- **Identities are frozen** for the three modelled windows (kind + label + model
  is the metric identity downstream, and mixed agent versions on one account
  must keep merging). Any other entry becomes `limit:<kind>[:model:<name>|:surface:<name>]`
  with a derived row (the id slugs the scope's display name, as the label does,
  so a provider starting to fill `scope.model.id` does not move the window):
  kind from the entry's `group` (a group beginning with a
  period word is that period; with no group, the kind's own prefix; a group
  naming no period is its own kind, so the kind and the label's first word
  always agree), never `hint`; label `"<Group> <Model>"` ("Weekly Haiku 5"), `"<Group> <Surface>"`,
  `"<Group> quota"` for an unscoped `<group>_all` ("Daily quota" — read as all
  models by the Coding capacity dialog, which parses label words), or
  `"<Group> <rest of the kind>"`; never one of the three frozen labels (" limit"
  is appended); a model only for a model scope (the `--model` alias its id or
  display name names — `claude-sonnet-5-1` and "Sonnet 5.1" are both `sonnet`,
  the only spelling the device discovers and pools — else its id, else its
  first word) — a surface or unknown scope is a shared
  constraint. At most 32 rows, labels bounded to 64 runes / 256 bytes, the pool
  key to 64 bytes, kind + label + model unique: the signed receipt rejects any
  violation for the whole refresh, and no new receipt field is used. When two
  windows share an identity (two kinds of one group scoped to one model), one
  row is published at the first one's position, the way the weekly row
  combines its windows: a reading over Unknown, else the more constraining
  reading. Two equally constraining readings publish the later reset (none
  when either is unknown) and the staler observation. Over-block, never
  over-admit. A new
  window id is logged once per process (`[claude-usage] provider reported
  windows …`), ids only.
- **Second source: Claude Code's own cached reply.** `~/.claude.json`
  (`$CLAUDE_CONFIG_DIR/.claude.json` when set) carries
  `cachedUsageUtilization {fetchedAtMs, accountUuid, utilization}`, the same
  reply. When its `accountUuid` is the signed-in `oauthAccount.accountUuid`, its
  set (derived by the same code) is used too — so an agent that cannot probe
  (offline, `disable_claude_usage_probe`, an expired token) still hides the
  windows the account lacks. Window set only, never values; re-read each gather
  (the file is parsed once per stamp), never persisted. The newer of the two
  sets wins.
- **Login binding.** A claude.ai credential carries no account, so the cache
  cannot see a `/login` to another account, or the same user's switch to
  another organization (quotas belong to the organization; Claude Code treats
  either change as an account switch). The probe's set records one-way digests
  of `oauthAccount.accountUuid` and `organizationUuid`, sampled before the
  credential read (`reportedAccount` / `reportedOrg`). Each part is compared
  only when both sides know it. When the current login differs, the set is
  ignored and the no-set rows return until a probe or Claude Code's reply
  describes the new login. Each generic reading carries the same digests on its
  row (`row.account` / `row.org`), and a reading another login took is left
  out of the rows. Nothing the new login reports would ever overwrite it, and
  signing back in shows it again. These ids are display-only — never a
  fingerprint or a cache scope.
- **Freshness walks the shown rows**, so a hidden window neither triggers a
  probe nor counts as fresh evidence; an account whose probe-reported windows
  carry no readable value (or none exist) is as fresh as that probe. That last
  rule is decided on the probe's own (account-bound) set, never on Claude
  Code's newer copy of the same answer, which would otherwise re-probe a
  meter-less account after every refresh Claude Code makes.
- **Plan chip.** `plan` is `oauthAccount.planDisplayName` from the same config
  file ("Ultra"), validated with Claude Code's own rule
  (`^[\p{L}\p{N}](?:[\p{L}\p{N} .+-]{0,38}[\p{L}\p{N}+])?$`), else the
  credential's `subscriptionType` verbatim and lowercase as before; empty for a
  credential with no subscription login. No plan-name table: consumers tell a
  display name (capitals) from a legacy code (lowercase).
- **Same window, two spellings.** The endpoint stamps a reset with sub-second
  jitter (`20:59:59.539538`) where stream events carry whole seconds; resets
  within ±60 s are the same window (`claudeSameResetWindow`), so a usage-less
  heartbeat no longer wipes the weekly reading to Unknown after every run.
- **Status line.** `statusline-hook`'s own line shows a window only when the
  payload carries a reading for it — a `"five_hour": null` no longer prints
  "5h 0%".
- **Not covered here:** other computers on the account still running an older
  agent keep publishing the old rows, and the merged views (shared-constants,
  the frontend) union rows across computers until they update. On one
  computer, an older binary that reads this agent's cache (a dual-channel
  hook pinning the newer channel's cache, or a rollback) counts a Fable-named
  generic id as a "Weekly Fable" candidate; it shows that meter only when the
  newest reply carried no readable weekly Fable window (canonical first on a
  tie), and no window reported today has that shape.
- **The cache's one piece of vendor text** is a generic window's derived row
  (`reportedWindows.<limit:…>.{kind,label,model}`, and the same on its reading,
  `buckets.<limit:…>.row`): limits[] carries no label, so the row is persisted
  as it is published. Everything else stays numbers,
  timestamps, fingerprints and closed vocabulary
  (`cliagent_usage_claudecode_redaction_test.go`).

---

# CLI Agent Integration — OpenCode (`opencode`) non-interactive contract

## TL;DR

There is **ONE** OpenCode invocation contract, in
[opencode_argv.go](opencode_argv.go), and **ONE** launcher (`newOpenCodeCmd`).
Both spawn sites (direct chat in [opencode_native.go](opencode_native.go),
terminal `session_start` in [session.go](session.go)), both readiness probes
([cliagent_usage_opencode.go](cliagent_usage_opencode.go)), the version probe and
the `__cli_smoke__` provider
([cliagent_smoke_opencode.go](cliagent_smoke_opencode.go)) all go through them.

```
run --format json [--session <id>]        # forced; prompt NEVER on argv
run --format json [--session <id>] [--model <provider/model>] [--variant <level>]   # a direct-chat turn
```

## Why this exists

The Windows OpenCode maintenance smoke never returned a marker. A non-interactive
`opencode run --pure --format json <prompt>` failed **identically before and
after** a CLI update, and the outcome collapsed into one `launch_or_protocol`
bucket — so maintenance could not tell a failed launch from a rejected flag from
a reply we no longer parse. Four device-side gaps produced that one symptom:

1. **No `opencode` row in `cliSmokeProviders`.** A smoke resolved to
   `provider_unavailable` / `unknown_cli` without spawning anything, so the only
   OpenCode smoke that could run was the legacy signed `session_start` one.
2. **No legacy transport contract.** That signed request ran whatever argv the
   publisher signed, and `--pure` is rejected during OpenCode's option parsing —
   before inference, so no marker was ever echoed.
3. **Both spawn sites called `exec.Command` directly.** An npm `.cmd` / `.bat`
   shim **cannot be started by CreateProcess**, the failure Grok and Codex
   already route around via `cliSmokeShimCommand`. It reproduces identically pre-
   and post-update, which is exactly what the report described.
4. **Two argv builders** (`buildOpenCodeNativeArgs` vs
   `buildOpenCodeInteractiveArgs`) shaped the same CLI differently, so a fix in
   one path missed the other.

## Invocation contract

- **Forced, always:** `run`, `--format`, `json`.
- **`--session <id>`** is added only on the direct path, only above
  `openCodeNativeMinVersion`, and is the **one droppable token** in the ladder
  (`openCodeRunShapeResume` → `openCodeRunShapeNoSession`).
- **The START's model and effort** (`-m` / `--model`, `--variant`, from its
  signed args) are kept by the direct-chat session and appended to EVERY turn
  (`buildOpenCodeNativeTurnArgs`), the resumed turns and the replay recovery
  included; nothing else from a START reaches a turn. Before this the direct
  path ignored the START's args, and with no model OpenCode runs its own
  configured default — on a computer whose default provider has no key, every
  turn failed with `ProviderAuthError`. The agent reports
  `capabilities.nativeLaunchArgs`, so terminal-service claims a model or effort
  as applied only on a device that applies it. A value must be one bounded token
  (shared-constants `CLI_MODEL_ID_PATTERN`); anything else drops the flag.
- **A missing provider key names the provider.** OpenCode refuses a model whose
  provider has no key with ONE top-level record and exit 1:
  `{"type":"error",…,"error":{"name":"ProviderAuthError","data":{"providerID":"google","message":"…"}}}`.
  The stream still forwards it as an ordinary `opencode_native_message`, and
  `streamOpenCodeEvents` also recognises it, by shared-constants
  `openCodeAuthRefusal`'s rule ([opencode_auth_refusal.go](opencode_auth_refusal.go)):
  a line starting `{` that names the error, top-level `type` `"error"`,
  `error.name` `"ProviderAuthError"`, and a `providerID` kept only as 1–40 word
  characters, dots or dashes. When that turn exits non-zero its
  `opencode_native_error` reads `OpenCode could not use its model: no
  credentials for provider <id> on this computer.`, then a line break, then the
  record rebuilt from the provider id alone —
  `{"type":"error","error":{"name":"ProviderAuthError","data":{"providerID":"<id>"}}}`
  — as the error's LAST line, which is where the cloud's
  `openCodeAuthRefusalOnResult` reads a failed turn. Without a usable id the
  sentence says "its provider" and the record has no `data`. `data.message` is
  never copied: it can name the user's home directory or the key variable. The
  record ending a turn that completed, or quoted inside a text event, is not
  evidence. Older agents said only "OpenCode exited with code 1 and produced no
  response"; this one reports `capabilities.openCodeAuthRefusalFrame`.
- **The configured default model** the card reports is the global config's
  `model` (`readOpenCodeConfiguredModel`), read as JSONC
  ([jsonc.go](jsonc.go): comments and trailing commas outside strings removed,
  so a provider `baseURL`'s `//` survives) from `opencode.jsonc` and then
  `opencode.json` in each of `$XDG_CONFIG_HOME/opencode`, `~/.config/opencode`,
  `~/.opencode` and the home directory — OpenCode merges the `.jsonc` file over
  the `.json` one. A computer configured only through `opencode.jsonc` used to
  report no default, so a keyless provider as OpenCode's own pick was invisible.
- **The completion envelope** (`aiexpedite.turn_complete`) carries `text` —
  every text part of every step joined, which the web view and the transcript
  read — and `finalText`, the answer after the run's LAST tool call (a
  `tool_use` frame, or a `step_finish` whose reason is `tool-calls`); for a run
  with no tool call, all of it, and never empty while `text` is not. Voice reads
  `finalText`, so a multi-step turn is no longer spoken from its narration
  ("I'll check the file.Let me run the tests…"). Both are redacted. A reply that
  fits one publish only without `finalText` goes out without it (a reader then
  takes `text`, as from an older device).
- **Stripped, always:** `--format` / `-f`, `--session` / `-s`, `--continue` /
  `-c`, `--fork`, `--print-logs` and their values (`openCodeStrippedFlags`,
  unchanged), decided in ONE place — `openCodeStrippedCallerFlagAt`, the single
  answer to "which flags may a caller set?" that terminal-service's own
  `normalizeOpenCodeArgs` answers on the other end of the wire. The direct and
  session paths used to carry a hand-copied loop each, and a flag stripped on one
  path but forwarded on the other re-points a conversation at a chat the caller
  does not own. **Every other token a caller sends is forwarded as-is** — nothing
  tells us whether an unlearned option is boolean or consumes the next token, so
  dropping can eat the prompt and keeping can turn a value into prompt text.
  Concretely: the FLAG is forwarded, and an unlearned option's **separate**
  operand stays with the prompt rather than being guessed onto argv, because
  guessing wrong on a boolean option splits the prompt across argv and stdin and
  puts prompt text (including a smoke marker nonce) into a process listing — the
  exposure this transport exists to close. The unambiguous `--flag=value` form is
  forwarded intact whether or not the flag is known, which is the escape hatch
  before `openCodeForwardedValuedFlags` learns a newly shipped option.
  A forwarded flag OpenCode refuses yields `flag_rejected`, a precise diagnostic.
- **Prompt never on argv, via two transports.** A one-shot (native turn or smoke)
  stages it with `writeOpenCodePromptFile` (0600) and hands the open file to the
  child as stdin, removed on every exit path. A legacy session returns it as
  `stdinPrompt`; the session manager writes it through the live stdin pipe and
  closes after the write (`shouldCloseStdinAfterStart` → `hasPrompt`,
  `deferredStdinClose`). A **promptless** chat-direct start keeps that pipe open
  for the first `SendInput`, so the two mechanisms stay distinct and are tested
  separately. Moving the prompt off argv put OpenCode into the deferred-stdin flow
  codex already used, and membership there is **derived** from the CLI's stdin
  envelope (`isOneShotStdinPromptFormat` over `stdinPromptFormat`), never from a
  per-command test: `closeDeferredStdinLocked` is deliberately NOT gated on the
  command, because gating it on codex would hang every promptless OpenCode session
  on a pipe nothing closes — and that hang reads as a slow model, not a bug. The
  same reasoning covers the LATE write: when the first `SendInput` outlasts its
  ten-second wait and the abandoned writer later delivers, `finishLateStdinWrite`
  owns the EOF for **any** session holding a deferred stdin, with codex's usage
  accounting kept separate inside it. This deleted the old 24 KiB pre-spawn argv-ceiling refusal
  (`openCodeInteractiveMaxPromptBytes`) — dead once the prompt left argv.
- **Diagnostic invocations** (`--version`, `--help`, `models`, `auth …`) pass
  through **verbatim**. Reshaping one into a `run` would spend a turn nobody
  asked for, and `opencode --version` / `opencode models` are how the capability
  probe and the usage parser query the CLI.

## Legacy signed `session_start` smoke contract

Mirrors Grok, because that is the shape the transport already authenticates: args
sit inside the command's HMAC payload, so no new signed wire field is needed.

- `openCodeSmokeWireRequests` holds the **two frozen wire argvs**, each followed
  by exactly one trailing prompt token: `["run","--pure","--format","json"]`
  (what deployed publishers sign today) and `["run","--format","json"]` (the same
  request once `--pure` is dropped). Both are accepted for the rollout window, so
  a publisher can drop the token later without a flag day.
- **The child argv is derived from the ladder, never from the wire**, so `--pure`
  is consumed by validation and never reaches OpenCode — the same split that
  keeps Grok's empty `--tools` operand off its child's command line. No publisher
  repo is in scope here, so *refusing* today's signed request would leave the
  terminal-path smoke marker-less, just more precisely.
- `openCodeMaintenanceSmokePromptPrefix` is `"Return exactly this marker and
  nothing else: "` (Grok's wording). **The marker is grammar-agnostic on this
  transport**: `validOpenCodeMaintenanceSmokePrompt` requires only the prefix plus
  a non-empty, CR/LF-free suffix, byte-for-byte the rule
  `validGrokMaintenanceSmokePrompt` applies. The publisher's grammar is not
  visible from this repo and Grok's own transports already disagree about theirs
  (`…_SMOKE_OK_` + 8 lowercase hex on the direct probe, `…_SMOKE_MARKER_` + 6
  uppercase hex in the legacy fixture). Requiring the probe's grammar here would
  leave the real deployed request unrecognized and let `--pure` reach the ordinary
  session path.
- **Recognition is broad; validation is exact; breadth is bounded by the reserved
  token vocabulary, not by a guessed marker grammar.**
  `openCodeMaintenanceSmokeRequest` treats an argv as the reserved envelope when
  its last token is a valid marker prompt AND every other token is drawn only
  from `{run, --pure, --format, json}`. Both frozen shapes and near-miss
  mutations (reordered, duplicated, one token missing) are promoted and then
  judged by exact validation, so a mutation fails **closed** instead of quietly
  running as an ordinary session. An argv carrying anything outside that set
  (`--model x`, a different subcommand) is ordinary traffic and passes through
  untouched — a caller flag can never become a refusal.
- `sessionStartArgsForCommand` promotes a recognized envelope with the private
  control token `--aiexpedite-opencode-maintenance-smoke`; an argv that already
  carries it is left alone. `StartSession` then validates the promoted argv with
  `validateOpenCodeSmokeRequest` **before** general normalization, consumes the
  control token (`extractOpenCodeMaintenanceSmokeControl` — it can never reach a
  child), runs the ladder's argv with the prompt on the managed stdin pipe, and
  refuses a malformed promoted request with a **fixed** error that never echoes
  the offending token, spawning nothing.
- The compatibility test is driven from a captured request fixture
  ([testdata/opencode_legacy_smoke_request.json](testdata/opencode_legacy_smoke_request.json))
  rather than a marker this repo invents.

## Failure classification (`__cli_smoke__`, cliId `opencode`)

Every outcome maps to **exactly one** closed diagnostic. `launch_error`
(`cliSmokeDiagnosticLaunchError`) is new: folding a spawn failure into
`no_envelope` would be the same fused bucket under a new name. It is listed in
`cliSmokeVerdictSpentTurn`'s no-turn set.

| Observation | `errorCategory` | `diagnostic` |
| --- | --- | --- |
| Spawn failed (CreateProcess refused, shim unrenderable, prompt/cwd staging failed) | `provider_unavailable` | `launch_error` |
| `exec.ErrWaitDelay` — the child RAN, a tool grandchild held the pipe | *classified from the captured output* | *(never `launch_error`)* |
| Binary absent or `--version` unanswerable | `provider_unavailable` | `binary_missing` |
| Conclusive "no usable provider" from the readiness probe | `not_authenticated` | `not_logged_in` |
| Non-zero exit, no terminal frame, stderr or a non-JSON stdout line shows an option-parsing rejection | `protocol` | `flag_rejected` |
| …and the rejection's ERROR REGION names `--format` | `protocol` | `framing_rejected` |
| The child ran and exited (any code), **zero** JSON frames arrived, nothing malformed or truncated, and no recognizable rejection | `protocol` | `no_output` |
| Non-zero exit, frames arrived but none was terminal, no recognizable rejection | `protocol` | `no_envelope` |
| Clean exit, frames arrived but none was terminal | `protocol` | `no_envelope` |
| Malformed/truncated JSON, a frame past `openCodeNativeMaxFrameBytes`, stdout past the 1 MiB retention cap | `protocol` | `no_envelope` |
| Error event mentioning auth | `not_authenticated` | `auth_error` |
| Error event mentioning limit / quota / overloaded / unavailable / api error | `provider_unavailable` | `provider_error` |
| Terminal frame whose accumulated assistant text is not the marker | `parse_failed` | `marker_mismatch` |
| Per-attempt deadline, or the delivery context cancelled | `provider_timeout` | `timeout` |
| Marker RNG failure | `internal_error` | `internal` |

- **`exec.ErrWaitDelay` means "the child ran", not "we could not start it".** The
  process exited — often 0, having said everything it had to say — and a lingering
  OpenCode tool GRANDCHILD held the captured pipe past `WaitDelay`, so os/exec
  stopped waiting on the copy. It is the one non-`*exec.ExitError` that must NOT
  reach the `launch_error` gate: doing so reports a healthy install as
  `provider_unavailable`, discards stdout that may hold the marker, and (because
  `launch_error` is never cached) re-spends a turn on every smoke — re-fusing the
  buckets this probe exists to separate. It also does not make a missing terminal
  frame read as a pre-inference rejection, since no non-zero exit reported one.
- `framing_rejected` is **never inferred from silence** — only a positive
  rejection names it, and only in the **error region** of stderr
  (`openCodeStderrErrorRegion`, the text before any `usage:` block). OpenCode
  prints a usage block after an option error and that block documents
  `--format <FORMAT> … [possible values: text, json]`, so searching the whole of
  stderr for `--format` — or worse, a bare `json` — reports every rejected
  *caller* flag as a broken framing contract, inverting the precise diagnostic
  this probe exists to provide.
- **Partial text is never matched against the marker.** The truncation signal is
  that the capture buffer FILLED (`len(stdout) >= cliSmokeMaxStdout`):
  `boundedBuffer` stops writing exactly AT its limit, so a filled buffer means
  the child had more to say than we kept. Summing scanned LINE lengths cannot
  work — newlines are dropped, putting that sum strictly below the byte total for
  any multi-line reply — and a truncated capture whose retained bytes end in an
  intact marker echo plus a completion event would otherwise be published as
  `markerMatched: true`. Overflow is recorded as a byte count in the local log
  line and the run reports `no_envelope`.
- **A shared-reader decode failure is not a malformed frame.** `openCodeEvent`
  (the reader the resident chat path uses) types `message` as an object, while
  OpenCode spells it as a plain string in some releases; only the deliberately
  permissive `openCodeSmokeFrame` decode failing means the line is genuinely
  broken JSON. Treating the shared reader's refusal as a broken contract reported
  a healthy turn — one whose completion event carried a string `message` — as
  `no_envelope`.
- **`no_output` is split from `no_envelope`** because the two point at
  different faults. Not one readable frame (empty stdout, or only banner / updater
  prose) is a transport or prompt-delivery fault; frames with no terminal frame is
  an event-contract (or terminal-control noise) fault. A named option rejection
  still wins over both, and a timeout still wins over everything. The device log
  line carries `frames=<n> escLines=<n> terminal=<bool> exit=<code>` beside the
  byte counts — `escLines` counts lines whose first byte is ESC or a UTF-8 BOM,
  which hide a frame from the `{` check — all numbers, via
  `openCodeSmokeCounts`, a struct that cannot hold text.
- **The probe never retries** (nothing droppable in its argv). The direct path
  retries once for a rejected `--session` via the **existing replay recovery**
  (`openCodeRejectedSessionFlag`, which reads **both** streams because `opencode`
  reports a bad `--session` as a plain line on stdout rather than as a JSON event
  — the same reason `looksLikeMissingOpenCodeSession` does — then clear
  `NativeSessionID`, rebuild with
  `buildOpenCodeReplayPrompt`, run the no-session rung), not a bare retry — a bare
  retry would silently start a fresh conversation, the trap
  `looksLikeMissingOpenCodeSession` was written to avoid.
- `binary_missing`, `not_logged_in`, `auth_error`, `launch_error` and `internal`
  are **not cached**. A shape is remembered only while the binary stamp is
  unchanged (`bindCLISmokeShape`).
- Cost: OpenCode has **no quota of its own** (`cliagent_usage_opencode.go` reports
  models, not limits), so the turn is spent against whichever provider sits behind
  it. The shared 15-minute cooldown + singleflight bound that to one turn per
  binary per window, and the free `opencode models` readiness pre-check
  short-circuits an unusable install before anything is spent. That pre-check runs
  in the **same** fresh cwd the turn does (`openCodeSmokeLoggedInDir`, and
  `newOpenCodeSmokeRunDir` for the cooldown replay), because OpenCode resolves a
  project `opencode.json` upward from cwd: answered elsewhere, it could pass on a
  provider the isolated turn cannot see, or report a premature `not_logged_in`
  from a project override. The probe runs in a
  **fresh empty cwd** so a repository's `opencode.json` cannot decide what it
  measures, and that directory is swept on the way in
  (`pruneOpenCodeSmokeScratchOnce`: once per process, in the BACKGROUND so a slow
  or AV-scanned filesystem cannot spend a deadline-bounded health check's budget
  on housekeeping — the same shape as `pruneGrokSessionStoreOnce`) because an
  agent killed mid-smoke would otherwise leave one entry behind forever and
  nothing else prunes the scratch tree. The sweep is bounded (64 entries), floored
  at 6h so a live run is never reclaimed under itself, name-scoped, silent, and
  **skips any reparse point**: `IsDir()` comes from the directory entry's own
  lstat, so a symlink or Windows junction named like a run directory is left
  strictly alone rather than descended into — this repo has lost entire sibling
  checkouts to a recursive delete that followed a junction.
- `probeOpenCodeNativeCapability`'s positive cache is keyed by **(path, mtime,
  size)** instead of a bare 5-minute TTL, so a binary replaced mid-window cannot
  keep the previous build's resume capability and be handed an unsupported
  `--session`. `openCodeProbeVersion` is the **only** OpenCode version probe and
  shares that key — a plain spawn of `opencode.cmd` would cache its own `""`
  under it and every later shim-aware probe would read the negative back. A
  FAILED reading is reused for at most `openCodeVersionNegativeTTL` (30s, the same
  window `probeOpenCodeNativeCapability` gives its own negative) and then dropped
  from the shared cache: that key describes the bytes on disk, and a failure a
  momentary launch fault produced is not a fact about them — pinning it would
  leave every later native start reading `""` until the agent restarts, while
  re-probing on every call would re-spawn a doomed child for a binary that is
  simply dead.

## Maintenance pins and the shim's content identity

The Windows nightly smoke exited before the marker envelope, before and after an
update. Stage one of the fix ships the evidence and two update-safety changes;
the transport change the evidence selects ships separately.

- **Maintenance pins.** `openCodeLaunch.Maintenance` makes `newOpenCodeCmd` set
  `OPENCODE_DISABLE_AUTOUPDATE=true` and `OPENCODE_DISABLE_TERMINAL_TITLE=true`
  (`openCodeMaintenanceEnvPins`) BEFORE the shim route builds its env, so they
  reach the Node grandchild behind cmd.exe; an inherited value is replaced, never
  duplicated, and a nil `Env` starts from `os.Environ()`. Only the
  `__cli_smoke__` probe and the legacy `session_start` smoke set the flag — a
  pre-update smoke must not BE the update, and a title escape on stdout is noise
  in the frame stream. Ordinary chat turns and sessions keep the user's update
  behaviour.
- **Shim content identity.** `npm install -g` replaces the package behind
  `opencode.cmd` and leaves the shim byte-identical, so every (path, mtime, size)
  cache survived the upgrade. `openCodeBinaryIdentity`
  ([opencode_binary_identity.go](opencode_binary_identity.go)) is a SHA-256 over
  the shim, `node_modules/opencode-ai/package.json` and each `opencode-windows-*`
  platform package manifest nested under it or beside it — at most 8 files of at
  most 64 KiB, only paths inside the shim's tree and only regular files, a
  missing file hashed as a fixed
  token; a native binary returns `""` (its stat key already changes). It is the
  opencode row's `cliSmokeProvider.identity` hook, folded into the cooldown and
  singleflight stamp (`cliSmokeProviderStamp`) and the shape binding
  (`bindCLISmokeShapeWithIdentity`), and `openCodeProbeVersion` drops a cached
  `--version` reading whose shim identity changed.
- **The live gate.** [cliagent_smoke_opencode_live_windows_test.go](cliagent_smoke_opencode_live_windows_test.go)
  runs only with `AIX_OPENCODE_LIVE=1` and `AIX_OPENCODE_LIVE_BIN=<affected build>`
  (never in CI; it spends turns). It drives the real `runOpenCodeSmoke` through
  the default os/exec pipe, a 1 MiB `CreatePipe` and a file sink, then a 64-byte
  stdin control, the same stdin through the compiled stub on the same route, and
  a `run --file` acceptance check. It logs closed values only — counts, the
  diagnostic, allowlisted event-type counts, and an 8-hex SHA-256 prefix for an
  unknown type — and names the branch the outcome table selects (A1 large pipe,
  A2 capture file, B `--file`, B2 loopback `serve`, C1/C2 framing, D blocked).
  A local run that does not reproduce the field failure does not close the
  feature: it closes only when a nightly Windows smoke reports
  `markerMatched: true` both before and after an OpenCode update.

## Windows shim argument encoding

- The script body contains **no argv text**. It is
  `"%AIEXPEDITE_OPENCODE_SHIM_PATH%"` followed by one quoted
  `%AIX_OPENCODE_ARG_n%` reference **per token of the already-built argv — flag
  names included**, each value set in the child environment by
  `openCodeShimCommand`. The renderer never inspects or matches a token, so it
  imposes no argv vocabulary of its own: `run --format json`, `--session <id>`,
  `--model <m>`, an unknown forwarded flag and its value, `models` and the
  two-token `auth list` all render the same way. **A shim install runs the same
  argv a native install does.** (Grok's and Codex's renderers allowlist known
  flag names instead, which is why reusing either would refuse every OpenCode
  launch and fall back to the plain spawn a `.cmd` shim cannot survive.)
- **ONE character policy**, shared by this prose and the tests: `openCodeShimScript`
  returns `ok=false` (→ `launch_error`) when a token contains a **double quote**,
  **`%`**, **CR**, **LF** or another **control character**, when a token is
  **empty**, or when the token count exceeds `openCodeShimMaxArgs`. Those are what
  break the quoting or get re-read by cmd's single expansion pass. **Spaces and
  `&` / `^` / `(` / `)` / `|` / `;` and even the redirection operators `<` / `>`
  are supported** — the reference is rendered inside double quotes and delayed
  expansion is off (`/v:off`), so cmd.exe never re-parses the substituted text as
  redirection, a pipe or a separator — and are asserted as successful
  round-trips, not refusals, **through a real cmd.exe** rather than through the
  renderer alone (`TestOpenCodeShimCommand_MetacharacterTokensSurviveCmdExe`,
  which also asserts no token was swallowed into a stray file). What breaks that
  quoting is precisely what is refused: a double quote closes it, and a `%` is
  re-read by the single expansion pass. The cost: a value containing a literal `%` or a double quote cannot
  run on a Windows shim install.
- The shim is invoked **directly**, with no leading `call`: `call` performs a
  second percent-expansion pass over the already-expanded line and would mangle a
  path holding a paired percent sequence (`C:\Users\dev\%DEV%\opencode.cmd`).
- **On Windows a refusal is terminal.** Falling back to a direct `.cmd` spawn
  would fail in CreateProcess anyway, so failing closed is the honest answer.
- `Stdin` is set by the caller on the returned `*exec.Cmd`; cmd.exe passes it to
  the shim's child, so the prompt transport is identical on both routes.
- Off Windows, `openCodeShimCommand` returns `(nil, false)` and callers spawn the
  native binary directly.

## Usage ledger: two producers

OpenCode has no quota of its own; the card publishes today's spend from
`opencode_usage.json` (`GetConfigDir()`, mode 0600, `schemaVersion: 1`). Two
producers fill it:

- **Stream capture** ([cliagent_usage_opencode_capture.go](cliagent_usage_opencode_capture.go),
  [cliagent_usage_opencode_freshness.go](cliagent_usage_opencode_freshness.go)) —
  every `--format json` turn the agent spawns (the `__cli_smoke__` probe, the
  resident chat, terminal `session_start`). Each `step_finish` frame is keyed by
  its part id; a turn that streamed no usage owes a bounded `opencode export`,
  keyed by message id.
- **The direct-run reader** ([cliagent_usage_opencode_direct.go](cliagent_usage_opencode_direct.go)) —
  every other run: the user's shell or IDE, and the OpenCode TUI in a
  terminal-managed PTY. It reads the assistant messages OpenCode persists in
  its own store, read-only, keyed `sha256(session, "message:"+id)` — the export's
  key. `opencode session list` is not used: it only lists the project of the
  folder it runs in.

**Layouts.** `openCodeStoreLayout()` (next to `openCodeStorageDir()` in
[opencode_native.go](opencode_native.go), which honours `$OPENCODE_DATA` and
`$XDG_DATA_HOME` and defaults to `~/.local/share/opencode`, `%USERPROFILE%\.local\share\opencode`
on Windows) picks an adapter: `opencode.db` → SQLite
([…_direct_sqlite.go](cliagent_usage_opencode_direct_sqlite.go), pure-Go
`modernc.org/sqlite`, `mode=ro` + `query_only`, busy timeout, schema checked
with `pragma_table_info`); otherwise `storage/message/` → JSON files
([…_direct_json.go](cliagent_usage_opencode_direct_json.go), opened and closed
one record at a time). Anything else — or a schema or record shape the adapter
does not know — **fails closed**: nothing merged, coverage not renewed.

**Ownership windows (dedup).** A stream step and a stored message can never
share a key, so each managed run records `{runId, sha256(session), fromMs, toMs}`
in `ownedRuns` and the reader skips every message of that session created
inside it.

| Event | Window |
|---|---|
| Session id first written (`persistSessionID`, owed write, commit, resume id) | opened at the run floor |
| Terminal-event settle (`settleOpenCodeUsageRunOnStream`) | stays open — a late step can still commit |
| Closing settle (native, smoke, session exit), `finishOpenCodeUsageRun`, disarm, retire | closed at now |
| Next process's `adoptOwedOpenCodeUsage` | windows a dead process left open close at its start |

A managed run that has not named its session yet **holds** the reader: no
message created after its floor is counted and the cursor does not pass it.
The hold comes from armed debts with no session id and from this process's
in-memory armed runs (so a refused debt write still holds); one older than the
6 h debt age-out is ignored. Closed windows that ended before local midnight are
pruned; at most 32 are kept, oldest closed first, never an open one.

**Bounds.** One scan reads records last written since
`max(local midnight, cursor − 10 min)`: at most 256 sessions, 8,192 records,
1 MiB per record, 750 ms (2 s on a click). A capped scan saves its cursor at
the first record it did not read; a message with no `completed` time is not
counted and holds the cursor. `seenSteps` holds 8,192 keys. Above the caps the
card under-counts, never over-counts.

**Triggers.** One scan at startup (after `recoverOpenCodeUsageGeneration`);
the propagator's 10 s fallback poll (`cliUsageClaudeFallbackPoll`), only while
OpenCode is detected, the agent is online and not draining or shutting down,
and the store's change marker moved (SQLite: size + mtime of `opencode.db` and
`-wal`; JSON: newest mtime of the session directories under `storage/message`)
or the last scan left work; and a Refresh click. All three share one single
flight. `ParseContext` never scans. A committed change advances the generation
and the propagator sends at most one bounded hint; terminal-service already
accepts `provider: "opencode"`.

**Card label.** `directCoverage.lastOkLocalDate == today` → "Tokens today"
(and `dataSource: "opencode store"`); otherwise "Tokens today (agent runs)".
"Cost today" appears only above zero.

**Card freshness.** The rows' `observedAt` is the newest step's end time, or —
later — when the store was last **confirmed**: the start of a scan that read it
whole (`direct_scanned` / `direct_unchanged` with no work left: no cap, hold,
incomplete message, revisit or settle window), or of a poll that found its
marker unchanged after one (`openCodeDirectConfirmedAt`). A truncated scan, a
failed read, a busy ledger and an unknown layout confirm nothing, and neither do
the polls after them. The confirmation counts only while today is covered, no
debt is armed or owed and no run of this process holds the reader
(`openCodeUsageDay.Settled`), and pending spend was adopted; one from before
local midnight or from the future is ignored. It lives in memory only and is
never written into a bucket's `observedAtMs`, which seeds the cursor-less scan
floor and bucket eviction; a poll that only confirms writes, advances and hints
nothing. So an idle computer's "Tokens today" no longer reads Stale an hour
after its last run, while a live debt, a held run or a backlog still lets it
age. Two computers whose OpenCode providers match share one card account (the
account is the joined provider list), so the one that refreshed last now wins
the merge rather than the one that ran last. "Tokens today (agent runs)" keeps
the step time.

**Surviving updates.** The cursor, coverage and windows are additive
`omitempty` fields under `schemaVersion: 1` — a bump would make an older build
read the whole ledger as empty. An older build that rewrites the ledger drops
them; the reader then starts at today's newest bucket observation instead of
local midnight (under-count over double count).

**Redaction.** Adapters decode only ids, role, timestamps, `tokens` and
`cost` into narrow structs; the SQLite adapter reduces JSON inside SQLite, so
message text and tool output never reach the agent. The ledger gains counts,
hashed keys and hashed session ids; logs are fixed labels (`direct_scanned`,
`direct_unchanged`, `direct_truncated`, `direct_layout_unknown`,
`direct_read_failed`, `direct_lock_busy`). A scan that finds nothing new skips
the ledger rewrite while its cursor is still inside the 10-minute overlap. The
ledger is read with its own 1 MiB bound (a full ledger is about 220 KB): a file
past the bound reads as empty. The reader never writes, locks, migrates or vacuums
OpenCode's store and never reads `auth.json`.

## Redaction

- The published `cliSmokeResult` carries `markerMatched`, a shape id and counts.
  It never carries child stdout, stderr, the prompt, the marker nonce, argv, the
  resolved path, credentials or config.
- `openCodeSmokeFailureLogLine(shapeID, category, diagnostic, stderrBytes,
  stdoutBytes int)` takes **lengths only** — a function that cannot receive vendor
  text cannot leak it, however a future caller wires it up.
- Fixed refusal errors never echo the offending token, and the approval dialog
  stopped rendering prompt text because the gated argv no longer carries it
  (`gateSessionEntryCommand` strips the control token first, then shapes).

## Coverage gap

CI has no real `opencode` binary. Classification is unit-tested through the exec
seam, and the Windows execution regression is covered by a functional test
([cliagent_smoke_opencode_exec_windows_test.go](cliagent_smoke_opencode_exec_windows_test.go),
`//go:build windows`) against a temporary fake `.cmd` shim that forwards to the
compiled stub — proof that cmd.exe starts a shim, that stdin reaches its child and
that the marker classifies, without a vendor binary. **The first proof against the
real CLI is still the post-update smoke on a Windows device.**

# CLI Agent Integration — Meta Muse Code (`muse`) usage

Muse Code keeps the account's quota in memory only: Meta reports the allowance
with each model response and nothing is written to disk, so a `muse` the user
runs in their own shell is never read. The card's two rows (the 5-hour session
window and the weekly quota) come from one per-account cache,
`musecode_usage_live.json` (`GetConfigDir()`, mode 0600, `schemaVersion: 2`),
filled by two readers:

- **Every run the agent drives** ([cliagent_usage_musecode_run.go](cliagent_usage_musecode_run.go)) —
  Muse Code 1.4.14 prints a `run.usage` record with an `allowance` on every
  `muse exec --json` run, a refused (429) one included. It is read line by line
  on both launch paths (the Chat manager and a `session_start` run), under the
  account the run was launched with, and saved only when it is newer than the
  cached reading and that account is still signed in.
- **A Refresh click** ([cliagent_usage_musecode_live.go](cliagent_usage_musecode_live.go)) —
  a private `muse serve` answers `usage/read`, spending one trivial turn when
  its host has not talked to Meta yet. At most once per five minutes per
  account: a click inside that window, a run's reading included, keeps the
  cached reading.

## Propagation to terminal-service

`museCode` is a usage-hint provider (`cliagent_usage_propagate.go`, mirrored by
terminal-service's `CLI_USAGE_HINT_PROVIDERS`), so a run's reading reaches the
card when it lands instead of at the next wake:

- The cache gains an additive file-level `generation {epoch, counter}` (schema
  stays 2; an older build ignores it). Every write that commits a reading
  advances it on this process's epoch and, once the cache lock is released,
  sends one `POST /device/:id/cli-usage/observed` hint. A reading kept out (not
  newer, or read after a mid-run login switch) and a write that did not commit
  advance nothing and send nothing. There is one generation for the file, not
  one per account: a reading is only ever written for the account signed in at
  that moment.
- The counter counts up from the higher of the file's counter (on this epoch)
  and the last one this process committed, which is held in memory. A file
  that reads as empty (missing, unreadable, rewritten by another process) never
  makes it reissue a generation terminal-service already applied: a hint for
  that one would be skipped as already applied.
- `museCodeUsageParser.ParseContext` publishes `usageGeneration` with the
  signed-in account's reading once a write on this process's epoch has
  committed (`museCodeGenerationRotated`), and reserves it for the signed
  refresh receipt (`observeCLIUsageGeneration`). Hints wait for that rotation.
  The parser reads only local files, so it declares `SerialProbeCount() == 0`
  and the gather holds nothing back for it.
- Startup recovery (`recoverMuseCodeUsageGeneration`) moves a cache whose
  reading for the signed-in account still renders a number onto this epoch in
  one write and hints it once, so a run that finished just before an update
  hand-off still reaches the card. It is asked once: a refused write leaves the
  reading to the next refresh.
- A hint never spends a Muse turn: the refresh it asks for is a plain gather,
  and only a Refresh click carries the live-probe argument. An older
  terminal-service answers a Muse hint `202 {accepted: false}` and does
  nothing.
- Unlike Grok's, the cache has no cross-process lock. Epochs differ per
  process, so two agent processes writing it can drop a reading but never
  suppress a hint.

Pinned by [cliagent_usage_musecode_generation_test.go](cliagent_usage_musecode_generation_test.go)
(the commit's hint and every reading that sends none, the counter floor, what
the parser publishes and reserves, the rotation gate, the receipt
confirmation, startup recovery) and
[cliagent_usage_musecode_run_test.go](cliagent_usage_musecode_run_test.go)
(the run record, account pinning, newer-wins).

## Coding agent permission modes

Plan: `local/documents/features/terminal/CODING_AGENT_PERMISSION_MODES.md`.
Code: [permission_modes.go](permission_modes.go).

Every coding agent START may carry a SIGNED `permissionMode` (`ask` |
`autoEdits` | `fullAuto`, already resolved per agent by terminal-service). It
sits in the HMAC canonical after `instructionId` and before `readOnly`, and
terminal-service sends it only to a computer reporting
`capabilities.permissionModes`. Absent, every launch is exactly what it was.

**Trust.** The level applies as signed only when the person turned on the tray
item "Allow AI Expedite to set permission modes" (`allow_remote_permission_modes`
in `config.json`, default off) on a computer that verifies signatures.
Otherwise the level is `min(signed, built-in)`, where built-in is what this app
did before: Claude full auto (ask on a launch naming the stdio prompt tool),
Grok ask unless `enable_grok_always_approve`, Codex legacy exec full auto,
the one-shot Antigravity / OpenCode / Muse Code drivers full auto, their ACP /
MSP drivers ask. Codex's app-server has no built-in level of ours, so without
the local OK only `ask` applies there. A lowering always applies.

`capabilities.permissionModes = { version: 1, remoteAllowed, builtIn }` reports
the setting and the built-in level per agent on its CHAT path (the ACP / MSP
driver when this computer can run it). Codex is omitted. The tray toggle
re-sends it at once.

| Agent | `ask` | `autoEdits` | `fullAuto` |
|---|---|---|---|
| Claude Code | no skip flag, `--permission-mode default` (overrides a settings-file `defaultMode`); needs `--permission-prompt-tool stdio` | `--permission-mode acceptEdits` + the prompt tool | `--dangerously-skip-permissions`, except a start naming the prompt tool, which keeps asking |
| Codex (app-server and exec) | `-c approval_policy="on-request" -c sandbox_mode="workspace-write"` | `-c approval_policy="never" -c sandbox_mode="workspace-write"` | app-server: `never` + `danger-full-access`; exec: `--dangerously-bypass-approvals-and-sandbox` |
| Grok Build | no `--always-approve` | (steps down to ask) | `--always-approve` |
| Antigravity | ACP default mode; one-shot refused | fence admits only `session/set_mode` / `mode` = `accept-edits`; one-shot refused | ACP: `agy acp --dangerously-skip-permissions` (added by the device only, no mode switch admitted; agy's `auto` mode still asks before irreversible actions); one-shot `--dangerously-skip-permissions` |
| OpenCode | ACP ask rules; one-shot refused | `edit: allow` before the person's rules, every other ask rule after; one-shot refused | an `allow` per action before the person's rules, no ask rule; one-shot as today |
| Muse Code | MSP `promptUnmatched`; one-shot refused | (steps down to ask) | fence admits `allowAll`; one-shot `--disable-approval` (sandbox on, never `--yolo`) |

A level that asks on a launch with no approval channel (Claude without the
stdio prompt tool, every one-shot driver) is refused with
`CODING_AGENT_PERMISSION_NO_APPROVAL_CHANNEL`, never run unasked. Caller
flags that set the posture (`--dangerously-skip-permissions`,
`--permission-mode`, Codex's `-c approval_policy|sandbox_mode`, the bypass and
sandbox flags) are dropped whenever a level is present: only the signed level
raises. A read-only start ignores the level (its fixed shape is stricter).

Claude's chat auto-allow (this device answering a chat turn's tool prompts
itself, `claude_native_approval.go`) is capped by the signed level for the
whole session: at `ask` or `autoEdits` no turn's `autoAllow` makes the device
answer a prompt, so every prompt that reaches it goes to a person. A signed
`fullAuto`, or no level, keeps today's chat auto-allow (it is what the app
already does with no level, so it needs no local OK).

## The model a session ran (session rows)

Session rows in the web app and on the phone show the model and effort a
session ran with. A resident protocol driver names its model in a frame
terminal-service already reads (Claude Code's init frame, the ACP setup
answer, MSP's `session/start` answer). Two cases need this app to say it,
both display only, additive on the wire, and reported only where the agent's
own record names the value.

**One-shot turns.** A one-shot turn's stdout names no model
(`opencode run --format json` events carry `type`, `sessionID` and a `part`
with no model, checked against OpenCode 2.4's stored parts; the `agy`
stream-json `init` frames and the `muse exec --json` records captured in this
repo's tests carry none either, though neither was re-checked against a live
run for this change). For OpenCode the turn's
completion frame (`opencode_native_message`, the one that carries
`launchEffort`) also carries:

| Field | Value |
|---|---|
| `observedModel` | `<providerID>/<model id>` from OpenCode's own record of the session the turn ran in (`openCodeObservedModel`) |
| `observedEffort` | that record's variant, unless it is `default` |

Antigravity and Muse Code one-shot turns report neither: Antigravity keeps a
conversation's steps as protobuf, which is never read, and Muse Code keeps no
store this app reads.

**Sessions found on the computer** (`__cli_sessions_discover__` rows). Each
row may carry `model` and `effort`:

| Agent | `model` | `effort` |
|---|---|---|
| Claude Code | the latest assistant record's `message.model` in the transcript's head or tail (`"<synthetic>"` is none) | not recorded |
| Codex | the newest `turn_context` in the rollout's last 64 KB, else the first turn's from the head | that record's `effort`, else `collaboration_mode.settings.reasoning_effort` |
| Grok Build | `summary.json` `current_model_id` | `summary.json` `reasoning_effort` |
| OpenCode | the session row's `model` (`providerID/id`), else its newest assistant message's model, taken out by SQLite's `json_extract` | the row's `variant`, unless `default` |
| Muse Code | the listed session's `modelId`, when `session/list` carries one (not verified on a real install) | not listed |
| Antigravity | none (protobuf) | none |

A value is reported only when it is one model-id token of at most 200
characters (`cliSessionModelValue`, the shape of shared-constants
`CLI_MODEL_ID_PATTERN`) or one lower-case word of at most 16 letters
(`cliSessionEffortValue`); anything else is left out, never cut to fit. No
message text is decoded for it, and nothing about it is logged.

---

# Moving a CLI to an exact version (`__cli_update__`)

terminal-service sends `__cli_update__` with `[cliAgentId, version]` at night,
to versions already approved. Code: [cliagent_update.go](cliagent_update.go)
(the flow), [cliagent_update_methods.go](cliagent_update_methods.go) (how a CLI
is installed, and the commands), [cliagent_update_exec.go](cliagent_update_exec.go)
(running them), [cliagent_update_capability.go](cliagent_update_capability.go)
(`capabilities.cliUpdate`). The words on the wire are shared-constants
`parallelRuns/cliVersions.js`.

It runs only signed, only inside its signed `deliveryExpiresAt` window (60
seconds without one), one at a time, and never while this app is draining for
its own update or runs a session of that CLI.

| Method | CLIs | Command | Way back |
| --- | --- | --- | --- |
| `native` | Claude Code | `claude install <v>` | `claude install --force <old>`; without `--force` it reports success and keeps the newer version |
| `native` | Grok Build | `grok update --version <v>` | the same, with the old version. Both turn `auto_update` off in `~/.grok/config.toml`; the app puts that line back |
| `native` | OpenCode (not Windows) | `opencode upgrade <v> --method curl` | a copy of the old file, saved before the update |
| `npm` | Claude Code, Codex, OpenCode (`@opencode/cli` or `opencode-ai`, whichever is installed), Grok Build | `npm install -g --prefix <prefix> <pkg>@<v>` with the npm that owns the prefix | the same, with the old version |
| `brew` | Claude Code, Codex (casks), OpenCode (formula), from Homebrew's own taps | `brew upgrade` of that one package, only when `brew info` says its current version is the one asked for | none: `failed` / `rollback_unavailable` |
| `winget` | all four | `winget upgrade --id <id> --exact --version <v>` | `winget install … --version <old> --force` |

Refused as `unsupported_install`: Codex from its vendor's standalone installer
(`codex update` takes no version), pnpm / bun / yarn / volta installs, a copy
managed by the vendor's desktop app, a root-owned npm prefix, and any layout
the rules do not name. Antigravity and Muse Code document no command for an
exact version.

After the install the CLI must report the exact version, then complete the
`__cli_smoke__` turn. A smoke that fails for the login, the provider or this
app keeps the new version; one that shows a broken CLI puts the old one back.
