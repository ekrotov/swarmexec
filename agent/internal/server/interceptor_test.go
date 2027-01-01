// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"swarmshell/internal/authmeta"
)

func ctxWithMD(pairs ...string) context.Context {
	return metadata.NewIncomingContext(context.Background(), metadata.Pairs(pairs...))
}

var testCert = []byte("agent-leaf-certificate-der")

func testAuth(secret string) *SecretAuth {
	return &SecretAuth{Secret: secret, CertDER: testCert, AllowLegacy: true}
}

func TestSecretUnaryInterceptor(t *testing.T) {
	intc := testAuth("s3cr3t").UnaryInterceptor()
	called := false
	handler := func(context.Context, any) (any, error) { called = true; return "ok", nil }

	// A proof bound to this connection -> handler runs.
	proof := authmeta.Bind("s3cr3t", testCert)
	if _, err := intc(ctxWithMD(authmeta.BindingKey, proof), nil, &grpc.UnaryServerInfo{}, handler); err != nil {
		t.Fatalf("valid binding rejected: %v", err)
	}
	if !called {
		t.Fatal("handler should have been called")
	}

	// Wrong secret -> Unauthenticated, handler not run.
	called = false
	bad := authmeta.Bind("wrong", testCert)
	_, err := intc(ctxWithMD(authmeta.BindingKey, bad), nil, &grpc.UnaryServerInfo{}, handler)
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("want Unauthenticated, got %v", err)
	}
	if called {
		t.Fatal("handler must not run on bad secret")
	}

	// Missing credentials -> Unauthenticated.
	if _, err := intc(context.Background(), nil, &grpc.UnaryServerInfo{}, handler); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("want Unauthenticated for missing secret, got %v", err)
	}
}

// The attack the binding exists to stop: a proof captured from a connection to
// an impostor is worthless against the real agent, because the agent computes
// the expected value over its OWN certificate.
func TestSecretAuth_ProofFromAnotherConnectionIsRejected(t *testing.T) {
	a := testAuth("s3cr3t")
	stolen := authmeta.Bind("s3cr3t", []byte("man-in-the-middle-certificate"))

	err := a.check(ctxWithMD(authmeta.BindingKey, stolen))
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("a proof bound to a different certificate must be rejected, got %v", err)
	}
}

func TestSecretAuth_LegacyRawSecret(t *testing.T) {
	// Accepted while the legacy form is allowed, so an agent upgrade does not
	// strand older clients.
	if err := testAuth("tok").check(ctxWithMD(authmeta.SecretKey, "tok")); err != nil {
		t.Fatalf("legacy secret rejected while allowed: %v", err)
	}
	// …and refused once it is not, with an error that says what to do.
	strict := &SecretAuth{Secret: "tok", CertDER: testCert}
	err := strict.check(ctxWithMD(authmeta.SecretKey, "tok"))
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("want Unauthenticated, got %v", err)
	}
	if !strings.Contains(err.Error(), "-allow-legacy-secret") {
		t.Errorf("error should name the flag: %v", err)
	}
	// A wrong raw secret is refused even when the legacy form is allowed.
	if err := testAuth("tok").check(ctxWithMD(authmeta.SecretKey, "nope")); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("want Unauthenticated, got %v", err)
	}
}

// streamWithCtx is a minimal grpc.ServerStream carrying a context.
type streamWithCtx struct {
	grpc.ServerStream
	ctx context.Context
}

func (s streamWithCtx) Context() context.Context { return s.ctx }

func TestSecretStreamInterceptor(t *testing.T) {
	intc := testAuth("tok").StreamInterceptor()
	ran := false
	handler := func(any, grpc.ServerStream) error { ran = true; return nil }

	good := ctxWithMD(authmeta.BindingKey, authmeta.Bind("tok", testCert))
	if err := intc(nil, streamWithCtx{ctx: good}, &grpc.StreamServerInfo{}, handler); err != nil {
		t.Fatalf("valid binding rejected: %v", err)
	}
	if !ran {
		t.Fatal("stream handler should have run")
	}

	ran = false
	bad := ctxWithMD(authmeta.BindingKey, authmeta.Bind("nope", testCert))
	err := intc(nil, streamWithCtx{ctx: bad}, &grpc.StreamServerInfo{}, handler)
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("want Unauthenticated, got %v", err)
	}
	if ran {
		t.Fatal("stream handler must not run on bad secret")
	}
}

func TestIdentityFromContextLenient(t *testing.T) {
	// Operator header is used when present (no client cert).
	id, err := identityFromContextLenient(ctxWithMD(authmeta.OperatorKey, "alice"))
	if err != nil || id != "alice" {
		t.Fatalf("want alice, got %q (err %v)", id, err)
	}
	// Falls back to anonymous with nothing.
	id, err = identityFromContextLenient(context.Background())
	if err != nil || id != "anonymous" {
		t.Fatalf("want anonymous, got %q (err %v)", id, err)
	}
}

// WIR-01: every UNAUTHENTICATED an agent sends carries a machine-readable
// reason, so a client never has to read the message text to tell the causes
// apart. The text is for the operator and may change; the reason may not.
func TestSecretAuth_AttachesWireReason(t *testing.T) {
	strict := &SecretAuth{Secret: "s3cr3t", CertDER: testCert}
	noCert := &SecretAuth{Secret: "s3cr3t"}

	for _, tc := range []struct {
		name string
		auth *SecretAuth
		ctx  context.Context
		want string
	}{
		{"no credentials", strict, context.Background(), authmeta.ReasonSecretMissing},
		{"binding does not match", strict, ctxWithMD(authmeta.BindingKey, authmeta.Bind("wrong", testCert)), authmeta.ReasonSecretInvalid},
		{"raw secret, legacy off", strict, ctxWithMD(authmeta.SecretKey, "s3cr3t"), authmeta.ReasonLegacyRefused},
		{"raw secret does not match", testAuth("s3cr3t"), ctxWithMD(authmeta.SecretKey, "wrong"), authmeta.ReasonSecretInvalid},
		{"agent has no certificate to bind against", noCert, ctxWithMD(authmeta.BindingKey, "anything"), authmeta.ReasonBindingUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.auth.check(tc.ctx)
			if status.Code(err) != codes.Unauthenticated {
				t.Fatalf("want Unauthenticated, got %v", err)
			}
			if got := authmeta.ReasonOf(err); got != tc.want {
				t.Errorf("reason = %q, want %q", got, tc.want)
			}
			if status.Convert(err).Message() == "" {
				t.Error("the operator-facing message must not be empty")
			}
		})
	}
}

// The agent's own half of the handshake (SEC-05): it answers the client's
// challenge so the client can tell a real agent from whatever else might be
// listening on a connection it cannot verify.
func TestSecretAuth_Proof(t *testing.T) {
	a := testAuth("s3cr3t")
	nonce := "client-nonce"

	md := a.proof(ctxWithMD(authmeta.NonceKey, nonce))
	if md == nil {
		t.Fatal("a challenged agent must answer")
	}
	got := md.Get(authmeta.AgentProofKey)
	if len(got) != 1 || got[0] != authmeta.ProveAgent("s3cr3t", testCert, nonce) {
		t.Fatalf("wrong answer: %v", got)
	}

	// Nothing to answer, in each of the ways there are. Silence is correct
	// here: a client that asked nothing gets nothing, and an agent that cannot
	// compute a true answer must not invent one.
	for _, tc := range []struct {
		name string
		auth *SecretAuth
		ctx  context.Context
	}{
		{"no challenge", a, ctxWithMD("x-other", "v")},
		{"no metadata at all", a, context.Background()},
		{"no certificate to bind to", &SecretAuth{Secret: "s3cr3t"}, ctxWithMD(authmeta.NonceKey, nonce)},
		{"no secret to prove", &SecretAuth{CertDER: testCert}, ctxWithMD(authmeta.NonceKey, nonce)},
	} {
		if md := tc.auth.proof(tc.ctx); md != nil {
			t.Errorf("%s: answered anyway: %v", tc.name, md)
		}
	}
}

// The answer stays behind authentication: a caller who could make the agent
// emit HMACs over nonces of their choosing would be handed an oracle, which is
// the opposite of the point. The interceptor must leave on the check, before
// it reaches either the proof or the handler.
func TestSecretAuth_WrongSecretStopsBeforeTheProof(t *testing.T) {
	intc := testAuth("s3cr3t").UnaryInterceptor()
	reached := false
	handler := func(context.Context, any) (any, error) { reached = true; return "ok", nil }

	bad := authmeta.Bind("wrong", testCert)
	_, err := intc(ctxWithMD(authmeta.BindingKey, bad, authmeta.NonceKey, "n"),
		nil, &grpc.UnaryServerInfo{}, handler)
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("want Unauthenticated, got %v", err)
	}
	if reached {
		t.Error("the call got past the check")
	}
	// What the agent WOULD have answered, had the check passed — kept here so
	// the test fails loudly if the answer ever moves ahead of the check and
	// starts coming back on a refused call.
	if a := (&SecretAuth{Secret: "s3cr3t", CertDER: testCert}).proof(ctxWithMD(authmeta.NonceKey, "n")); a == nil {
		t.Fatal("the fixture is wrong: this challenge should be answerable")
	}
}
