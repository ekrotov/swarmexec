// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"crypto/subtle"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"

	"swarmshell/internal/authmeta"
)

// firstMD returns the first metadata value for key, or "".
func firstMD(md metadata.MD, key string) string {
	if vs := md.Get(key); len(vs) > 0 {
		return vs[0]
	}
	return ""
}

// SecretAuth verifies the shared secret on every RPC.
//
// It accepts two forms. The current one is a proof bound to this connection's
// server certificate (authmeta.Bind): the secret itself never crosses the wire,
// so an on-path attacker who terminates an unverified TLS connection captures
// nothing that works against a real agent. The legacy form is the raw secret,
// which an agent accepts only while AllowLegacy is set — every acceptance is
// logged, because it means some client is still handing the credential to
// whatever answers.
type SecretAuth struct {
	Secret string
	// CertDER is this server's leaf certificate, the value a client's proof is
	// computed over. Without it only the legacy form can be verified.
	CertDER []byte
	// AllowLegacy accepts the raw secret from clients that predate binding.
	AllowLegacy bool
	Log         *slog.Logger
	// Metrics counts failed authentications; nil counts nothing.
	Metrics Metrics

	warnedLegacy atomic.Bool

	failMu sync.Mutex
	fails  map[failKey]*failState
	now    func() time.Time // tests; nil is time.Now
}

// Reasons of a failed authentication, the label of swarmexec_auth_failures_total.
// The metric label and log value for a failed authentication. These are NOT
// the wire reasons a client reads (authmeta.Reason*): they are older, they are
// in an operator's dashboards and alert rules, and renaming them there would
// cost more than the symmetry is worth.
const (
	failMissing      = "missing"        // no credential at all
	failInvalid      = "invalid"        // a credential that does not verify
	failLegacyRefuse = "legacy_refused" // the raw secret, which this agent does not accept
)

// failLogInterval is how often a failure is logged per peer host and reason.
// Counting is not throttled; only the log line is, so a brute-force run is one
// line a minute carrying how many attempts it was.
const failLogInterval = time.Minute

// maxFailKeys bounds the throttle table against a flood from many addresses.
const maxFailKeys = 4096

type failKey struct{ host, reason string }

type failState struct {
	last       time.Time
	suppressed int
}

// fail counts and (throttled) logs a failed authentication and returns the
// Unauthenticated error for it. A credential-less call from the loopback
// address is the agent's own health probe (every 10 s, on purpose without
// credentials) and is neither counted nor logged; any other failure from
// loopback still is. The first failure from a host is always logged.
func (a *SecretAuth) fail(ctx context.Context, reason, wireReason, msg string) error {
	host := peerHost(ctx)
	if !(reason == failMissing && isLoopback(host)) {
		if a.Metrics != nil {
			a.Metrics.AuthFailed(reason)
		}
		a.logFailure(host, reason)
	}
	return authmeta.Unauthenticated(wireReason, msg)
}

func (a *SecretAuth) logFailure(host, reason string) {
	if a.Log == nil {
		return
	}
	now := time.Now
	if a.now != nil {
		now = a.now
	}
	a.failMu.Lock()
	k := failKey{host, reason}
	st := a.fails[k]
	t := now()
	if st != nil && t.Sub(st.last) < failLogInterval {
		st.suppressed++
		a.failMu.Unlock()
		return
	}
	held := 0
	if st != nil {
		held = st.suppressed
	}
	if a.fails == nil || len(a.fails) >= maxFailKeys {
		a.fails = map[failKey]*failState{}
	}
	a.fails[k] = &failState{last: t}
	a.failMu.Unlock()
	// The credential presented is never part of the line.
	a.Log.Warn("authentication failed", "peer", host, "reason", reason, "suppressed_since_last", held)
}

// peerHost is the host part of the peer address, "" when unknown.
func peerHost(ctx context.Context) string {
	p, ok := peer.FromContext(ctx)
	if !ok || p.Addr == nil {
		return ""
	}
	if h, _, err := net.SplitHostPort(p.Addr.String()); err == nil {
		return h
	}
	return p.Addr.String()
}

func isLoopback(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// check verifies the incoming credentials in constant time.
func (a *SecretAuth) check(ctx context.Context) error {
	md, _ := metadata.FromIncomingContext(ctx)

	if proof := firstMD(md, authmeta.BindingKey); proof != "" {
		if len(a.CertDER) == 0 {
			return a.fail(ctx, failInvalid, authmeta.ReasonBindingUnavailable,
				"connection-bound authentication is unavailable on this agent")
		}
		want := authmeta.Bind(a.Secret, a.CertDER)
		if subtle.ConstantTimeCompare([]byte(proof), []byte(want)) != 1 {
			return a.fail(ctx, failInvalid, authmeta.ReasonSecretInvalid, "invalid agent secret")
		}
		return nil
	}

	if raw := firstMD(md, authmeta.SecretKey); raw != "" {
		if !a.AllowLegacy {
			return a.fail(ctx, failLegacyRefuse, authmeta.ReasonLegacyRefused,
				"this client sends the raw shared secret, which this agent no longer accepts; "+
					"upgrade the client, or start the agent with -allow-legacy-secret")
		}
		if subtle.ConstantTimeCompare([]byte(raw), []byte(a.Secret)) != 1 {
			return a.fail(ctx, failInvalid, authmeta.ReasonSecretInvalid, "invalid agent secret")
		}
		// Once per agent lifetime: a line per RPC would bury it, and the fact
		// being reported is a standing condition, not an event.
		if a.Log != nil && a.warnedLegacy.CompareAndSwap(false, true) {
			a.Log.Warn("accepted a RAW shared secret from a legacy client",
				"why", "the credential travelled on the wire and can be captured on an unverified connection",
				"fix", "upgrade the clients, then drop -allow-legacy-secret")
		}
		return nil
	}

	return a.fail(ctx, failMissing, authmeta.ReasonSecretMissing, "missing agent secret")
}

// proof answers the client's challenge, or returns nil when there is nothing
// to answer with: no challenge was sent (a client that predates this, or one
// authenticating with a certificate), or this agent has no leaf certificate to
// bind the answer to.
//
// The answer goes out on a call that has already authenticated. That ordering
// matters: an unauthenticated caller must not be able to make the agent emit
// HMACs over certificates and nonces of its choosing.
func (a *SecretAuth) proof(ctx context.Context) metadata.MD {
	if a.Secret == "" || len(a.CertDER) == 0 {
		return nil
	}
	md, _ := metadata.FromIncomingContext(ctx)
	nonce := firstMD(md, authmeta.NonceKey)
	if nonce == "" {
		return nil
	}
	return metadata.Pairs(authmeta.AgentProofKey, authmeta.ProveAgent(a.Secret, a.CertDER, nonce))
}

// UnaryInterceptor rejects unary RPCs without valid credentials.
func (a *SecretAuth) UnaryInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if err := a.check(ctx); err != nil {
			return nil, err
		}
		if md := a.proof(ctx); md != nil {
			// Ignored on purpose: a header the transport would not take is a
			// broken connection, which the call itself is about to report.
			_ = grpc.SetHeader(ctx, md)
		}
		return handler(ctx, req)
	}
}

// StreamInterceptor rejects streaming RPCs without valid credentials.
func (a *SecretAuth) StreamInterceptor() grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		ctx := ss.Context()
		if err := a.check(ctx); err != nil {
			return err
		}
		if md := a.proof(ctx); md != nil {
			_ = ss.SetHeader(md)
		}
		return handler(srv, ss)
	}
}

// identityFromContextLenient resolves the operator identity for audit without
// requiring a client certificate: it prefers the verified client-cert CN, then
// a client-supplied operator header, and falls back to "anonymous". Used in
// self-signed / shared-secret mode where a client cert may be absent.
func identityFromContextLenient(ctx context.Context) (string, error) {
	if id, err := identityFromPeer(ctx); err == nil && id != "" {
		return id, nil
	}
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if op := firstMD(md, authmeta.OperatorKey); op != "" {
			return op, nil
		}
	}
	return "anonymous", nil
}
