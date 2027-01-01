// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package agentcall

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"fmt"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"swarmshell/client/internal/agenterr"
	"swarmshell/client/internal/clientlog"
	"swarmshell/client/internal/config"
	"swarmshell/internal/authmeta"
	"swarmshell/internal/pb"
)

// Checking that the agent is the agent (review SEC-05).
//
// authmeta.Bind made the client's credential unstealable on an unverified
// connection. It left the other direction open: in the self-signed mode `init`
// sets up, the client cannot verify the agent's certificate, so it could not
// tell a real agent from whoever answered — and it would send its commands to
// the impostor.
//
// So before anything else travels over a new connection, the client asks. It
// puts a fresh nonce on one Version call and requires the answer to be the
// HMAC only a holder of the shared secret could compute over THIS connection's
// certificate and THAT nonce (authmeta.ProveAgent). An impostor cannot produce
// it, and cannot relay a real agent's: the real agent's answer is bound to the
// real agent's certificate, not to the one the impostor presented.
//
// Why once per connection, on the dial, rather than on every call: this runs
// in pool.dial, before the connection is published to the pool or handed to
// its caller, so a connection that fails the check is never used for anything.
// Per-RPC checking would add a round of work to every call to re-answer a
// question whose answer cannot change while the transport lives — and on the
// streaming RPCs (exec, logs, port-forward) a client waiting for response
// headers waits for the handler to write, which for an idle `logs -f` may be
// never.
//
// Not used in mTLS mode: there the client verified the agent's certificate
// against a CA during the handshake, which is a stronger statement than this
// one and was made before any bytes moved.

// proofCheck verifies a new connection's agent, per the cluster's config.
type proofCheck struct {
	cfg config.Config

	mu     sync.Mutex
	warned map[string]time.Time
	// silent records, per node, why an agent proved nothing. Kept so the
	// condition can be REPORTED rather than only logged: a warning nobody
	// reads is not a reason to default to permitting.
	silent map[string]string
}

// warnEvery bounds repetition of the unproven-agent warning per node: the
// condition is standing, the pool re-dials, and a line per dial would bury it.
const warnEvery = time.Hour

// proofTimeout bounds the challenge. It matches versionCallTimeout: it is the
// same RPC against the same agent, and it runs on a connection gRPC has just
// reported READY.
const proofTimeout = versionCallTimeout

// newProofCheck returns the check for cfg, or nil when there is nothing to
// check: no shared secret configured (mTLS mode, or an agent left open).
func newProofCheck(cfg config.Config) *proofCheck {
	if !cfg.SecretMode() {
		return nil
	}
	return &proofCheck{cfg: cfg, warned: map[string]time.Time{}, silent: map[string]string{}}
}

// run challenges the agent on cc. It returns an error only when the
// connection must not be used.
func (p *proofCheck) run(ctx context.Context, cc *grpc.ClientConn, host string) error {
	if p == nil {
		return nil
	}
	secret, err := p.cfg.AgentSecretValue()
	if err != nil || secret == "" {
		// poolKey resolves the same secret and fails the acquisition before a
		// dial, so this is unreachable through the pool. It still refuses
		// under enforcement rather than relying on that: a check that cannot
		// run is not a check that passed.
		if p.cfg.RequireAgentProof {
			return fmt.Errorf("%w: %s: this client cannot read the shared secret, so it cannot "+
				"challenge the agent (require_agent_proof is on)", agenterr.ErrAgentUnproven, host)
		}
		return nil
	}
	nonce, err := authmeta.NewNonce()
	if err != nil {
		return fmt.Errorf("cannot challenge the agent on %s: %w", host, err)
	}

	// The challenge carries its own deadline rather than inheriting whatever
	// bounded the dial. Callers that only bound the connect (the streaming
	// ones: exec, logs, port-forward) would otherwise hand an unbounded
	// context to an agent that accepted the connection and then stalled — the
	// very hang that put a deadline on every other node call.
	ctx, cancel := context.WithTimeout(ctx, proofTimeout)
	defer cancel()

	ctx = metadata.AppendToOutgoingContext(ctx, authmeta.NonceKey, nonce)
	var hdr metadata.MD
	var pr peer.Peer
	if _, err := pb.NewAgentClient(cc).Version(ctx, &pb.VersionRequest{},
		grpc.Header(&hdr), grpc.Peer(&pr)); err != nil {
		// Unauthenticated is the one failure that says something about US
		// rather than about them: our credentials were refused, which is the
		// caller's own error and already has an explanation.
		if status.Code(err) == codes.Unauthenticated {
			return err
		}
		// Everything else is a challenge that produced no proof, and it is
		// treated exactly like silence. An earlier version returned nil here,
		// reasoning that an agent which refuses the call "answered as itself"
		// — which handed any impostor a one-word bypass of
		// require_agent_proof: answer Unimplemented and never be challenged
		// again. A check that did not complete has not passed.
		return p.unproven(host, "the challenge call failed ("+status.Code(err).String()+
			"): nothing was proved")
	}

	got := firstMD(hdr, authmeta.AgentProofKey)
	if got == "" {
		return p.unproven(host, "this agent does not answer the challenge; it predates agent authentication")
	}
	certDER := leafCertDER(pr.AuthInfo)
	if len(certDER) == 0 {
		// No TLS state to bind against. Nothing can be concluded, in either
		// direction, so do not pretend the agent passed.
		return p.unproven(host, "this connection exposes no server certificate to bind the agent's answer to")
	}
	want := authmeta.ProveAgent(secret, certDER, nonce)
	if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
		return fmt.Errorf("%w: %s answered the challenge, and the answer is wrong — "+
			"either this is not the agent you think it is, or it holds a different secret",
			agenterr.ErrAgentUnproven, host)
	}
	return nil
}

// unproven decides what an agent that proves nothing costs: a refusal when
// the operator asked for one, otherwise a warning they can act on.
func (p *proofCheck) unproven(host, why string) error {
	if p.cfg.RequireAgentProof {
		return fmt.Errorf("%w: %s — %s (require_agent_proof is on; upgrade the agents, "+
			"or turn it off for this context)", agenterr.ErrAgentUnproven, host, why)
	}
	p.mu.Lock()
	p.silent[host] = why
	last, seen := p.warned[host]
	now := time.Now()
	if !seen || now.Sub(last) >= warnEvery {
		p.warned[host] = now
		p.mu.Unlock()
		clientlog.L().Warn("the agent did not prove itself",
			"node", host, "why", why,
			"means", "on a connection whose certificate this client cannot verify, nothing rules out an impostor",
			"fix", "upgrade the agents, then set require_agent_proof: true")
		return nil
	}
	p.mu.Unlock()
	return nil
}

// leafCertDER is the peer's leaf certificate, or nil when the connection
// carries no TLS state (an insecure transport, or a test dialer).
func leafCertDER(ai credentials.AuthInfo) []byte {
	ti, ok := ai.(credentials.TLSInfo)
	if !ok {
		return nil
	}
	return leafOf(ti.State)
}

func leafOf(st tls.ConnectionState) []byte {
	if len(st.PeerCertificates) == 0 {
		return nil
	}
	return st.PeerCertificates[0].Raw
}

// firstMD returns the first metadata value for key, or "".
func firstMD(md metadata.MD, key string) string {
	if vs := md.Get(key); len(vs) > 0 {
		return vs[0]
	}
	return ""
}

// Unproven names the nodes whose agents proved nothing, and why, since this
// Client started. Empty in mTLS mode, and empty under require_agent_proof —
// there such a connection never survived to be reported.
func (p *proofCheck) list() map[string]string {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.silent) == 0 {
		return nil
	}
	out := make(map[string]string, len(p.silent))
	for k, v := range p.silent {
		out[k] = v
	}
	return out
}
