// File: command_frame_signature.go
// -----------------------------------------------------------------------------
// The signature over a whole command frame (version 2).
//
// The command signature (signaturePayload, version 1) covers a list of fields,
// and every field added since had to be remembered on both sides. The ones that
// were not are exactly the ones that decide where a command runs and whose
// workspace its output goes to: `cwd` on an ordinary command, `workspaceID`,
// `uid`, `tty`, `timeoutMs`. Adding them to version 1 would break every agent
// already installed, and the next field would be forgotten again.
//
// Version 2 covers the BYTES terminal-service published, so there is no list:
//
//	HMAC-SHA256(secret, "aiexpedite-command-frame-v2\n" + agentId + "\n" + data)
//
// It travels as the message attribute `commandFrameSignature: "v2=<hex>"`. An
// older agent never looks at attributes, so terminal-service can sign every
// frame at once. Version 1 is still required on every frame, and
// terminal-service's publish.service.js is the other half: change both or
// neither (testdata/command_frame_signature_vectors.json is in both
// repositories).
//
// Requiring it is a separate question. A frame without the attribute looks like
// one from an older terminal-service, so the frame cannot be what says whether
// it should have carried a signature. That comes over HTTPS instead: the reply
// to this agent's own signed /auth/token
// request carries `commandFrameSignature: 2` once every instance signs, and
// from then on a frame without one is refused (commandFramePolicy).
// -----------------------------------------------------------------------------

package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"
)

const (
	commandFrameSignatureAttribute = "commandFrameSignature"
	commandFrameSignatureVersion   = 2
	commandFrameSignaturePrefix    = "v2="
	commandFrameSignatureDomain    = "aiexpedite-command-frame-v2"
)

// commandFrameMAC is the version 2 HMAC of one frame, as raw bytes.
func commandFrameMAC(creds commandCredentials, data []byte) []byte {
	mac := hmac.New(sha256.New, []byte(creds.secret))
	mac.Write([]byte(commandFrameSignatureDomain + "\n" + creds.agentID + "\n"))
	mac.Write(data)
	return mac.Sum(nil)
}

// commandFrameCheck is the state of a frame's version 2 signature.
type commandFrameCheck int

const (
	commandFrameAbsent commandFrameCheck = iota
	commandFrameVerified
	commandFrameInvalid
)

// checkCommandFrameSignature reads a frame's version 2 signature. A value with
// another version's prefix is absent, not invalid: whether that is acceptable
// is the policy's decision, and with the policy on it is refused.
func checkCommandFrameSignature(attributes map[string]string, data []byte, creds commandCredentials) commandFrameCheck {
	value, present := attributes[commandFrameSignatureAttribute]
	if !present || !strings.HasPrefix(value, commandFrameSignaturePrefix) {
		return commandFrameAbsent
	}
	given, err := hex.DecodeString(value[len(commandFrameSignaturePrefix):])
	if err != nil || !hmac.Equal(given, commandFrameMAC(creds, data)) {
		return commandFrameInvalid
	}
	return commandFrameVerified
}

/* --------------------------------------------------------------------------
   Whether terminal-service signs every frame
   -------------------------------------------------------------------------- */

// commandFramePolicyRecheckInterval bounds how often a frame without the
// signature may cost an HTTPS request, so a flood of them cannot be turned into
// a flood of token requests.
const commandFramePolicyRecheckInterval = time.Minute

// commandFramePolicy is what terminal-service last said over HTTPS about
// signing whole frames. It is never written to disk: every process asks for a
// token before it can subscribe, and that reply carries the answer.
type commandFramePolicy struct {
	mu          sync.Mutex
	required    bool
	lastRecheck time.Time
	now         func() time.Time
	// reread asks terminal-service again. A seam: the real one is an
	// /auth/token request, whose reply calls learn.
	reread func() error
}

var globalCommandFramePolicy = &commandFramePolicy{now: time.Now}

func init() {
	// Here rather than in the literal above: the token request's reply is what
	// calls learn, and the two would initialise each other.
	globalCommandFramePolicy.reread = rereadTokenReply
}

// rereadTokenReply repeats this agent's last /auth/token request.
func rereadTokenReply() error {
	ts := lastTokenSource.Load()
	if ts == nil {
		return fmt.Errorf("no token source yet")
	}
	_, err := ts.getOIDCToken()
	return err
}

// learn records the version a token reply carried; 0 is a terminal-service
// that does not say.
func (p *commandFramePolicy) learn(version int) {
	p.mu.Lock()
	required := version >= commandFrameSignatureVersion
	changed := required != p.required
	p.required = required
	p.mu.Unlock()
	if !changed {
		return
	}
	if required {
		fmt.Println("[security] terminal-service signs whole commands: a command without that signature is refused")
	} else {
		fmt.Printf("%s[security] terminal-service no longer says it signs whole commands: only the command signature is checked%s\n",
			colorYellow, colorReset)
	}
}

// Required reports whether a frame must carry the version 2 signature.
func (p *commandFramePolicy) Required() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.required
}

// stillRequired is asked when a frame arrived without the signature this agent
// was told to expect. terminal-service may have been rolled back to a version
// that does not sign, and then every command would be refused until the next
// token refresh, up to an hour later. So the statement is read again, over the
// same HTTPS request that made it, at most once per interval; in between, and
// whenever the answer cannot be read, the last statement stands.
func (p *commandFramePolicy) stillRequired() bool {
	p.mu.Lock()
	if !p.required {
		p.mu.Unlock()
		return false
	}
	now := p.now()
	if !p.lastRecheck.IsZero() && now.Sub(p.lastRecheck) < commandFramePolicyRecheckInterval {
		p.mu.Unlock()
		return true
	}
	p.lastRecheck = now
	reread := p.reread
	p.mu.Unlock()

	if reread != nil {
		if err := reread(); err != nil {
			fmt.Printf("%s[security] could not confirm whether commands are signed whole: %v%s\n", colorYellow, err, colorReset)
		}
	}
	return p.Required()
}
