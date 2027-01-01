// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package authmeta

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
)

// The other half of the handshake: the agent proving itself to the client.
//
// Bind solves one direction. The client proves it knows the secret without
// putting it on the wire, so an on-path attacker who terminates an unverified
// TLS connection captures nothing reusable. But nothing made the AGENT prove
// anything, and in the mode `init` sets up by default — a self-signed
// certificate the client cannot verify — the client had no way to tell a real
// agent from whoever answered the connection. It would send its commands to
// the impostor and read back whatever the impostor chose to say.
//
// The proof below closes that direction with the same material. Only a holder
// of the shared secret can compute it, it is bound to the certificate of the
// connection it travels on, so it cannot be relayed from a real agent to an
// impostor's connection, and it is bound to a nonce the client picked, so it
// cannot be replayed from a recording of an earlier one.
//
// What it still does NOT do: it does not make the channel confidential. An
// attacker who terminated the TLS connection learns nothing they can reuse and
// is detected before the client sends anything — but a client that never
// checks learns nothing either. On a network you do not trust, configure a CA.
const (
	// NonceKey carries the client's per-connection challenge, which the agent
	// must fold into its answer.
	NonceKey = "x-swarmexec-nonce"
	// AgentProofKey carries the agent's answer, in RESPONSE metadata.
	AgentProofKey = "x-swarmexec-agent-proof"
)

// agentProofContext separates this use of the secret from the client's own
// binding proof, which is computed over the same secret and certificate. The
// two must never produce the same bytes: otherwise an attacker could take one
// side's proof and present it as the other's.
const agentProofContext = "swarmexec-agent-binding-v1"

// NewNonce returns a fresh 128-bit challenge.
func NewNonce() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// ProveAgent returns the agent's answer to nonce on the connection whose
// server certificate is serverCertDER. Both sides compute it: the agent to
// send it, the client to compare against what arrived.
func ProveAgent(secret string, serverCertDER []byte, nonce string) string {
	sum := sha256.Sum256(serverCertDER)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(agentProofContext))
	mac.Write(sum[:])
	mac.Write([]byte(nonce))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
