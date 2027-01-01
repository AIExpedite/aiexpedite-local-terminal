package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/getlantern/systray"
)

// shutdownConfig holds the config reference for use in onTrayExit.
// Set once in main() after config is loaded.
var shutdownConfig *Config

func main() {
	updateApplied := false
	// Claude Code status-line hook: invoked as `<binary> statusline-hook` with the
	// session JSON (incl. rate_limits) on stdin. Must be the FIRST thing main()
	// does — it runs on every Claude render, so it has to be fast and must never
	// touch the tray / console / Pub/Sub.
	if len(os.Args) > 1 && os.Args[1] == statusLineHookArg {
		runStatusLineHook()
		return
	}
	// Claude Code SessionEnd hook: `<binary> claude-run-end-hook`, once per
	// ended Claude session on this machine. Same rules as the status line:
	// first, fast, silent, and nothing but one bounded cache write.
	if len(os.Args) > 1 && os.Args[1] == claudeRunEndHookArg {
		runClaudeRunEndHook()
		return
	}

	// Web pull: `<binary> pull <grantId> <name>` prints one object of a grant
	// made for this computer to stdout (web_pull.go). A coding agent runs it
	// through the `aiexpedite` launcher. Before the log tee, so stdout carries
	// the object and nothing else; it never touches the tray or Pub/Sub.
	if len(os.Args) > 1 && os.Args[1] == webPullArg {
		os.Exit(runWebPullCommand(os.Args[2:], os.Stdout, os.Stderr, defaultWebPullDeps()))
	}

	// Workspace memory: `<binary> memory <grantId> "<question>"` prints what the
	// workspace remembers (memory_question.go). Before the log tee, like the
	// pull: neither the question nor the answer belongs in agent.log.
	if len(os.Args) > 1 && os.Args[1] == memoryQuestionArg {
		stdout, stderr := promptOutput()
		os.Exit(runMemoryQuestionCommand(os.Args[2:], stdout, stderr, defaultWebPullDeps()))
	}

	// Cross-session messaging: `<binary> sessions list|read|send` asks the
	// running app, over its local endpoint (session_endpoint.go), for the
	// person's other coding-agent sessions (agent_messaging.go). Unlike the
	// pull and the memory it reads no device secret: the app signs. Before the
	// log tee for the same reason: neither a message nor an answer belongs in
	// agent.log.
	if len(os.Args) > 1 && os.Args[1] == agentMessagingArg {
		stdout, stderr := promptOutput()
		os.Exit(runAgentMessagingCommand(os.Args[2:], os.Stdin, stdout, stderr, defaultAgentMessagingClient()))
	}

	// The files a person sent to this session: `<binary> attachments list |
	// preview <id> | get <id>` asks the running app over the same endpoint
	// (session_attachments.go). The answer is JSON text, never a file's bytes;
	// on Windows it is printed in ASCII alone, so Windows PowerShell 5.1
	// cannot damage it. Before the log tee: a file's name and text do not
	// belong in agent.log.
	if len(os.Args) > 1 && os.Args[1] == sessionAttachmentsArg {
		stdout, stderr := promptOutput()
		os.Exit(runSessionAttachmentsCommand(os.Args[2:], stdout, stderr,
			defaultSessionAttachmentsClient(), runtime.GOOS == "windows"))
	}

	// The same operations as an MCP server on stdio, for Codex: `<binary> mcp`
	// with the features the session was started for (agent_messaging_mcp.go).
	// Stdout carries the protocol and nothing else.
	if len(os.Args) > 1 && os.Args[1] == agentMessagingMCPArg {
		os.Exit(runSessionMCPCommand(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}

	// Print version and exit. Used by CI smoke tests (and humans) to verify
	// the binary loads and the build embedded the expected version string.
	if len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "-v") {
		fmt.Printf("aiexpedite-terminal %s %s/%s (channel=%s, env=%s)\n",
			Version, runtime.GOOS, runtime.GOARCH, ReleaseChannel, EnvName)
		return
	}

	// Handle --uninstall command line argument (Windows + macOS)
	if (runtime.GOOS == "windows" || runtime.GOOS == "darwin") && len(os.Args) > 1 {
		if os.Args[1] == "--uninstall" {
			handleUninstall()
			return
		}
	}
	// NOTE: the Windows --elevated-copy UAC helper was removed with the move to
	// a per-user install (%LOCALAPPDATA%) — routine updates no longer need
	// elevation, and keeping the helper would let a regression silently
	// re-introduce a UAC prompt on the automatic path.

	// Mirror stdout/stderr to a size-bounded rotating log file so the agent's
	// diagnostics (codex app-server teardown reasons, stale cleanup, etc.)
	// survive after the fact — the agent runs as a tray app with no persisted
	// console. Placed AFTER the fast early-return arg handlers above
	// (statusline-hook / --version / --uninstall) so those keep a clean,
	// untouched stdout. Fail-open + disk-bounded (see logtee.go).
	defer setupLogTee()()

	// Handle --update-from=<original_path> argument (self-replacement after update)
	// When the app is launched from a temp path after an auto-update, this flag
	// tells it to copy itself over the original exe and re-launch from there.
	for _, arg := range os.Args[1:] {
		if arg == updateAppliedArg {
			updateApplied = true
			continue
		}
		if strings.HasPrefix(arg, "--update-from=") {
			originalPath := strings.TrimPrefix(arg, "--update-from=")
			if originalPath == "" {
				fmt.Println("[update] Empty --update-from path, skipping self-replace")
				break
			}
			// Resolve to absolute to avoid ambiguity
			if abs, err := filepath.Abs(originalPath); err == nil {
				originalPath = abs
			}
			if err := validateUpdateTarget(originalPath); err != nil {
				fmt.Printf("[update] Rejecting --update-from path: %v\n", err)
				break // Fall through to run normally from temp path
			}
			if err := performSelfReplace(originalPath); err != nil {
				fmt.Printf("[update] Self-replace failed: %v\n", err)
				fallbackUpdateTarget = originalPath
				// Fall through to run normally from temp path as fallback
			} else {
				return // Successfully re-launched from install path; exit this temp process
			}
			break // Only process the first --update-from flag
		}
	}

	// NOTE: When built as a GUI app (-H=windowsgui), there's no console window
	// by default. Console will be allocated on-demand when user clicks "Show Console".

	// Ensure auto-start at login (Windows)
	if runtime.GOOS == "windows" {
		// Allocate console early for non-prod environments (dev, stg, beta)
		// This ensures all startup output (StartAgent, Pub/Sub) is visible
		// Production builds stay as GUI-only apps with console on-demand
		if EnvName != "prod" {
			allocateConsole()
		}
	}

	// Clean up leftover update temp files from previous updates
	go cleanupUpdateTempFiles()

	// Load or create configuration
	cfg, err := LoadConfig(ConfigPath())
	if err != nil {
		if os.IsNotExist(err) {
			cfg = DefaultConfig()
			_ = cfg.Save(ConfigPath())
		} else {
			cfg = DefaultConfig()
		}
	}
	if updateApplied && cfg.PendingUpdateAttemptID != "" && cfg.PendingUpdateVersion == Version {
		if err := cfg.MutateAndSave(ConfigPath(), func() {
			if cfg.PendingUpdateAttemptID != "" && cfg.PendingUpdateVersion == Version {
				cfg.PendingUpdateApplied = true
			}
		}); err != nil {
			fmt.Printf("[update] Could not persist successful replacement marker: %v\n", err)
		}
	}

	// Store config for use in onTrayExit shutdown handler
	shutdownConfig = cfg

	// First run of the migration-capable build from a machine-wide (Windows
	// Program Files / macOS /Applications) location relocates the install to a
	// per-user, elevation-free location and hands over to the copy. Prompt-free;
	// a no-op on an already-per-user install, on Linux, and on unsupported
	// locations. If it relocated and launched the copy, exit this process so
	// only one agent runs per account. Done before the tray starts so the user
	// never sees two icons. See relocate_*.go.
	if relocated := maybeRelocateInstall(cfg); relocated {
		os.Exit(0)
	}

	// A stale machine-wide shortcut and the authoritative per-user startup
	// entry can fire together on Windows. Only the process that owns this
	// account/channel lock may proceed to create a tray or consume Pub/Sub.
	releaseInstance, acquired := acquireAgentInstance()
	if !acquired {
		fmt.Println("[startup] Another agent instance is already running; exiting")
		return
	}
	releaseInstance = trackAgentInstanceRelease(releaseInstance)
	defer releaseInstance()

	// Same-channel Darwin recovery touches staged/backup bundles that an
	// in-flight update still owns. Only the singleton holder may run it;
	// a losing Dock/LaunchAgent launcher must exit without deleting them.
	recoverInterruptedInstall()

	// The browser identity endpoint is deliberately independent from ttyd and
	// non-fatal. A port collision or unsupported release environment must never
	// prevent the terminal agent, registration flow, or tray from starting.
	startBrowserIdentityServer(cfg)

	// Register startup and uninstall metadata only after relocation and the
	// singleton gate. Otherwise a stale Program Files shortcut could overwrite
	// the authoritative per-user paths before discovering the relocated agent.
	if runtime.GOOS == "windows" {
		_ = ensureAutoStart()
		_ = ensureAppRegistration()
	}

	// The `aiexpedite` command coding agents run for web pull (web_pull_shim.go).
	// Like the registrations above, only after relocation and the singleton
	// gate: a stale duplicate that is about to exit must never point the
	// launcher at itself. Before anything reports capabilities or starts a CLI.
	ensureWebPullShim()

	// Initialize command allow list for security
	if cfg.EnableAllowList {
		_, _ = InitAllowList()
	}

	// Background workers (includes ttyd installation check)
	go StartAgent(cfg)

	// Catch ungraceful exits (Ctrl+C in console, `kill <pid>`, systemd stop).
	// Without this, Unix-based exits would skip the offline-notify path
	// entirely and the backend would only learn about the disconnect when
	// the 5-minute lastSeen heartbeat staleness check runs.
	installSignalHandler(cfg)

	// NOTE: No console hiding needed - GUI app has no console by default.
	// Console is allocated on-demand when user clicks "Show Console" in tray menu.

	// Tray UI
	systray.Run(onTrayReady(cfg), onTrayExit)
}

// installSignalHandler registers a SIGINT/SIGTERM handler that runs the
// canonical disconnect sequence before terminating the systray loop. This
// guarantees the backend learns about Unix-style shutdowns (Ctrl+C in the
// console, kill, systemd stop) the same way it does about tray-quit and
// Windows console-close events.
func installSignalHandler(cfg *Config) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		sig := <-ch
		fmt.Printf("[signal] Received %s — initiating graceful shutdown\n", sig)
		closeShutdownChanOnce()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		gracefulShutdown(ctx, cfg)
		// Allow systray.Quit to actually exit on Windows where the close
		// button would normally be intercepted by consoleCtrlHandler.
		if runtime.GOOS == "windows" {
			SetAllowExit()
		}
		if IsSystrayReady() {
			systray.Quit()
		} else {
			// systray hasn't initialized yet — exit directly.
			os.Exit(0)
		}
	}()
}

/* ---------- tray helpers ---------- */

// setupHideDelay is the brief pause after successful setup (device registration)
// before the window is hidden to tray, so the user can read the
// "registration succeeded" message first. Kept as a package var so tests can
// shorten it and product can tune the single value in one place.
var setupHideDelay = 2 * time.Second

// hideAfterSetup minimizes the agent to the system tray once first-time setup
// (device registration) has completed successfully. On Windows this hides the
// on-demand console window; on macOS/Linux showConsoleWindow is a no-op and the
// agent already runs headless from the menu-bar/tray. Safe when no window
// exists: showConsoleWindow(false) early returns for the prod GUI app that
// never allocated a console, and a nil mConsole (systray not ready) is tolerated.
//
// This runs in the registration goroutine, so it splits the "console hidden"
// bookkeeping in two: it unchecks the "Show Console" item directly (the
// established in-file pattern — mConsole.Uncheck is goroutine-safe), and it
// signals ConsoleHiddenChan so the tray event loop clears its goroutine-local
// consoleVisible flag (which it alone may write). Without the flag sync a later
// "Show Console" click would toggle a stale true and re-hide instead of show.
// The send is non-blocking: if the single-slot buffer already holds a pending
// signal from monitorConsoleMinimize, that queued signal clears the flag just
// the same, so dropping this duplicate is harmless.
func hideAfterSetup(mConsole *systray.MenuItem) {
	time.Sleep(setupHideDelay)
	showConsoleWindow(false)
	if mConsole != nil {
		mConsole.Uncheck()
	}
	select {
	case ConsoleHiddenChan <- true:
	default:
	}
}

func onTrayReady(cfg *Config) func() {
	return func() {
		// Use template icon on macOS so the icon auto-inverts for light/dark
		// menu bars (black icon on light bar, white on dark bar). The second
		// arg is the regular fallback used on platforms that don't support
		// template icons (e.g. Windows). icon.png is a black-with-alpha
		// silhouette, which is the correct shape for a macOS template icon.
		systray.SetTemplateIcon(iconData, iconData)
		// Icon only in the menu bar — no title text next to it.
		systray.SetTooltip(EnvDisplayName + " – Remote Command Execution")

		// Mark systray as ready so background goroutines can safely use it
		SetSystrayReady()

		// Show Console at the top - checked if we pre-allocated console for non-prod.
		// On non-Windows platforms the item is added but immediately hidden —
		// it's a Windows-only concept (Win32 AllocConsole) and on macOS/Linux
		// toggling it does nothing. The item is still created so the shared
		// event loop below can reference `mConsole` without platform guards.
		consolePreAllocated := runtime.GOOS == "windows" && EnvName != "prod"
		mConsole := systray.AddMenuItemCheckbox("Show Console", "Toggle console window visibility", consolePreAllocated)
		if runtime.GOOS != "windows" {
			mConsole.Hide()
		}

		// Debug Mode - only visible in non-prod environments
		var mDebug *systray.MenuItem
		if EnvName != "prod" {
			mDebug = systray.AddMenuItemCheckbox("Debug Mode", "Show detailed command/response info", cfg.DebugMode)
		}
		systray.AddSeparator()

		// Register Device - always visible as checkbox showing registration status
		mRegister := systray.AddMenuItemCheckbox("Register Device", "Connect to your AI Expedite account", cfg.IsRegistered())
		if cfg.IsRegistered() {
			mRegister.Disable() // Can't re-register once registered
		}
		mDisconnect := systray.AddMenuItemCheckbox("Disconnect from cloud", "Stop cloud connection (stay running)", cfg.OfflineMode)
		// If we booted in the offline state (user toggled disconnect last session),
		// reflect that in the tray tooltip and icon immediately. The actual
		// Pub/Sub loop has already been gated off by cfg.OfflineMode in agent.go.
		if cfg.OfflineMode {
			systray.SetTooltip(EnvDisplayName + " – Disconnected")
			applyDisconnectedTrayIcon()
		}
		systray.AddSeparator()

		mAllowList := systray.AddMenuItem("Edit Allow List", "Open allow list configuration folder")
		mResetAllowList := systray.AddMenuItem("Reset Allow List", "Reset to default allowed commands")
		mAllowAll := systray.AddMenuItemCheckbox("Allow All Commands",
			"Bypass the allow list and never prompt for command approval",
			cfg.IsAllowAllCommands())
		// The local OK for coding agent permission modes (permission_modes.go):
		// until it is on, the level chosen on the web can only LOWER what a
		// coding agent here may do without asking.
		mPermissionModes := systray.AddMenuItemCheckbox(remotePermissionModesTrayLabel,
			"Let AI Expedite's web Settings choose how much coding agents on this computer may do without asking",
			cfg.IsRemotePermissionModesAllowed())
		systray.AddSeparator()

		// "Automatically update" sits directly above "Check for Updates" and is
		// checked by default (default-on preference). On a macOS build without
		// silent-replacement capability the label/tooltip truthfully read
		// "Automatically check for updates". These two items must stay adjacent,
		// so the conditional status items below go AFTER "Install Update".
		autoLabel, autoTooltip := autoUpdateTrayLabel()
		mAutoUpdate := systray.AddMenuItemCheckbox(autoLabel, autoTooltip, cfg.IsAutoUpdate())

		mCheck := systray.AddMenuItem("Check for Updates", "Check for a new version")

		// Install Update menu item - initially hidden, shown when update is pending
		mInstallUpdate := systray.AddMenuItem("", "")
		mInstallUpdate.Hide()

		// Passive, non-interactive status items for the automatic path. Mutually
		// exclusive and hidden unless active, so "Automatically update" and
		// "Check for Updates" stay adjacent. Both are disabled (status only).
		mDraining := systray.AddMenuItem("Updating after current work", "Finishing current work before updating")
		mDraining.Disable()
		mDraining.Hide()
		// The way out of an update that is downloading or waiting for work.
		// Hidden unless there is one to call off.
		mCancelUpdate := systray.AddMenuItem("Cancel Update", "Stop this update; new work can start on this computer again")
		mCancelUpdate.Hide()
		mUpdateBlocked := systray.AddMenuItem("Automatic update unavailable", "This installation cannot update itself")
		mUpdateBlocked.Disable()
		mUpdateBlocked.Hide()

		// Version display (disabled, just for info)
		mVersion := systray.AddMenuItem("Version "+Version, "Current version")
		mVersion.Disable()
		systray.AddSeparator()

		mQuit := systray.AddMenuItem("Quit", "Exit the agent")

		// Auto-trigger registration on first launch (if not registered)
		if !cfg.IsRegistered() && beginRegistration() {
			// Keep console visible during auto-registration
			if runtime.GOOS == "windows" {
				showConsoleWindow(true)
				mConsole.Check()
			}

			go func() {
				defer endRegistration()
				if err := StartRegistration(cfg); err != nil {
					fmt.Println("Registration failed:", err)
					ShowErrorDialog("Registration Failed", err.Error())
				} else {
					// Registration successful - update checkbox and disable
					mRegister.Check()
					mRegister.Disable()
					// Update tooltip to show registered status
					systray.SetTooltip(fmt.Sprintf("%s – Connected as %s", EnvDisplayName, cfg.AgentID))

					// Setup complete: minimize the agent to the system tray.
					// Runs in its own goroutine so the brief read-the-message
					// delay doesn't hold up the Pub/Sub loop start below.
					go hideAfterSetup(mConsole)

					// Start Pub/Sub loop with new credentials
					fmt.Println("[pubsub] Starting Pub/Sub loop after successful registration...")
					go StartPubSubLoop(cfg)
				}
			}()
		}

		// Silent, job-aware automatic update. Replaces the old one-shot 3-second
		// proactive dialog: the scheduler checks ~5 min after launch then every
		// 6 hours, and (when the preference is on) drains and installs silently.
		// The tray handles below let it reflect draining / blocked / pending-
		// install status without importing systray specifics into autoupdate.go.
		trayHandles := &trayUpdateHandles{
			showDraining: func() { mDraining.Show() },
			hideDraining: func() { mDraining.Hide() },
			showBlocked: func(reason string) {
				if reason != "" {
					mUpdateBlocked.SetTitle(reason)
				}
				mUpdateBlocked.Show()
			},
			hideBlocked: func() { mUpdateBlocked.Hide() },
			// Reveal the pending "Install Update (vX)" item. The scheduler owns
			// the pending UpdateInfo (with its AssetURL) via SetPendingUpdate —
			// this handle only touches the tray, so a click has a complete,
			// downloadable info to act on.
			showPendingInstall: func(version string) {
				mInstallUpdate.SetTitle(fmt.Sprintf("Install Update (%s)", version))
				mInstallUpdate.SetTooltip("Click to install the pending update")
				mInstallUpdate.Show()
			},
			showCancel: func() { mCancelUpdate.Show() },
			hideCancel: func() { mCancelUpdate.Hide() },
		}
		StartAutoUpdateScheduler(cfg, trayHandles, registrationInProgress)

		// Create debug click channel - nil channel blocks forever in select, which is what we want for prod
		var debugClickCh <-chan struct{}
		if mDebug != nil {
			debugClickCh = mDebug.ClickedCh
		}

		go func() {
			// Console is visible if: auto-registering OR pre-allocated for non-prod
			consoleVisible := !cfg.IsRegistered() || consolePreAllocated

			for {
				select {
				case <-mAllowList.ClickedCh:
					// Open the config directory in file explorer
					configDir := GetConfigDir()
					if runtime.GOOS == "windows" {
						exec.Command("explorer", configDir).Start()
					} else if runtime.GOOS == "darwin" {
						exec.Command("open", configDir).Start()
					} else {
						exec.Command("xdg-open", configDir).Start()
					}

				case <-mAllowAll.ClickedCh:
					// The tray goroutine is the SOLE writer of both
					// cfg.AllowAllCommands (used by Save() for the on-disk
					// JSON) and the atomic mirror published via
					// SetAllowAllCommands. Pub/Sub Receive callbacks only
					// ever read the atomic via cfg.IsAllowAllCommands(), so
					// mutating the bool field here while Save() is running
					// does NOT race with the readers. Enabling delays publication
					// to the runtime atomic until AFTER Save succeeds; disabling
					// publishes immediately so a failed write still fails closed.
					if mAllowAll.Checked() {
						// ── Disable bypass — restore normal allow-list posture ──
						// Fail CLOSED: the user's intent is to re-enforce gating,
						// so apply the disable in memory and to the atomic mirror
						// regardless of whether Save() succeeds. A persistence
						// failure only means the change may not survive restart;
						// it must not leave the Pub/Sub readers bypassing checks.
						mAllowAll.Uncheck()
						if err := cfg.MutateAndSave(ConfigPath(), func() {
							cfg.SetAllowAllCommands(false)
						}); err != nil {
							fmt.Printf("[allowlist] Failed to save config: %v\n", err)
							ShowErrorDialog("Allow All Commands",
								fmt.Sprintf("Allow All Commands has been disabled, but the change could not be saved:\n\n%v\n\nThe bypass is OFF now, but may be restored on next restart.", err))
						}
						LogSecurityEvent(SecEvtAllowAllDisabled,
							"Allow All Commands disabled by user — allow list re-enforced")
					} else {
						// ── Enable bypass — require explicit confirmation ──
						if !ShowYesNoDialog("Allow All Commands?",
							"This disables the command allow list and approval prompts.\n\n"+
								"Every command received from the cloud will execute WITHOUT prompting.\n\n"+
								"Only enable this on a machine you fully trust. Continue?") {
							continue
						}
						prev := cfg.AllowAllCommands
						if err := cfg.MutateAndSaveRollback(ConfigPath(), func() {
							cfg.AllowAllCommands = true
						}, func() {
							cfg.AllowAllCommands = prev
						}); err != nil {
							fmt.Printf("[allowlist] Failed to save config: %v\n", err)
							ShowErrorDialog("Allow All Commands",
								fmt.Sprintf("Could not enable Allow All Commands — config save failed:\n\n%v\n\nThe bypass remains disabled.", err))
							continue
						}
						cfg.allowAllRuntime.Store(true)
						mAllowAll.Check()
						LogSecurityEvent(SecEvtAllowAllEnabled,
							"Allow All Commands enabled by user — allow list bypassed")
					}

				case <-mPermissionModes.ClickedCh:
					toggleRemotePermissionModes(cfg, ConfigPath(), mPermissionModes.Checked(), trayCheckbox{
						check: mPermissionModes.Check, uncheck: mPermissionModes.Uncheck,
					})

				case <-mAutoUpdate.ClickedCh:
					// Toggle the "Automatically update" preference. Save-then-
					// publish ordering mirrors mAllowAll: persist first, then
					// mirror to the runtime atomic and update the checkbox, so a
					// failed write leaves the effective behaviour consistent with
					// the last successfully-persisted state. No confirmation dialog.
					newVal := !mAutoUpdate.Checked()
					if err := cfg.SetAndSaveAutoUpdate(newVal, ConfigPath()); err != nil {
						fmt.Printf("[autoupdate] Failed to save preference: %v\n", err)
						ShowErrorDialog("Automatically Update",
							fmt.Sprintf("Could not save the auto-update preference:\n\n%v", err))
						continue
					}
					if newVal {
						mAutoUpdate.Check()
						// Enabling schedules a check without an app restart.
						if globalAutoUpdater != nil {
							globalAutoUpdater.nudge()
						}
					} else {
						mAutoUpdate.Uncheck()
					}

				case <-mResetAllowList.ClickedCh:
					// Confirm with user before resetting
					if ShowYesNoDialog("Reset Allow List",
						"This will replace your allowed-commands.txt with the latest defaults.\n\n"+
							"Any custom patterns you added will be lost.\n\n"+
							"Continue?") {
						if err := ResetAllowList(); err != nil {
							ShowErrorDialog("Reset Failed", err.Error())
						} else {
							ShowInfoDialog("Allow List Reset",
								"The allow list has been reset to defaults.\n\n"+
									"New patterns are now active.")
						}
					}

				case <-mCheck.ClickedCh:
					go func() {
						// Manual check - always check even if we have a pending update
						info, err := checkForNewVersion()
						if err != nil {
							fmt.Println("Update check failed:", err)
							ShowErrorDialog("Update Check Failed", err.Error())
							return
						}

						if !info.Available {
							fmt.Println("No update available; current", Version)
							ShowInfoDialog("No Update Available",
								fmt.Sprintf("You're running the latest version (%s).", Version))
							return
						}

						// Show dialog for manual check too
						choice := ShowUpdateDialog(info.CurrentVersion, info.LatestVersion)
						switch choice {
						case UpdateNow:
							if err := installUpdateManually(info); err != nil {
								ShowErrorDialog("Update Failed", err.Error())
							}
						case UpdateLater:
							SetPendingUpdate(info)
							mInstallUpdate.SetTitle(fmt.Sprintf("Install Update (%s)", info.LatestVersion))
							mInstallUpdate.SetTooltip("Click to install the pending update")
							mInstallUpdate.Show()
						case SkipVersion:
							_ = cfg.MutateAndSave(ConfigPath(), func() {
								cfg.SkippedVersion = info.LatestVersion
							})
						}
					}()

				case <-mInstallUpdate.ClickedCh:
					// Install pending update. Off the tray loop, as Check for
					// Updates is: the install can ask a question, and while
					// this loop waits on a dialog every other click (Cancel
					// Update among them) is dropped.
					if info := GetPendingUpdate(); info != nil {
						go func() {
							fmt.Printf("[update] Installing pending update: %s\n", info.LatestVersion)
							if err := installUpdateManually(info); err != nil {
								fmt.Println("[update] Failed:", err)
								ShowErrorDialog("Update Failed", err.Error())
							}
						}()
					}

				case <-mCancelUpdate.ClickedCh:
					go func() {
						if err := cancelUpdateManually(); err != nil {
							fmt.Println("[update] Could not cancel the update:", err)
							ShowErrorDialog("Cancel Update", err.Error())
						}
					}()

				case <-mRegister.ClickedCh:
					// If already registered, show info dialog
					if cfg.IsRegistered() {
						ShowInfoDialog("Device Registered",
							fmt.Sprintf("This device is already registered.\n\nAgent ID: %s\nUser: %s",
								cfg.AgentID, cfg.UserID))
						continue
					}

					if !beginRegistration() {
						continue // Already registering or draining for an update
					}

					// Show console during registration
					if runtime.GOOS == "windows" {
						showConsoleWindow(true)
						mConsole.Check()
						consoleVisible = true
					}

					go func() {
						defer endRegistration()
						if err := StartRegistration(cfg); err != nil {
							fmt.Println("Registration failed:", err)
							ShowErrorDialog("Registration Failed", err.Error())
						} else {
							// Registration successful - update checkbox and disable
							mRegister.Check()
							mRegister.Disable()
							// Update tooltip to show registered status
							systray.SetTooltip(fmt.Sprintf("%s – Connected as %s", EnvDisplayName, cfg.AgentID))

							// Setup complete via the manual "Register Device"
							// flow: minimize to tray just like the auto-register
							// path so the console doesn't linger as a window.
							go hideAfterSetup(mConsole)

							// Start Pub/Sub loop with new credentials
							fmt.Println("[pubsub] Starting Pub/Sub loop after successful registration...")
							go StartPubSubLoop(cfg)
						}
					}()

				case <-mConsole.ClickedCh:
					consoleVisible = !consoleVisible
					if consoleVisible {
						mConsole.Check()
						if runtime.GOOS == "windows" {
							showConsoleWindow(true)
						}
					} else {
						mConsole.Uncheck()
						if runtime.GOOS == "windows" {
							showConsoleWindow(false)
						}
					}

				case <-ConsoleHiddenChan:
					// Console was minimized and hidden to tray - update checkbox state
					consoleVisible = false
					mConsole.Uncheck()

				case <-RegistrationInvalidChan:
					// Registration was invalidated (terminal removed via website)
					// Enable the Register Device menu item so user can re-register
					mRegister.Uncheck()
					mRegister.Enable()

				case <-debugClickCh:
					// Toggle debug mode (only in non-prod)
					debugMode := !cfg.DebugMode
					if debugMode {
						mDebug.Check()
						fmt.Printf("%s[debug] Debug mode ENABLED - showing detailed command/response info%s\n", colorMagenta, colorReset)
					} else {
						mDebug.Uncheck()
						fmt.Printf("%s[debug] Debug mode DISABLED%s\n", colorMagenta, colorReset)
					}
					// Save to config so it persists
					if err := cfg.MutateAndSave(ConfigPath(), func() {
						cfg.DebugMode = debugMode
					}); err != nil {
						fmt.Printf("[debug] Failed to save config: %v\n", err)
					}

				case <-mDisconnect.ClickedCh:
					if mDisconnect.Checked() {
						// ── Reconnect flow ─────────────────────────────
						if !beginCloudReconnect() {
							fmt.Println("[tray] Reconnect deferred because update replacement has begun")
							continue
						}
						mDisconnect.Uncheck()
						fmt.Println("[tray] Reconnecting to cloud...")
						SetOffline(false, cfg) // persists cfg.OfflineMode = false
						go followWhatsAppCloudConnection()
						reconnectingIntoDrain := finishCloudReconnectPreparation()
						systray.SetTooltip(EnvDisplayName + " – Online")
						applyStandardTrayIcon()
						// Restart the Pub/Sub loop. SetOffline already signals
						// the existing loop's offlineChan, but if the loop has
						// exited (e.g., registration was invalidated), kicking
						// a fresh goroutine guarantees a reconnect attempt.
						go StartPubSubLoop(cfg)

						// Mirror of the disconnect-side notifyOffline call:
						// tell the backend to clear `offlineSince` so the
						// device immediately becomes eligible for routing
						// again. Without this the agent pings forever into
						// a `Stale pong ignored` log and shows grey in the
						// frontend until manual intervention. Wrapped in a
						// goroutine so the tray loop isn't blocked, but the
						// call itself awaits the retry wrapper inside
						// notifyOnline so transient blips don't leak past.
						if reconnectingIntoDrain {
							fmt.Println("[tray] Reconnect joined active update drain; waiting for drain acknowledgement")
							continue
						}
						go func() {
							var attemptID string
							cfg.WithPersistenceLock(func() {
								attemptID = cfg.PendingUpdateAttemptID
							})
							if attemptID != "" {
								// Retained attempt marker from interrupted or cancelled drain:
								// reconcile the attempt-specific drain exit or version-aware online report.
								if resolveInterruptedAttempt(cfg) {
									go retryInterruptedAttemptReconciliation(cfg)
								}
								return
							}
							ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
							defer cancel()
							if err := notifyOnline(ctx, cfg); err != nil {
								fmt.Printf("%s[tray] notifyOnline returned error: %v%s\n",
									colorYellow, err, colorReset)
							}
						}()
					} else {
						// ── Disconnect flow ────────────────────────────
						// Flip UI immediately so the user gets feedback even
						// if the network call below stalls. SetOffline runs
						// synchronously and is what stops the Pub/Sub loop
						// from emitting a stale pong.
						mDisconnect.Check()
						fmt.Println("[tray] Disconnecting from cloud...")
						SetOffline(true, cfg) // persists cfg.OfflineMode = true
						// Personal WhatsApp messages stop leaving the computer too.
						// Eagerly first: a reconcile may hold the supervisor's
						// lock across its HTTP fetch, and uploads must stop even
						// then. The async follow-up completes the full stop.
						globalWhatsAppSupervisor.requestCloudPause()
						go followWhatsAppCloudConnection()
						systray.SetTooltip(EnvDisplayName + " – Disconnected")
						applyDisconnectedTrayIcon()

						// Notify the backend synchronously (with retries
						// inside notifyOffline). We wrap in a goroutine so
						// the tray event loop isn't blocked, but the call
						// itself is awaited rather than fire-and-forget so
						// retries actually run instead of being abandoned
						// when the goroutine gets descheduled. The 5s
						// budget covers the retry wrapper's own deadline.
						go func() {
							ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
							defer cancel()
							if err := notifyOffline(ctx, cfg); err != nil {
								fmt.Printf("%s[tray] notifyOffline returned error: %v%s\n",
									colorYellow, err, colorReset)
							}
						}()
					}

				case <-mQuit.ClickedCh:
					// Allow the app to actually exit now
					if runtime.GOOS == "windows" {
						SetAllowExit()
					}
					systray.Quit()
					return
				}
			}
		}()
	}
}

func onTrayExit() {
	// signal background goroutines (idempotent: closing an already-closed
	// channel panics, so guard via the shutdown helper if it has already
	// run from a signal handler).
	closeShutdownChanOnce()
	shutdownBrowserIdentityServer()

	// IMPORTANT: Launch update FIRST, before any cleanup that might kill processes.
	// The update process needs to be started before we kill our process tree.
	// During an update we deliberately skip the offline notify — the new
	// version will re-register and resume heartbeating immediately, so
	// flipping the device offline mid-handoff would just churn the dot in
	// the UI. Same for the rest of teardown.
	if path, pending := GetUpdateReady(); pending {
		// Platform installers launch the replacement before requesting tray
		// shutdown. The empty-path handoff marker suppresses the ordinary
		// offline/teardown path below without launching a second updater.
		if path == "" {
			return
		}

		// Compatibility with an update marker written by an older code path. Do
		// not try to launch here: tray shutdown is already committed and a start
		// failure would leave no authoritative agent. A later boot cleans the
		// stale artifact safely.
		fmt.Printf("[update] Ignoring unlaunched legacy update marker for %s\n", path)
		return
	}

	// Run the canonical disconnect sequence: flip offline state, await
	// notifyOffline, then tear down sub-processes. This replaces the
	// previous fire-and-forget notify + ad-hoc cleanup.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	gracefulShutdown(ctx, shutdownConfig)
}

// shutdownChanClosed prevents close(shutdownChan) from being called twice
// when both a signal handler and onTrayExit fire on the same process.
var shutdownChanClosed atomic.Bool

func closeShutdownChanOnce() {
	if shutdownChanClosed.CompareAndSwap(false, true) {
		close(shutdownChan)
	}
}

// aggressiveCleanup is defined in cleanup_windows.go / cleanup_other.go

/* ---------- self-replace (auto-update) ---------- */

// validateUpdateTarget checks that the target path for self-replacement is safe.
// Rejects paths outside the user's profile or in protected system directories.
func validateUpdateTarget(target string) error {
	abs, err := filepath.Abs(target)
	if err != nil {
		return fmt.Errorf("cannot resolve path: %w", err)
	}
	lower := strings.ToLower(filepath.Clean(abs))

	// Must end in .exe on Windows
	if runtime.GOOS == "windows" && !strings.HasSuffix(lower, ".exe") {
		return fmt.Errorf("target is not an executable: %s", target)
	}

	// Block known protected directories (use trailing separator to avoid
	// false positives like "c:\windowsapps").
	// NOTE: Program Files is now BLOCKED. With the move to a per-user install
	// (%LOCALAPPDATA%), a self-replace target under Program Files would require
	// the elevation the silent-update feature exists to eliminate — an install
	// still there must relocate first, so reject it rather than prompt.
	blockedPrefixes := []string{
		`c:\windows\`,
		`c:\programdata\`,
		`c:\program files\`,
		`c:\program files (x86)\`,
	}
	for _, prefix := range blockedPrefixes {
		if strings.HasPrefix(lower, prefix) {
			return fmt.Errorf("target is in protected directory: %s", target)
		}
	}
	// Also block root-level executables (e.g., c:\cmd.exe)
	if filepath.Dir(lower) == `c:\` {
		return fmt.Errorf("target is in root directory: %s", target)
	}

	// Verify the target already exists and is a regular file (we're replacing, not creating)
	info, err := os.Stat(target)
	if err != nil {
		return fmt.Errorf("target does not exist: %w", err)
	}
	if info.IsDir() {
		return fmt.Errorf("target is a directory: %s", target)
	}

	return nil
}

// isInTempDir returns true if the given path is inside the OS temp directory.
func isInTempDir(path string) bool {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	tmpDir, err := filepath.Abs(os.TempDir())
	if err != nil {
		return false
	}
	// Ensure trailing separator so "C:\Temp" doesn't match "C:\Temporary\..."
	if !strings.HasSuffix(tmpDir, string(filepath.Separator)) {
		tmpDir += string(filepath.Separator)
	}
	return strings.HasPrefix(strings.ToLower(absPath), strings.ToLower(tmpDir))
}

// performSelfReplace copies the currently running binary (from a temp path) over
// the original install-path exe, then re-launches from the install path.
// This is called when the app starts with --update-from=<original_path>.
//
// Flow:
//  1. Old version downloads new binary to temp, quits, launches temp binary with --update-from
//  2. This function (in the temp binary) waits for the old process to release the exe file
//  3. Copies itself over the original path
//  4. Launches the original path (now the new version) without --update-from
//  5. Returns nil so the caller can exit the temp process
func performSelfReplace(originalPath string) error {
	// This process is the newly downloaded temporary updater. When that artifact
	// is an AppImage, os.Executable points at its embedded read-only ELF while
	// APPIMAGE points at the outer temporary AppImage that must be copied over
	// the installed destination.
	myPath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("cannot determine own path: %w", err)
	}
	myPath = effectiveUpdateTarget(myPath, runtime.GOOS, os.Getenv("APPIMAGE"))

	// Resolve symlinks so we compare real paths
	if resolved, err := filepath.EvalSymlinks(myPath); err == nil {
		myPath = resolved
	}
	resolvedOriginal := originalPath
	if resolved, err := filepath.EvalSymlinks(originalPath); err == nil {
		resolvedOriginal = resolved
	}

	// Safety: if we're already running from the install path, skip replacement
	if strings.EqualFold(myPath, resolvedOriginal) {
		fmt.Println("[update] Already running from install path, skipping self-replace")
		return fmt.Errorf("already at install path")
	}

	fmt.Printf("[update] Self-replacing: %s → %s\n", myPath, originalPath)

	// Wait for the old process to fully exit and release the file
	// Retry copying for up to 10 seconds
	var copyErr error
	for attempt := 0; attempt < 20; attempt++ {
		copyErr = copyFile(myPath, originalPath)
		if copyErr == nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if copyErr != nil {
		// With a per-user install there is no elevated fallback: the target is
		// writable by definition, so a persistent copy failure is a real error
		// (locked file, disk full) rather than a permissions problem to escalate.
		return fmt.Errorf("failed to overwrite %s: %w", originalPath, copyErr)
	}

	fmt.Printf("[update] Successfully replaced %s\n", originalPath)

	// Re-launch from the install path (no --update-from flag this time)
	cmd := exec.Command(originalPath, updateAppliedArg)
	setNewConsole(cmd)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to re-launch from install path: %w", err)
	}

	fmt.Println("[update] Re-launched from install path, exiting temp process")
	return nil
}

// copyFile copies src to dst, overwriting dst if it exists.
// Uses a temporary file + rename for near-atomic replacement where possible.
// On Windows, os.Rename fails if dst exists or if src and dst are on different
// drives, so we remove dst first and fall back to direct copy if needed.
func copyFile(src, dst string) error {
	srcFile, err := os.Open(src)
	if err != nil {
		return err
	}
	defer srcFile.Close()

	// Write to a temp file in the same directory as dst, then rename.
	// This avoids partial writes if the process is interrupted.
	dstDir := filepath.Dir(dst)
	tmp, err := os.CreateTemp(dstDir, "update_*.tmp")
	if err != nil {
		// Can't write to the install dir — fall back to direct overwrite
		return directCopy(src, dst)
	}
	tmpName := tmp.Name()

	if _, err := io.Copy(tmp, srcFile); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	// Flush to disk before close so the binary is fully written before rename
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}

	_ = os.Chmod(tmpName, 0o755)

	// On Windows, os.Rename cannot overwrite an existing file.
	// Remove dst first, then rename. If remove fails (file locked), fall back.
	if runtime.GOOS == "windows" {
		if err := os.Remove(dst); err != nil && !os.IsNotExist(err) {
			os.Remove(tmpName)
			return directCopy(src, dst)
		}
	}

	if err := os.Rename(tmpName, dst); err != nil {
		os.Remove(tmpName)
		return directCopy(src, dst)
	}

	return nil
}

// directCopy is a fallback that overwrites dst directly (non-atomic).
func directCopy(src, dst string) error {
	srcFile, err := os.Open(src)
	if err != nil {
		return err
	}
	defer srcFile.Close()

	dstFile, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	defer dstFile.Close()

	if _, err = io.Copy(dstFile, srcFile); err != nil {
		return err
	}
	// Flush to disk so the binary isn't truncated if the process exits immediately
	return dstFile.Sync()
}

// cleanupUpdateTempFiles removes leftover update artifacts:
//   - agent_update_*.exe in the OS temp directory (downloaded update binaries)
//   - update_*.tmp in the install directory (partial copy artifacts from copyFile)
func cleanupUpdateTempFiles() {
	myTarget, _ := runningUpdateTarget()
	curExe, _ := os.Executable()
	if curAppImage := os.Getenv("APPIMAGE"); curAppImage != "" && runtime.GOOS == "linux" {
		curExe = curAppImage
	}

	// Pattern 1: Downloaded update binaries in OS temp dir
	cleanupGlob(filepath.Join(os.TempDir(), "agent_update_*"), myTarget, curExe)

	// Pattern 2: Partial copy temp files in our install directory
	if myTarget != "" {
		installDir := filepath.Dir(myTarget)
		cleanupGlob(filepath.Join(installDir, "update_*.tmp"), myTarget, curExe)
	}
}

// cleanupGlob removes files matching the glob pattern, skipping preserved paths.
func cleanupGlob(pattern string, preservePaths ...string) {
	matches, err := filepath.Glob(pattern)
	if err != nil || len(matches) == 0 {
		return
	}
	for _, m := range matches {
		resolved, _ := filepath.EvalSymlinks(m)
		skip := false
		for _, p := range preservePaths {
			if p == "" {
				continue
			}
			resP, _ := filepath.EvalSymlinks(p)
			if strings.EqualFold(m, p) || strings.EqualFold(resolved, p) || (resP != "" && (strings.EqualFold(m, resP) || strings.EqualFold(resolved, resP))) {
				skip = true
				break
			}
		}
		if skip {
			continue // Don't delete preserved paths
		}
		if err := os.Remove(m); err == nil {
			fmt.Printf("[update] Cleaned up: %s\n", filepath.Base(m))
		}
	}
}

/* ---------- util ---------- */

// handleUninstall performs the uninstall process when --uninstall flag is passed
func handleUninstall() {
	quiet := len(os.Args) > 2 && os.Args[2] == "--quiet"

	if !quiet {
		fmt.Println("")
		fmt.Println("╔════════════════════════════════════════════════════════════╗")
		fmt.Printf("║          %s - Uninstalling...\n", EnvDisplayName)
		fmt.Println("╚════════════════════════════════════════════════════════════╝")
		fmt.Println("")
	}

	// Remove auto-start registration (Windows: registry + Installed Apps;
	// macOS: ~/Library/LaunchAgents plist — unloaded then deleted).
	if err := unregisterApp(); err != nil {
		if !quiet {
			fmt.Println("Warning: Failed to remove auto-start entry:", err)
		}
	} else if !quiet {
		switch runtime.GOOS {
		case "windows":
			fmt.Println("→ Removed from Windows Installed Apps")
			fmt.Println("→ Removed from Windows auto-start")
		case "darwin":
			fmt.Println("→ Removed LaunchAgent (macOS auto-start)")
		}
	}

	// Restore Claude Code's status line BEFORE the binary self-deletes:
	// otherwise Claude keeps invoking a missing exe on every render, and any
	// stashed third-party command stays hidden.
	if home, err := os.UserHomeDir(); err == nil {
		if changed, err := removeClaudeStatusLineHook(home); err != nil {
			if !quiet {
				fmt.Println("Warning: Failed to remove Claude status-line hook:", err)
			}
		} else if changed && !quiet {
			fmt.Println("→ Restored Claude Code status line")
		}
	}

	// The originals of sent files that are still staged go with the app:
	// nothing would clear them afterwards (session_attachment_store.go).
	if appSessionAttachmentStore().removeStore() && !quiet {
		fmt.Println("→ Removed the files sent to coding sessions")
	}

	// Remove config.json only (keep allowed-commands.txt for re-registration)
	configFile := ConfigPath()
	if err := os.Remove(configFile); err != nil && !os.IsNotExist(err) {
		if !quiet {
			fmt.Println("Warning: Failed to remove config file:", err)
		}
	} else {
		if !quiet {
			fmt.Println("→ Removed config file:", configFile)
		}
	}

	// Self-delete of the binary is Windows-specific — it creates a .bat that
	// waits for the process to exit then removes the exe, and is tied to the
	// Inno Setup installer flow. On macOS the app ships as an .app bundle;
	// the user removes it by dragging to Trash, so we just print that hint.
	if runtime.GOOS == "windows" {
		exePath, err := os.Executable()
		if err == nil {
			if err := createSelfDeleteBatch(exePath, quiet); err != nil {
				if !quiet {
					fmt.Println("Warning: Could not create self-delete script:", err)
				}
			} else if !quiet {
				fmt.Println("→ Scheduled executable for deletion")
			}
		}
	} else if runtime.GOOS == "darwin" {
		handleDarwinUninstall(quiet)
	}

	if !quiet {
		fmt.Println("")
		fmt.Println("╔════════════════════════════════════════════════════════════╗")
		fmt.Println("║          Uninstall complete!                               ║")
		fmt.Println("╚════════════════════════════════════════════════════════════╝")
		fmt.Println("")

		// Show dialog to user
		ShowInfoDialog(
			"Uninstall Complete",
			"AI Expedite has been uninstalled.\n\n"+
				"Your allowed-commands.txt file has been preserved.",
		)
	}
}

// escapeBatchPath escapes a filesystem path for safe embedding inside a
// Windows batch file command (e.g. inside a "del /f /q "<path>" line).
// It escapes % → %% (batch variable expansion) and removes ^ and ! which
// could be interpreted as escape / delayed-expansion metacharacters.
// The path is still wrapped in double-quotes by the caller; this function
// only handles characters that are dangerous inside already-quoted strings.
func escapeBatchPath(p string) string {
	// % must be doubled so cmd.exe does not try to expand %SOMETHING% tokens.
	p = strings.ReplaceAll(p, "%", "%%")
	// ^ is the batch escape character — strip it; it should never appear in a
	// normal Windows file path produced by os.Executable / filepath.Dir.
	p = strings.ReplaceAll(p, "^", "")
	// ! is only active with SETLOCAL ENABLEDELAYEDEXPANSION (not used here),
	// but strip it defensively.
	p = strings.ReplaceAll(p, "!", "")
	return p
}

// createSelfDeleteBatch creates a batch file that waits for this process to exit,
// then deletes the executable and itself. This is the industry-standard approach
// for self-deleting executables on Windows.
func createSelfDeleteBatch(exePath string, quiet bool) error {
	// Create batch file in temp directory
	tempDir := os.TempDir()
	batchPath := filepath.Join(tempDir, "aiexpedite_uninstall_cleanup.bat")

	// Get the directory containing the executable (to delete the whole folder if it's in Program Files)
	exeDir := filepath.Dir(exePath)

	// Escape paths before embedding them in the batch script.
	// Without this, a % in the path would be interpreted as a batch variable
	// expansion token and silently break the del/rmdir commands.
	safeExePath := escapeBatchPath(exePath)
	safeExeDir := escapeBatchPath(exeDir)

	// Batch script that:
	// 1. Waits for the main process to exit (using ping for delay)
	// 2. Deletes the executable
	// 3. Attempts to remove the installation directory (if empty)
	// 4. Deletes itself
	batchContent := fmt.Sprintf(`@echo off
REM AI Expedite - Cleanup Script
REM This script deletes the executable after the uninstaller exits

REM Wait for the main process to exit (3 second delay)
ping -n 4 127.0.0.1 > nul

REM Delete the executable
del /f /q "%s" > nul 2>&1

REM Try to remove the installation directory (will only succeed if empty)
rmdir "%s" > nul 2>&1

REM Delete this batch file
del /f /q "%%~f0" > nul 2>&1
`, safeExePath, safeExeDir)

	// Write the batch file
	if err := os.WriteFile(batchPath, []byte(batchContent), 0644); err != nil {
		return err
	}

	// Execute the batch file in the background (hidden window)
	cmd := exec.Command("cmd", "/c", "start", "/b", "", batchPath)
	hideWindow(cmd)

	return cmd.Start()
}

// openBrowser opens the supplied URL in the platform's default browser. It
// returns an error when the launcher process can't be started so callers that
// care (e.g. the install-recovery "manual install" / "troubleshoot" actions)
// can log a failed launch instead of silently dropping it. Callers that don't
// care may ignore the return value.
func openBrowser(url string) error {
	var cmd string
	var args []string

	switch runtime.GOOS {
	case "windows":
		cmd = "rundll32"
		args = []string{"url.dll,FileProtocolHandler", url}
	case "darwin":
		cmd = "open"
		args = []string{url}
	default: // Linux and others
		cmd = "xdg-open"
		args = []string{url}
	}
	if err := exec.Command(cmd, args...).Start(); err != nil {
		fmt.Printf("%s[browser] Could not open %s: %v%s\n", colorYellow, url, err, colorReset)
		return err
	}
	return nil
}
