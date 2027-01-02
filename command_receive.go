// File: command_receive.go
// -----------------------------------------------------------------------------
// One inbound command, from the raw message to its answer (receiveCommand).
//
// The order is the security boundary, so it is written down here once:
//
//  1. parse, and stop while disconnected;
//  2. AUTHENTICATE (command_auth.go). Everything below may assume
//     terminal-service wrote this frame for this computer;
//  3. answer a ping;
//  4. answer a repeat of a command already handled (command_ledger.go), before
//     its age is judged: a stored answer is still owed however late it is;
//  5. refuse a stale command;
//  6. charge the sender's rate limit. The `uid` it is charged to is signed by
//     now, so nobody can spend another person's;
//  7. the ack watermark, the read-only gate and the update drain;
//  8. claim the command, then dispatch it. Nothing acts before its claim is on
//     disk (beginActing).
// -----------------------------------------------------------------------------

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"cloud.google.com/go/pubsub/v2"
)

// receiveCommand handles one message of the command subscription and settles
// it. data and attributes are the message's own.
func receiveCommand(ctx context.Context, topic *pubsub.Publisher, cfg *Config, m commandDelivery, data []byte, attributes map[string]string) {
	// Counted first, so a stale rejection can say how many receive slots
	// were occupied when it refused (staleCommandRejectionMessage).
	pubsubReceiveBusy.Add(1)
	defer pubsubReceiveBusy.Add(-1)
	// Panic recovery to prevent app crash on unhandled errors. m is the claimed
	// delivery by the time a command acts, so a command that panics after it
	// started is answered as interrupted when it is redelivered, never run
	// again.
	defer func() {
		if r := recover(); r != nil {
			fmt.Printf("[pubsub] PANIC in message handler: %v\n", r)
			m.Nack() // Let Pub/Sub redeliver
		}
	}()

	// ─── Offline Guard ───────────────────────────────────────────────
	// Once the agent is in offline mode (user clicked "Disconnect from
	// cloud" or graceful shutdown is in progress), suppress ALL command
	// processing — including pings. A late pong arriving after the
	// backend has set offlineSince would otherwise resurrect this device
	// in the eyes of /device/has-online and reservation.service. We Ack
	// to drain the message from the subscription instead of Nacking,
	// since Nacking would just trigger redelivery and a hot loop.
	if IsOffline() {
		fmt.Printf("%s[pubsub] Offline mode — suppressing a command and Acking%s\n", colorYellow, colorReset)
		m.Ack()
		return
	}

	cmd, creds, ok := openCommandFrame(ctx, topic, cfg, m, data, attributes)
	if !ok {
		return
	}

	// ─── Priority Ping Handler ───────────────────────────────────────
	// Process pings BEFORE the staleness and rate-limit checks so that
	// online-status pings are never delayed by a backlog of stale commands
	// in the Pub/Sub queue.
	if cmd.Command == "__ping__" {
		// Defense-in-depth: re-check IsOffline immediately before
		// publishing the pong. SetOffline can flip while we're in this
		// handler, and a stale pong is the exact failure mode that
		// resurrects a disconnected device.
		if IsOffline() {
			fmt.Printf("%s[pubsub] Offline mode — dropping ping pong (id=%s)%s\n",
				colorYellow, cmd.ID, colorReset)
			m.Ack()
			return
		}
		if err := publishMsg(ctx, topic, pongResult(cmd)); err != nil {
			fmt.Printf("%s[aiexpedite] Ping publish error: %v%s\n", colorRed, err, colorReset)
		}
		m.Ack()
		return
	}

	// ─── Repeated Delivery ───────────────────────────────────────────
	ledgered := !commandHasOwnLedger(cmd)
	if ledgered {
		if seen, stored := globalCommandLedger.lookup(cmd); seen != commandUnseen {
			globalCommandLedger.answerRepeatedCommand(ctx, topic, m, cmd, creds.agentID, seen, stored)
			return
		}
	} else if relayTurnReplayed(cmd) {
		m.Ack()
		return
	}

	// ─── Command Staleness Check ──────────────────────────────────────
	// Reject commands older than maxCommandAgeSec to prevent processing
	// stale queued commands when terminal reconnects after being offline.
	//
	// Exempt server-internal demand commands (__cli_usage_refresh__,
	// __env_inspect__): they MUST always publish a correlated result
	// carrying refreshId so the backend can clear its in-flight / pending
	// marker. A generic "stale" rejection here would orphan that marker and
	// block the loop until its timeout. See isInternalDemandCommand. They
	// have the far longer limit of demandCommandMaxAge instead, past which
	// no marker is waiting and the frame can only be a replay.
	//
	// Follow-up protocol messages keep their own (longer) window for the
	// reason commandMaxAgeSec documents.
	if isInternalDemandCommand(cmd.Command) {
		if demandCommandOutOfDate(cmd, time.Now()) {
			fmt.Printf("%s[aiexpedite] Dropped %s: its timestamp is more than %s away%s\n",
				colorYellow, cmd.Command, demandCommandMaxAge, colorReset)
			m.Ack()
			return
		}
	} else if maxAgeSec := commandMaxAgeSec(cmd); isCommandStaleAfter(cmd.Ts, maxAgeSec, commandMaxFutureSkewSec(cmd)) {
		ageSec := (time.Now().UnixMilli() - cmd.Ts) / 1000
		busy, slots := pubsubReceiveOccupancy()
		fmt.Printf("%s[aiexpedite] Stale command rejected (age: %ds, max: %ds, receive slots busy: %d of %d)%s\n",
			colorYellow, ageSec, maxAgeSec, busy, slots, colorReset)
		refuseBeforeAdmission(ctx, topic, m, cmd, creds,
			makeRejectionResult(cmd, creds.agentID, "stale", "STALE", staleCommandRejectionMessage(ageSec, maxAgeSec, busy, slots)),
			browserErrCommandTimeout, browserStaleRefusal)
		return
	}

	// ─── Per-UID Rate Limiting ─────────────────────────────────────────
	// Exempt server-internal demand commands for the same reason as the
	// staleness check above — a "rate_limited" rejection would not carry
	// refreshId and would orphan the backend's in-flight / pending marker.
	//
	// Follow-up protocol commands are exempt as well: the broker needs a
	// protocol answer (relay_follow_up_ack / an outcome-bearing
	// relay_turn_ack) for each of them, and a generic rejection carries
	// none, so a limiter exhausted by other traffic could leave an attempt
	// unsettled until it expires. They are bounded at the source (at most
	// a handful pending per session).
	// A browser `stop` is exempt too: a person must always be able to halt
	// the agent in their Chrome, however busy the limiter is.
	if !isInternalDemandCommand(cmd.Command) && !isFollowUpProtocolCommand(cmd) && !isBrowserStopCommand(cmd) && !checkRateLimit(cmd.UID, creds.agentID, cfg) {
		fmt.Printf("%s[aiexpedite] Rate limit exceeded%s\n", colorYellow, colorReset)
		refuseBeforeAdmission(ctx, topic, m, cmd, creds,
			makeRejectionResult(cmd, creds.agentID, "rate_limited", "RATE_LIMITED", "Command rate limit exceeded. Please wait before retrying."),
			browserErrDeviceOffline, browserRateLimitedRefusal)
		return
	}

	// ─── Relay Ack Watermark ─────────────────────────────────────────
	// A signed `ackedTurnIds` names relay turns whose ack the broker has
	// recorded; delete exactly those inbox rows (relay_turn_inbox.go).
	// Over-cap is refused outright — truncating would keep rows the
	// broker believes confirmed.
	if len(cmd.AckedTurnIds) > 0 {
		if err := checkRelayAckWatermark(cmd); err != nil {
			fmt.Printf("%s[relay-inbox] %v%s\n", colorRed, err, colorReset)
			publishTrackedRejection(ctx, topic, m, makeRejectionResult(
				cmd,
				creds.agentID,
				"error",
				"ACK_WATERMARK_TOO_LARGE",
				"Command rejected: "+err.Error(),
			))
			return
		}
		applyRelayAckWatermark(globalRelayTurnInbox, cmd, true)
	}

	// ─── Read-Only Gate ──────────────────────────────────────────────
	// A command that asks to run read-only and cannot — any type but a
	// generic session_start, a TTY, a resume, anything but the bare
	// `claude` / `codex`, Codex on Windows — is refused HERE, before work
	// admission, the internal demand commands, the approval dialog and
	// every dispatcher, so no route runs it writable. A __ping__ is
	// answered above and runs nothing.
	if refuseReadOnlyCommand(ctx, topic, m, cmd, cfg) {
		return
	}

	// ─── Update-Drain Admission Gate ─────────────────────────────────
	// While an automatic update is draining this device, refuse NEW work
	// starts (one-shot execute + every *_start session family) but keep
	// delivering continuation / operational traffic so accepted sessions
	// can finish. This is the single admission boundary — see drain.go.
	// For accepted work starts, releaseWork counts the work for exactly
	// this callback's lifetime so ActiveWork() holds the drain open until
	// the one-shot completes (or the session is handed to its manager).
	admitted, releaseWork := admitWork(cmd)
	if !admitted {
		if releaseWork == nil {
			// Replacement already owns the sealed drain. Nack the message so
			// Pub/Sub keeps and redelivers it to the replacement process.
			m.Nack()
			return
		}
		defer releaseWork()
		fmt.Printf("%s[pubsub] Draining for update — refusing new work start %q (type=%q, id=%s)%s\n",
			colorYellow, cmd.Command, cmd.Type, cmd.ID, colorReset)
		if cmd.Command == browserDeviceCommand {
			// The browser front door waits on its own result, not the topic.
			globalBrowserDispatcher.refuseWhileDraining(cmd)
		}
		settleWithAnswer(ctx, topic, m, makeRejectionResult(
			cmd,
			creds.agentID,
			"draining",
			"AGENT_DRAINING",
			"Device is finishing current work before updating; new work is temporarily unavailable. Please retry.",
		))
		return
	}
	if releaseWork != nil {
		defer releaseWork()
	}

	// ─── The Claim ───────────────────────────────────────────────────
	// From here on m settles the claim with the message: a handler that hands
	// the message back before the command acted also gives up the claim.
	var claim *commandClaim
	if ledgered {
		taken, seen, stored, err := globalCommandLedger.claim(cmd)
		if err != nil {
			publishTrackedRejection(ctx, topic, m, makeRejectionResult(cmd, creds.agentID, "error", "", "Command rejected: "+err.Error()))
			return
		}
		if taken == nil {
			globalCommandLedger.answerRepeatedCommand(ctx, topic, m, cmd, creds.agentID, seen, stored)
			return
		}
		claim = taken
		m = &claimedDelivery{commandDelivery: m, claim: claim}
	}

	if dispatchBuiltInCommand(ctx, topic, cfg, m, claim, cmd, creds) {
		return
	}

	// ─── Interactive Session Routing ─────────────────────────────────
	// Route session_* and codex_appserver_* commands to their respective
	// managers instead of shell execution. Long-running entry-point
	// commands (session_start and codex_appserver_start) are gated
	// through the allowlist + user approval dialog before dispatch; all
	// other interactive commands (session_input / session_signal /
	// session_end / codex_appserver_send / codex_appserver_end) flow
	// through directly because they target an already-allowed session.
	if cmd.Type != "" && cmd.Type != "execute" {
		// A session fenced by a Move / max-park end (reported on /online,
		// fenced_sessions.go) accepts nothing but its END: its run has
		// moved on, so a late input must not drive the old CLI.
		// Until an /online fence report is accepted on this connection
		// the fence set may be incomplete: hold (then Nack) everything
		// but END.
		if holdForFenceReport(ctx, m, cmd, fenceReportGateWait) {
			return
		}
		if refuseFencedSessionCommand(ctx, topic, m, cmd, cfg) {
			return
		}
		if refuseCwdOutsideFence(ctx, topic, m, cmd, cfg) {
			return
		}
		// Only a session_start names its own program; every other kind runs
		// the one its manager owns.
		if cmd.Type == "session_start" && refuseMalformedProgram(ctx, topic, m, cmd, creds.agentID) {
			return
		}
		if proceed := gateSessionEntryCommand(ctx, topic, m, cmd, cfg); !proceed {
			return
		}
		// Again, because a person may have taken a minute to answer, and the
		// folder can be a link by now.
		if refuseCwdOutsideFence(ctx, topic, m, cmd, cfg) {
			return
		}
		if !beginActing(ctx, topic, m, claim, cmd, creds.agentID) {
			return
		}
		if !handleSessionCommand(ctx, topic, cmd, cfg) {
			m.Nack()
			return
		}
		rememberRelayTurn(cmd)
		m.Ack()
		return
	}

	handleExecuteCommand(ctx, topic, cfg, m, claim, cmd, creds)
}

/* --------------------------------------------------------------------------
   Opening a frame
   -------------------------------------------------------------------------- */

// openCommandFrame parses and authenticates one frame. ok is false when the
// frame goes no further; it has settled the message by then.
func openCommandFrame(ctx context.Context, topic *pubsub.Publisher, cfg *Config, m commandDelivery, data []byte, attributes map[string]string) (cmd commandMsg, creds commandCredentials, ok bool) {
	// Pub/Sub caps a payload at 10 MB, so what one frame can cost to parse is
	// bounded before this agent's own caps are applied below.
	if err := json.Unmarshal(data, &cmd); err != nil {
		// Acked: the same bytes will not parse next time either, and handing
		// them back only had them delivered again at once, over and over, until
		// the topic forgot them.
		if !isSigFailRateLimited() {
			fmt.Printf("%s[aiexpedite] Bad command payload: %v%s\n", colorRed, err, colorReset)
		}
		m.Ack()
		return cmd, creds, false
	}

	creds = commandCredentialsOf(cfg)
	auth := authenticateCommand(cmd, data, attributes, creds, globalCommandFramePolicy.Required())
	if auth == commandAuthFrameUnsigned && !globalCommandFramePolicy.stillRequired() {
		auth = authenticateCommand(cmd, data, attributes, creds, false)
	}
	if auth != commandAuthenticated {
		refuseUnauthenticatedFrame(ctx, topic, m, cmd, creds, auth)
		return cmd, creds, false
	}

	// Reject oversized messages as a defense against memory exhaustion from
	// unexpectedly large Pub/Sub messages.
	//
	// Sized to accommodate large positional args — specifically the
	// kickoff-brief pattern in ai-service's TerminalWithFeatureDetailsTool,
	// which passes a verbatim feature spec (tens to hundreds of KB) as
	// args[0] so claude can be seeded with the signed-off doc without
	// AI paraphrasing. Briefs over ~78 KB were previously silently dropped
	// here and stranded the session at status=starting forever.
	//
	// 1 MB matches the next natural ceiling for normal commands:
	// Firestore's per-document cap, which terminal-service hits when it
	// writes args onto the terminalSession doc. If something ever exceeds
	// 1 MB the Firestore write will throw a clear error instead of the
	// silent pubsub drop.
	//
	// CLI usage refresh commands can carry the database-backed catalog and
	// do not write args to terminalSession, so they share the larger bounded
	// catalog cap used by /auth/token.
	if limit := pubSubMessageSizeLimit(cmd); len(data) > limit {
		fmt.Printf("%s[aiexpedite] Oversized message rejected (%d bytes)%s\n", colorRed, len(data), colorReset)
		refuseOversizedCommand(ctx, topic, cfg, m, cmd, commandPayloadTooLargeMessage(len(data), limit))
		return cmd, creds, false
	}
	return cmd, creds, true
}

// refuseUnauthenticatedFrame settles a frame terminal-service did not write
// for this computer. It is the one place an unauthenticated sender gets an
// answer, so everything that costs anything, the log line included, is under
// the one computer-wide limit (isSigFailRateLimited).
func refuseUnauthenticatedFrame(ctx context.Context, topic *pubsub.Publisher, m commandDelivery, cmd commandMsg, creds commandCredentials, auth commandAuth) {
	if isSigFailRateLimited() {
		m.Ack()
		return
	}
	switch auth {
	case commandAuthNoCredentials:
		fmt.Printf("%s[aiexpedite] Command dropped: this computer is not registered%s\n", colorYellow, colorReset)
		m.Ack()
		return
	case commandAuthForeign:
		// Silently acked instead of publishing a competing "unauthorized"
		// result that races with the correct agent's response.
		fmt.Printf("%s[aiexpedite] Ignoring command for different agent (got %s, I am %s)%s\n",
			colorYellow, cmd.AgentID, creds.agentID, colorReset)
		m.Ack()
		return
	}
	fmt.Printf("%s[aiexpedite] %s%s\n", colorRed, auth.rejection(), colorReset)
	if cmd.Command == "__ping__" {
		// An unsigned ping is not answered at all: a pong is what marks this
		// computer online.
		m.Ack()
		return
	}
	publishTrackedRejection(ctx, topic, m, unauthenticatedRejection(cmd, creds.agentID, auth))
}

// refuseOversizedCommand surfaces an oversized command to terminal-service so
// the session fails fast with a clear error instead of stranding at
// status=starting forever — that silent-drop mode is exactly what raising the
// 64 KB cap was meant to fix. A command that is neither a refresh nor
// session-routed has nothing to fail.
func refuseOversizedCommand(ctx context.Context, topic *pubsub.Publisher, cfg *Config, m commandDelivery, cmd commandMsg, message string) {
	refresh := cmd.Command == "__cli_usage_refresh__"
	if !refresh && cmd.SessionID == "" {
		m.Ack()
		return
	}
	release, allowed := beginTrackedRejectionPublish()
	if !allowed {
		m.Nack()
		return
	}
	defer release()
	if refresh {
		if err := publishCLIUsageRefreshFailure(ctx, topic, cmd, cfg, message); err != nil {
			m.Nack()
			return
		}
	} else {
		publishSessionError(ctx, topic, cmd, message)
	}
	m.Ack()
}

/* --------------------------------------------------------------------------
   Settling
   -------------------------------------------------------------------------- */

// settleWithAnswer publishes res and settles the message: handed back when the
// publish failed, so the answer is tried again.
func settleWithAnswer(ctx context.Context, topic *pubsub.Publisher, m commandDelivery, res resultMsg) {
	if err := publishMsg(ctx, topic, res); err != nil {
		m.Nack()
		return
	}
	m.Ack()
}

// publishTrackedRejection is settleWithAnswer for a rejection made before the
// admission gate (beginTrackedRejectionPublish).
func publishTrackedRejection(ctx context.Context, topic *pubsub.Publisher, m commandDelivery, res resultMsg) {
	release, allowed := beginTrackedRejectionPublish()
	if !allowed {
		m.Nack()
		return
	}
	defer release()
	settleWithAnswer(ctx, topic, m, res)
}

// refuseBeforeAdmission is publishTrackedRejection for a stale or rate-limited
// command. The browser front door waits on its own result, not the topic.
func refuseBeforeAdmission(ctx context.Context, topic *pubsub.Publisher, m commandDelivery, cmd commandMsg, creds commandCredentials, res resultMsg, browserCode, browserMessage string) {
	release, allowed := beginTrackedRejectionPublish()
	if !allowed {
		m.Nack()
		return
	}
	defer release()
	globalBrowserDispatcher.refuseBeforeAdmission(cmd, creds.agentID, creds.secret, browserCode, browserMessage)
	settleWithAnswer(ctx, topic, m, res)
}

// beginActing records that cmd is about to take effect, and reports whether it
// may. It is called at the last moment before the first side effect, after
// every gate and dialog: a command refused or handed back before this point has
// not acted, and a later delivery of it may still run.
func beginActing(ctx context.Context, topic *pubsub.Publisher, m commandDelivery, claim *commandClaim, cmd commandMsg, agentID string) bool {
	err := claim.start()
	switch {
	case err == nil:
		return true
	case errors.Is(err, errCommandClaimLost):
		// An overlapping agent process started it first. This claim is given up
		// before the answer, which reads what that process recorded.
		claim.handBack()
		seen, stored := globalCommandLedger.lookup(cmd)
		globalCommandLedger.answerRepeatedCommand(ctx, topic, m, cmd, agentID, seen, stored)
		return false
	case commandRunsUnrecorded(cmd):
		fmt.Printf("%s[ledger] Running %s without a record on disk: %v%s\n", colorYellow, cmd.Command, err, colorReset)
		claim.runUnrecorded()
		return true
	}
	fmt.Printf("%s[ledger] Command %s refused: it could not be recorded: %v%s\n", colorRed, cmd.ID, err, colorReset)
	if cmd.Command == browserDeviceCommand {
		globalBrowserDispatcher.refuse(cmd, browserErrDeviceOffline, browserUnrecordedRefusal)
	}
	settleWithAnswer(ctx, topic, m, makeRejectionResult(cmd, agentID, "error", "",
		"Command rejected: this computer could not write its record of the command, so it did not run it ("+
			redactSensitiveData(err.Error())+"). Free some disk space and try again."))
	return false
}

// finishCommand stores a command's answer, publishes it and settles the
// message. Stored first: when the publish fails, the redelivery gets this
// answer, and the command is not run a second time to make another.
func finishCommand(topic *pubsub.Publisher, m commandDelivery, claim *commandClaim, res resultMsg) {
	if err := claim.store(res); err != nil {
		fmt.Printf("%s[ledger] Could not keep the answer of command %s: %v%s\n", colorYellow, res.ID, err, colorReset)
	}
	// Publish result using a background context to ensure delivery even during
	// shutdown — the message handler's ctx may be cancelled before we finish.
	publishCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	settleWithAnswer(publishCtx, topic, m, res)
}

/* --------------------------------------------------------------------------
   Relay turns
   -------------------------------------------------------------------------- */

// rememberRelayTurn notes a relay turn's SEND once the turn was accepted or
// refused for good, for relayTurnReplayed. The turn inbox keeps the turn
// itself, but only until the broker confirms its ack, which can be well inside
// the frame's freshness window, or even before the dispatch returns.
func rememberRelayTurn(cmd commandMsg) {
	turnID, ok := relayTurnIDFromEnvelope(cmd.ID)
	if ok && cmd.SessionID != "" && !globalRelayTurnInbox.mayStillRun(cmd.SessionID, turnID) {
		globalCommandLedger.markAnswered(cmd)
	}
}

// relayTurnReplayed reports a relay turn's SEND that arrives after the turn was
// settled here AND its inbox row was deleted. The broker publishes a SEND
// again only until it has recorded the ack, and the row is deleted only once it
// has, so this is never the broker. Without the check the turn would find no
// row and run a second time.
func relayTurnReplayed(cmd commandMsg) bool {
	turnID, ok := relayTurnIDFromEnvelope(cmd.ID)
	if !ok || cmd.SessionID == "" {
		return false
	}
	if seen, _ := globalCommandLedger.lookup(cmd); seen != commandSettled {
		return false
	}
	if globalRelayTurnInbox.holds(cmd.SessionID, turnID) {
		return false
	}
	fmt.Printf("%s[relay-inbox] Turn %s on %s already ran and was confirmed — dropping a replay%s\n",
		colorYellow, turnID, cmd.SessionID, colorReset)
	return true
}

/* --------------------------------------------------------------------------
   Built-in commands
   -------------------------------------------------------------------------- */

// dispatchBuiltInCommand runs the commands this agent answers itself and
// reports whether cmd was one. It settles the message.
func dispatchBuiltInCommand(ctx context.Context, topic *pubsub.Publisher, cfg *Config, m commandDelivery, claim *commandClaim, cmd commandMsg, creds commandCredentials) bool {
	switch {
	case cmd.Command == "__cli_usage_refresh__":
		// Demand-driven CLI usage refresh from the backend's
		// Active/Idle state machine (see terminal-service's
		// cliUsageActiveLoop.service.js). We gather CLI-usage ONLY
		// — no CPU/memory/runtime probing — and publish a
		// __cli_usage_refresh_result__ message carrying the
		// refreshId so the backend can drop stale results and
		// clear the in-flight marker.
		//
		// IMPORTANT: always publish a result, even on failure. The
		// backend's in-flight marker would otherwise stick until
		// the 60s timeout and the next scheduled tick.
		//
		// Nack on publish failure so Pub/Sub redelivers the
		// command — otherwise a transient publish error would
		// leave the backend's cliUsageInFlightSince stuck and the
		// next scheduler tick blocked behind the in-flight guard.
		settleDemandCommand(m, handleCLIUsageRefreshCommand(ctx, topic, cmd, cfg))
		return true

	case cmd.Command == cliSmokeCommand:
		// CLI-maintenance smoke probe (pre/post CLI upgrade). Spends at
		// most one inference turn — the per-CLI cooldown inside
		// runCLISmoke replays the last verdict for a caller that asks
		// again too soon, so a retry storm cannot drain the user's own
		// subscription quota. Like the other demand commands it always
		// publishes a correlated result; nack on publish failure so
		// Pub/Sub redelivers rather than orphaning the pending marker.
		settleDemandCommand(m, handleCLISmokeCommand(ctx, topic, cmd, cfg))
		return true

	case isWhatsAppCommand(cmd.Command):
		// Personal WhatsApp commands (whatsapp_commands.go). The
		// device reports back over POST /device/:agentId/whatsapp/sync,
		// so nothing is published here. A link start is acked only once
		// its runner is persisted and pairing has begun (a crash before
		// that redelivers it), a confirmed send once its outcome is
		// recorded and reported (whatsapp_send.go); the others once the
		// supervisor has them. A link start or a send that lands before a
		// reconnect clears the pause is nacked so it is redelivered rather
		// than dropped.
		//
		// Only terminal-service's WhatsApp front door publishes these
		// (isWhatsAppFrontDoorCommand); one from a generic command path is
		// dropped, never retried.
		if !isWhatsAppFrontDoorCommand(cmd) {
			logWhatsApp("-", "command "+cmd.Command+" refused: not published by the WhatsApp front door")
			m.Ack()
			return true
		}
		if handleWhatsAppCommand(cmd) {
			m.Ack()
		} else {
			m.Nack()
		}
		return true

	case cmd.Command == browserDeviceCommand:
		// Browser control (browser_commands.go): the AI working in the
		// person's own Chrome. The op runs on its own goroutine and reports
		// over POST /device/:agentId/browser/result, so nothing is published
		// here and the message is acked at once.
		//
		// Only terminal-service's browser front door publishes these
		// (isBrowserFrontDoorCommand); one from a generic command path is
		// dropped, never run and never retried.
		if !isBrowserFrontDoorCommand(cmd) {
			fmt.Printf("%s[browser] refused: not published by the browser front door%s\n", colorYellow, colorReset)
			m.Ack()
			return true
		}
		if !beginActing(ctx, topic, m, claim, cmd, creds.agentID) {
			return true
		}
		handleBrowserCommand(cmd)
		m.Ack()
		return true

	case cmd.Command == "__env_inspect__":
		// Read-only workstation inspection for the Environment Setup
		// capability. Gathers machine info + readiness verdict and
		// publishes an __env_inspect_result__ carrying the report. Like
		// __cli_usage_refresh__ it always publishes a result so the
		// backend's pending marker never sticks; nack on publish failure
		// so Pub/Sub redelivers.
		settleDemandCommand(m, handleEnvInspectCommand(ctx, topic, cmd, cfg))
		return true

	case cmd.Command == cliSessionsDiscoverCommand:
		// Read-only coding-session discovery / probe (cli_session_discovery.go).
		// Always publishes one correlated result; nack on a publish
		// failure so Pub/Sub redelivers.
		settleDemandCommand(m, handleCliSessionsDiscoverCommand(ctx, topic, cmd, cfg))
		return true

	case cmd.Command == cliSessionProbeCommand:
		settleDemandCommand(m, handleCliSessionProbeCommand(ctx, topic, cmd, cfg))
		return true
	}
	return false
}

// settleDemandCommand settles a demand command by whether its answer went out.
func settleDemandCommand(m commandDelivery, publishErr error) {
	if publishErr != nil {
		m.Nack()
		return
	}
	m.Ack()
}

/* --------------------------------------------------------------------------
   Execute
   -------------------------------------------------------------------------- */

// handleExecuteCommand gates, runs and answers a one-off command.
func handleExecuteCommand(ctx context.Context, topic *pubsub.Publisher, cfg *Config, m commandDelivery, claim *commandClaim, cmd commandMsg, creds commandCredentials) {
	// ─── Command Allow List Validation ───────────────────────────────
	// A high-risk (destructive) Environment Setup step ALWAYS shows the
	// native approval dialog — in addition to the chat-side scoped
	// confirmation the backend already enforced — even if the raw command
	// would otherwise be allowlisted. The riskLevel is HMAC-signed so it
	// can't be stripped to skip this gate. See requiresNativeApprovalForStep.
	//
	// The setup checklist's built-in device commands (env_setup_commands.go)
	// are not raw command lines, so the allow list does not apply to them;
	// they take the native dialog exactly when their effective risk demands
	// it — always for a sign-in (external_write).
	if refuseMalformedProgram(ctx, topic, m, cmd, creds.agentID) {
		return
	}
	gate := executeApprovalGate(cfg, defaultAllowList, cmd)
	cmd.approvedFolder = gate.DialogFolder
	if gate.Needed && !approveExecuteCommand(cfg, cmd, gate) {
		fmt.Printf("%s[aiexpedite] Command denied by user%s\n", colorYellow, colorReset)
		finishCommand(topic, m, claim, makeRejectionResult(
			cmd,
			creds.agentID,
			"denied",
			"ALLOWLIST_DENIED",
			"Command denied by user: not in allow list",
		))
		return
	}
	if !beginActing(ctx, topic, m, claim, cmd, creds.agentID) {
		return
	}
	finishCommand(topic, m, claim, runExecuteCommand(cfg, cmd, gate.DeviceCommand))
}

// refuseMalformedProgram answers a command whose `command` is not one program
// (programProblem). It comes before the approval check: the allow list and the
// dialog describe a program and its arguments, and this frame names none.
func refuseMalformedProgram(ctx context.Context, topic *pubsub.Publisher, m commandDelivery, cmd commandMsg, agentID string) bool {
	problem := programProblem(cmd.Command)
	if problem == "" {
		return false
	}
	fmt.Printf("%s[aiexpedite] Command refused: %s%s\n", colorYellow, problem, colorReset)
	settleWithAnswer(ctx, topic, m, makeRejectionResult(cmd, agentID, "denied", "INVALID_COMMAND", programRefusal(problem)))
	return true
}

// approveExecuteCommand shows the approval dialog for a command that is not in
// the allow list (or is a high-risk step) and reports whether it may run.
func approveExecuteCommand(cfg *Config, cmd commandMsg, gate approvalGate) bool {
	// Get timeout settings from config
	timeoutSec := cfg.ApprovalTimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 60
	}

	// Show approval dialog. Bracket it as active work so an automatic
	// update never restarts the process while the user is still
	// reading the dialog (drain.go).
	trackApprovalStart()
	result := commandApprovalDialogFn(gate.DialogCommand, gate.DialogArgs, gate.DialogFolder, timeoutSec)
	trackApprovalEnd()

	// Resolve the allow-on-timeout policy — deliberately NOT honored for
	// destructive Environment Setup steps (see applyTimeoutPolicy).
	switch applyTimeoutPolicy(result, cfg, gate.PolicyCommand) {
	case ApprovalDeny:
		return false
	case ApprovalAlways:
		// defaultAllowList can be nil here when the allowlist is
		// disabled and this dialog was reached solely via
		// requiresNativeApprovalForStep (forced-native high-risk step) —
		// InitAllowList is skipped in that config. Guard persistence
		// like the session path does rather than panic (which would
		// nack/redeliver the setup step forever).
		// A device command is not a command line, so there is no pattern
		// to remember (and a sign-in prompts every time regardless).
		if defaultAllowList != nil && !gate.DeviceCommand {
			pattern := GeneratePatternFromCommand(cmd.Command, cmd.Args)
			if err := defaultAllowList.AddPattern(pattern); err != nil {
				fmt.Printf("%s[aiexpedite] Failed to add pattern to allow list: %v%s\n", colorYellow, err, colorReset)
			}
		}
	}
	return true
}

// executeTerminalCommandFn is the one place an execute command starts a
// process. A variable so a test can count starts.
var executeTerminalCommandFn = executeTerminalCommand

// runExecuteCommand runs an approved command, uploads what it produced and
// returns its answer.
func runExecuteCommand(cfg *Config, cmd commandMsg, setupDeviceCmd bool) resultMsg {
	// Display decoded command in green with ">" prefix
	cmdDisplay := cmd.Command
	if len(cmd.Args) > 0 {
		cmdDisplay += " " + strings.Join(cmd.Args, " ")
	}
	// Decode Base64-encoded PowerShell commands for readability
	if strings.ToLower(cmd.Command) == "powershell" && len(cmd.Args) >= 2 {
		if strings.ToLower(cmd.Args[0]) == "-encodedcommand" {
			cmdDisplay = decodeBase64PowerShell(cmd.Args[1])
		}
	}
	// Always redact sensitive data before printing — debug mode shows more
	// detail but still must not leak credentials to the console.
	fmt.Printf("%s> %s%s\n", colorGreen, redactSensitiveData(cmdDisplay), colorReset)

	// Debug mode: show raw command details (redacted)
	if cfg.DebugMode {
		redactedArgs := make([]string, len(cmd.Args))
		for i, a := range cmd.Args {
			redactedArgs[i] = redactSensitiveData(a)
		}
		fmt.Printf("%s[DEBUG] Raw command: %s%s\n", colorMagenta, redactSensitiveData(cmd.Command), colorReset)
		fmt.Printf("%s[DEBUG] Args: %v%s\n", colorMagenta, redactedArgs, colorReset)
		fmt.Printf("%s[DEBUG] Cwd: %s%s\n", colorMagenta, cmd.Cwd, colorReset)
	}

	// Capture command start time for the file-upload mtime filter — any
	// media file written under workDir during this command's lifetime
	// gets picked up, regardless of which subdirectory the framework or
	// the user's custom config chose.
	cmdStartedAt := time.Now()

	// Execute command (silently - no internal logs). The setup checklist's device
	// commands are intercepted here and never exec'd.
	var out string
	var execErr error
	// ranIn is the working directory the command actually ran in, as
	// resolveWorkDir decided it — the authoritative value the result and
	// the upload scan below are both derived from, never a second lookup.
	// A device command never execs, so it has none.
	var ranIn workFolder
	if setupDeviceCmd {
		devCtx, devCancel := context.WithTimeout(context.Background(), resolveExecTimeout(cmd.TimeoutMs))
		out, execErr = runInterceptedDeviceCommand(devCtx, cfg, cmd)
		devCancel()
	} else {
		out, ranIn, execErr = executeTerminalCommandFn(cfg, cmd)
	}

	// Debug mode: show raw output details (redacted)
	if cfg.DebugMode {
		fmt.Printf("%s[DEBUG] Output length: %d bytes%s\n", colorMagenta, len(out), colorReset)
		// The error embeds the command's output (ExitCodeError), stderr included.
		errText := "<nil>"
		if execErr != nil {
			errText = redactSensitiveData(execErr.Error())
		}
		fmt.Printf("%s[DEBUG] Error: %s%s\n", colorMagenta, errText, colorReset)
		// Show raw output with visible control characters (redacted)
		fmt.Printf("%s[DEBUG] Raw output (quoted): %q%s\n", colorMagenta, redactSensitiveData(out), colorReset)
	}

	// Show output or terminal error — always redact before printing to
	// the local console so that credentials in error messages (e.g. a
	// failed psql connection string) are never written to the screen.
	if execErr != nil {
		fmt.Printf("%s%s%s\n", colorRed, redactSensitiveData(execErr.Error()), colorReset)
		if out != "" {
			fmt.Println(redactSensitiveData(out))
		}
	} else if out != "" {
		fmt.Println(redactSensitiveData(out))
	}

	// Redact sensitive data from output before publishing to Pub/Sub. A
	// device command's JSON was redacted value by value before encoding
	// (runEnvSetupDeviceCommand); a whole-output pass would let a `\S+`
	// pattern run across JSON punctuation and corrupt the document.
	redactedOut := redactSensitiveData(out)
	if setupDeviceCmd {
		redactedOut = out
	}

	res := resultMsg{
		ID:          cmd.ID,
		WorkspaceID: cmd.WorkspaceID,
		UID:         cmd.UID,
		Output:      redactedOut,
		Status:      "success",
		Ts:          time.Now().UnixMilli(),
		Version:     Version,
		Cwd:         reportedCommandCwd(cwdScopeFor(cmd), ranIn.path),
	}
	if execErr != nil {
		res.Status = "error"
		res.Output = redactSensitiveData(execErr.Error()) + "\n" + redactedOut
	}

	// File upload integration. Note: this block intentionally runs even
	// when res.Status == "error". A failing UI test that captured a
	// screenshot right before crashing is exactly the case where we
	// MOST want the image to reach the orchestrator — gating on a
	// successful exit code was the previous behavior, and it dropped
	// screenshots from the crashes we most needed to debug.
	if cfg.EnableFileUpload && !setupDeviceCmd {
		uploadCommandArtifacts(cfg, cmd, ranIn, execErr, cmdStartedAt, &res)
	}
	return res
}

// uploadCommandArtifacts uploads the media a finished command wrote and adds
// the outcome to its answer.
func uploadCommandArtifacts(cfg *Config, cmd commandMsg, ranIn workFolder, execErr error, cmdStartedAt time.Time, res *resultMsg) {
	// Resolve a single scan dir from the AUTHORITATIVE directory the
	// command ran in (commandUploadScanRoot): the sender's own
	// post-`cd` cwd when it has one, else `ranIn` itself. A signed
	// cwd is still answered from `ranIn` alone — no longer because the
	// scope selector is unauthenticated (`executionID` is signed now),
	// but because an approved, disk-gated step must be scanned where
	// its signed cwd put it, whoever chose the scope.
	// Roots are never scanned together — walking the default home
	// tree on top of the real exec dir would sweep up unrelated fresh
	// media and make detection expensive. A command the
	// feature-folder fence refused walks nothing at all
	// (commandArtifactScanRoot).
	effectiveDir, scan := commandArtifactScanRoot(cfg, cmd, ranIn, execErr)
	if !scan {
		return
	}
	found := scanCommandArtifacts(cmd.ID, effectiveDir, cmdStartedAt, sessionArtifactCollectTimeout)
	if found == nil {
		return
	}
	defer found.Close()
	// Security: Block file upload if workspaceID is missing
	workspaceID := extractWorkspaceID(cmd)
	if workspaceID == "" {
		fmt.Println("[file-upload] BLOCKED - no workspaceID provided (security: refusing to upload to default bucket)")
		return
	}
	fmt.Printf("[file-upload] Detected %d output files, uploading to GCS (workspace: %s)...\n", len(found.paths), workspaceID)

	// Get reusable GCS client (much faster than creating per command)
	// Use a background context for uploads: the message handler ctx may be
	// cancelled mid-upload by the Pub/Sub library if acknowledgement takes
	// too long, which would silently abort the transfer.
	uploadCtx, uploadCancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer uploadCancel()
	storageClient, storageErr := GetStorageClient(uploadCtx)
	if storageErr != nil {
		fmt.Printf("[file-upload] Failed to get storage client: %v\n", storageErr)
		return
	}
	// Don't close - client is reused globally

	uploadResult := uploadArtifacts(
		uploadCtx,
		storageClient,
		cfg.StorageBucket,
		found,
		workspaceID,
		cmd.ID,
		slog.New(slog.NewTextHandler(os.Stdout, nil)),
		nil,
	)

	res.Files = uploadResult.Successful
	res.UploadErrors = uploadResult.Failed

	failed := 0
	for _, ue := range uploadResult.Failed {
		if !ue.refused {
			failed++
		}
	}
	if failed > 0 && len(uploadResult.Successful) > 0 {
		res.Status = "partial"
	} else if failed > 0 {
		res.Status = "error"
		res.Output += fmt.Sprintf("\n[file-upload] All file uploads failed: %d errors", failed)
	}

	fmt.Printf("[file-upload] Upload complete: %d successful, %d failed\n",
		len(uploadResult.Successful), len(uploadResult.Failed))
	for _, ue := range uploadResult.Failed {
		fmt.Printf("[file-upload] FAILED: %s - %s\n", ue.File, ue.Error)
	}
}
