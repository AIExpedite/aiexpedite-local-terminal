// File: command_auth.go
// -----------------------------------------------------------------------------
// Who may give this computer a command.
//
// Arriving on the command subscription proves nothing. Pub/Sub does not say who
// published a message, more accounts than terminal-service's may publish on
// that topic, and the payload's own `uid`, `agentId` and `workspaceID` are only
// what its author wrote there. The one thing that separates terminal-service
// from anybody else is this computer's command secret. So:
//
//   - without a complete registration this agent does not subscribe at all
//     (commandChannelRefusal). There is no unsigned mode;
//   - a frame is authenticated before anything else about it is acted on
//     (authenticateCommand): before a ping is answered, before a person's rate
//     limit is charged, before a rejection names a session, and before the
//     frame's age is judged;
//   - a frame that does not authenticate is answered, if at all, with a
//     rejection that carries none of its claims about a session or a command
//     line, and at most maxSigFailsPerMinute times a minute for the whole
//     computer. That limiter is the only thing an unauthenticated sender can
//     spend.
// -----------------------------------------------------------------------------

package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"google.golang.org/api/option"
)

// commandDelivery is the half of a Pub/Sub message that settles it. Handlers
// take the interface rather than *pubsub.Message so a command's durable claim
// (command_ledger.go) can settle together with its message, and so a test can
// drive the whole receive path (receiveCommand) without a subscription.
type commandDelivery interface {
	Ack()
	Nack()
}

// commandCredentials is one consistent reading of the identity a command is
// authenticated against. The pair is read together, under the config writer
// lock: a deregistration clears both while the receive loop is running, and a
// frame must never be checked against half of an old pair.
type commandCredentials struct {
	agentID string
	secret  string
}

func commandCredentialsOf(cfg *Config) commandCredentials {
	if cfg == nil {
		return commandCredentials{}
	}
	agentID, secret := cfg.usageHintCredentials()
	return commandCredentials{agentID: agentID, secret: secret}
}

func (c commandCredentials) complete() bool { return c.agentID != "" && c.secret != "" }

/* --------------------------------------------------------------------------
   Opening the command channel
   -------------------------------------------------------------------------- */

// pubsubEmulatorHostEnv is the variable Google's Pub/Sub client itself reads.
// Setting it is the one explicit way to run this agent without the cloud
// identity its registration carries, and only against this computer.
const pubsubEmulatorHostEnv = "PUBSUB_EMULATOR_HOST"

// localPubSubEmulator reports whether the Pub/Sub client is pointed at an
// emulator on this computer. An emulator anywhere else is an error rather than
// "no emulator": the client would talk to it in the clear either way.
func localPubSubEmulator() (bool, error) {
	addr := strings.TrimSpace(os.Getenv(pubsubEmulatorHostEnv))
	if addr == "" {
		return false, nil
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	if host == "localhost" {
		return true, nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return true, nil
	}
	return false, fmt.Errorf("%s=%q is not on this computer; only a local Pub/Sub emulator is allowed", pubsubEmulatorHostEnv, addr)
}

// commandChannelProblem is why this agent must not open its command channel.
type commandChannelProblem struct {
	reason string
	// reregister: the stored registration CLAIMS to be complete and is not, so
	// the tray shows Register Device ticked and disabled. Only clearing it gives
	// the person a way back (invalidateRegistration).
	reregister bool
}

// commandChannelRefusal fails closed: nil only when this agent holds
// everything needed to authenticate what it would receive. nil credentials, a
// half-written pair, a missing transport field and a missing cloud identity are
// all refusals. Application Default Credentials are never used: they belong to
// whoever is logged in to gcloud on this computer, not to this registration.
func commandChannelRefusal(cfg *Config) *commandChannelProblem {
	if cfg == nil {
		return &commandChannelProblem{reason: "no configuration"}
	}
	if !commandCredentialsOf(cfg).complete() {
		// Not registered, or a pair with one half missing. Either way the tray
		// offers Register Device, and the next launch starts it on its own.
		return &commandChannelProblem{reason: "this computer is not registered"}
	}
	if reason, unusable := unusableRegistrationReason(cfg); unusable {
		return &commandChannelProblem{reason: reason, reregister: true}
	}
	emulator, err := localPubSubEmulator()
	if err != nil {
		return &commandChannelProblem{reason: err.Error()}
	}
	if !emulator && !IsWIFConfigured(cfg) {
		return &commandChannelProblem{
			reason:     "This terminal's saved registration is missing its cloud sign-in.",
			reregister: true,
		}
	}
	return nil
}

// errCommandChannelUnconfigured is runPubSubConnection's own refusal, for a
// registration that was cleared between StartPubSubLoop's check and the
// connection attempt.
var errCommandChannelUnconfigured = errors.New("command channel not configured")

// commandChannelOptions is the identity the command channel connects with: the
// registration's Workload Identity Federation credentials, or nothing at all
// for an emulator on this computer.
func commandChannelOptions(cfg *Config) ([]option.ClientOption, error) {
	if problem := commandChannelRefusal(cfg); problem != nil {
		return nil, fmt.Errorf("%w: %s", errCommandChannelUnconfigured, problem.reason)
	}
	if emulator, _ := localPubSubEmulator(); emulator {
		fmt.Printf("%s[pubsub] DEVELOPMENT MODE: using the Pub/Sub emulator at %s (commands must still be signed)%s\n",
			colorYellow, os.Getenv(pubsubEmulatorHostEnv), colorReset)
		return nil, nil
	}
	fmt.Println("[pubsub] using Workload Identity Federation for authentication")
	// Wrap with ReuseTokenSource to cache and auto-refresh tokens
	return []option.ClientOption{option.WithTokenSource(
		oauth2.ReuseTokenSource(nil, NewWIFTokenSource(cfg)),
	)}, nil
}

/* --------------------------------------------------------------------------
   Authenticating one frame
   -------------------------------------------------------------------------- */

// commandAuth is what authenticateCommand decided about one frame.
type commandAuth int

const (
	// commandAuthenticated: terminal-service signed this frame for this
	// computer.
	commandAuthenticated commandAuth = iota
	// commandAuthNoCredentials: this computer holds no registration, so nothing
	// can be authenticated and nothing runs.
	commandAuthNoCredentials
	// commandAuthForeign: the frame names another computer. Dropped without an
	// answer, which would race that computer's own.
	commandAuthForeign
	// commandAuthUnsigned / commandAuthBadSignature: the command signature is
	// missing or does not verify.
	commandAuthUnsigned
	commandAuthBadSignature
	// commandAuthFrameUnsigned / commandAuthBadFrameSignature: the same for the
	// signature over the whole frame (command_frame_signature.go).
	commandAuthFrameUnsigned
	commandAuthBadFrameSignature
)

// rejection is the sentence a refused frame is answered with.
func (a commandAuth) rejection() string {
	switch a {
	case commandAuthUnsigned:
		return "Command rejected: signature required but not provided"
	case commandAuthFrameUnsigned:
		return "Command rejected: frame signature required but not provided"
	case commandAuthBadFrameSignature:
		return "Command rejected: invalid frame signature"
	default:
		return "Command rejected: invalid signature"
	}
}

// authenticateCommand decides whether terminal-service sent this frame to this
// computer. cmd is data decoded; the frame signature covers the bytes
// themselves, so a field the command signature never covered (`cwd`,
// `workspaceID`, `uid`, `tty`, `timeoutMs`) cannot be edited in transit either.
// requireFrameSignature is terminal-service's own statement, made over HTTPS,
// that it signs every frame (commandFramePolicy).
//
// A frame signature that is present and wrong is refused whatever the policy:
// somebody changed the frame after it was signed.
func authenticateCommand(cmd commandMsg, data []byte, attributes map[string]string, creds commandCredentials, requireFrameSignature bool) commandAuth {
	if !creds.complete() {
		return commandAuthNoCredentials
	}
	// With per-agent subscriptions this should rarely happen.
	if cmd.AgentID != "" && cmd.AgentID != creds.agentID {
		return commandAuthForeign
	}
	if cmd.Signature == "" {
		return commandAuthUnsigned
	}
	if !verifySignature(cmd, creds.secret) {
		return commandAuthBadSignature
	}
	switch checkCommandFrameSignature(attributes, data, creds) {
	case commandFrameVerified:
		return commandAuthenticated
	case commandFrameInvalid:
		return commandAuthBadFrameSignature
	}
	if requireFrameSignature {
		return commandAuthFrameUnsigned
	}
	return commandAuthenticated
}

// unauthenticatedRejection answers a frame that did not authenticate. Unlike
// makeRejectionResult it repeats nothing the frame claimed about a session, a
// folder or a command line: a result typed as a session's error fails that
// session in the cloud, so echoing the claim would let anybody who can publish
// here end any session by naming it.
func unauthenticatedRejection(cmd commandMsg, agentID string, auth commandAuth) resultMsg {
	return resultMsg{
		ID:              cmd.ID,
		WorkspaceID:     cmd.WorkspaceID,
		UID:             cmd.UID,
		AgentID:         agentID,
		Output:          auth.rejection(),
		Status:          "unauthorized",
		Ts:              time.Now().UnixMilli(),
		Version:         Version,
		RejectionReason: "UNAUTHORIZED",
		BootID:          agentBootID,
	}
}
