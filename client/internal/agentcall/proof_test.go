// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package agentcall

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"swarmshell/client/internal/agenterr"
	"swarmshell/client/internal/config"
	"swarmshell/internal/pb"
)

// The check runs where connections are made, so these tests go through the
// Client: what they assert is not that a function computes an HMAC, but that
// an agent which cannot prove itself never gets used.

// The case the feature exists for. The operator's config says 127.0.0.1-ish
// self-signed — nothing verifies the certificate — and the thing answering is
// not the agent. It holds no secret, so there is no answer it can compute.
func TestClient_ImpostorNeverGetsACall(t *testing.T) {
	fc := newFakeCluster(t, "n1")
	fc.agents["n1"].proveWith = "not-the-cluster-secret"

	c := New(fc.cfg)
	defer c.Close()

	_, err := c.Conn(context.Background(), "n1")
	if !errors.Is(err, agenterr.ErrAgentUnproven) {
		t.Fatalf("want ErrAgentUnproven, got %v", err)
	}
	// And the impostor saw only the challenge itself — no payload call.
	if n := fc.agents["n1"].count("Version", 0); n != 1 {
		t.Errorf("the impostor served %d calls; it must see the challenge and nothing more", n)
	}
}

// A wrong answer is refused even with enforcement off: require_agent_proof
// governs SILENCE (an agent too old to answer), not a lie.
func TestClient_WrongAnswerIsRefusedEvenUnenforced(t *testing.T) {
	fc := newFakeCluster(t, "n1")
	fc.agents["n1"].proveWith = "wrong"
	fc.cfg.RequireAgentProof = false

	c := New(fc.cfg)
	defer c.Close()
	if _, err := c.Conn(context.Background(), "n1"); !errors.Is(err, agenterr.ErrAgentUnproven) {
		t.Fatalf("want ErrAgentUnproven, got %v", err)
	}
}

// A genuine agent is reached, with enforcement on — the configuration an
// operator ends up with once a cluster is current.
func TestClient_RealAgentPassesUnderEnforcement(t *testing.T) {
	fc := newFakeCluster(t, "n1")
	fc.cfg.RequireAgentProof = true

	c := New(fc.cfg)
	defer c.Close()
	cn, err := c.Conn(context.Background(), "n1")
	if err != nil {
		t.Fatalf("a genuine agent was refused: %v", err)
	}
	cn.Close()
}

// The mixed-fleet case: an agent that predates the proof says nothing. With
// enforcement off it is used, with enforcement on it is refused, and the
// refusal says which context to change.
func TestClient_OldAgentFollowsThePolicy(t *testing.T) {
	fc := newFakeCluster(t, "n1")
	fc.agents["n1"].silent = true

	c := New(fc.cfg)
	cn, err := c.Conn(context.Background(), "n1")
	if err != nil {
		t.Fatalf("enforcement is off: an old agent must still be reachable, got %v", err)
	}
	cn.Close()
	c.Close()

	fc.cfg.RequireAgentProof = true
	strict := New(fc.cfg)
	defer strict.Close()
	_, err = strict.Conn(context.Background(), "n1")
	if !errors.Is(err, agenterr.ErrAgentUnproven) {
		t.Fatalf("want ErrAgentUnproven, got %v", err)
	}
	if !strings.Contains(err.Error(), "require_agent_proof") {
		t.Errorf("the refusal must name the setting that caused it: %v", err)
	}
}

// The challenge is per connection, not per call: a pooled connection is not
// re-challenged, and a fresh dial is.
func TestClient_ChallengedOncePerConnection(t *testing.T) {
	fc := newFakeCluster(t, "n1")
	c := New(fc.cfg)
	defer c.Close()

	for i := 0; i < 3; i++ {
		cn, err := c.Conn(context.Background(), "n1")
		if err != nil {
			t.Fatal(err)
		}
		cn.Close()
	}
	if n := fc.agents["n1"].count("Version", 0); n != 1 {
		t.Errorf("challenges = %d, want 1: a pooled connection is already proven", n)
	}

	// A restarted agent is a new certificate, so it has to be asked again —
	// the old answer was computed over a certificate that is gone.
	//
	// Getting there takes a retry, and not because of the challenge: the pool
	// hands out a connection gRPC still reports READY, and gRPC does not learn
	// that a transport died until it tries to use it. So the first acquisition
	// after a restart may return the stale connection, whose call then fails
	// and retires it. That is the pool's pre-existing behaviour and what the
	// certificate pin makes safe — a reconnect to a different certificate
	// cannot succeed — but it means "acquire once and count" is a race. Loop
	// until a call gets through, then count.
	fc.stop("n1")
	a := fc.start(t, "n1")

	deadline := time.Now().Add(10 * time.Second)
	var reached bool
	for !reached && time.Now().Before(deadline) {
		cn, err := c.Conn(context.Background(), "n1")
		if err != nil {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, callErr := cn.Agent().Version(ctx, &pb.VersionRequest{})
		cancel()
		cn.done(callErr)
		reached = callErr == nil
		if !reached {
			time.Sleep(50 * time.Millisecond)
		}
	}
	if !reached {
		t.Fatal("never reached the restarted agent")
	}
	// Two calls on the new connection: the challenge that proved it, and the
	// one the loop made. Not three — the connection is challenged once, not
	// once per acquisition.
	if n := a.count("Version", 0); n != 2 {
		t.Errorf("the restarted agent served %d Version calls, want 2 (one challenge, one call)", n)
	}
}

// mTLS mode installs no challenge: there the certificate was verified against
// a CA during the handshake, which settles the same question earlier and with
// a stronger guarantee.
func TestNewProofCheck_OnlyInSecretMode(t *testing.T) {
	if pc := newProofCheck(config.Config{CA: "/ca.pem", Cert: "/c.pem", Key: "/k.pem"}); pc != nil {
		t.Error("mTLS mode must not install the shared-secret challenge")
	}
	if pc := newProofCheck(config.Config{AgentSecret: "s"}); pc == nil {
		t.Error("secret mode must install the challenge")
	}
	var nilCheck *proofCheck
	if err := nilCheck.run(context.Background(), nil, "n1"); err != nil {
		t.Errorf("a nil check must be the no-op, got %v", err)
	}
}

// The bypass an earlier version had: a challenge that fails with anything but
// Unauthenticated was treated as "not our problem" and let through, so an
// impostor needed only to answer Unimplemented to never be challenged again.
// A check that did not complete has not passed.
func TestClient_FailedChallengeIsNotAPass(t *testing.T) {
	fc := newFakeCluster(t, "n1")
	// An agent that refuses the challenge itself. Unimplemented is the
	// cheapest answer for something that is not an agent at all.
	fc.agents["n1"].setUnimplemented("Version")
	fc.cfg.RequireAgentProof = true

	c := New(fc.cfg)
	defer c.Close()
	_, err := c.Conn(context.Background(), "n1")
	if !errors.Is(err, agenterr.ErrAgentUnproven) {
		t.Fatalf("want ErrAgentUnproven, got %v", err)
	}
	if !strings.Contains(err.Error(), "Unimplemented") {
		t.Errorf("the refusal should name what the agent answered: %v", err)
	}
}

// Unenforced, the same failure is recorded rather than fatal — so `doctor`
// reports it — and the connection is still usable, because the caller's own
// call is about to report whatever is actually wrong with it.
func TestClient_FailedChallengeIsRecordedWhenUnenforced(t *testing.T) {
	fc := newFakeCluster(t, "n1")
	fc.agents["n1"].setUnimplemented("Version")

	c := New(fc.cfg)
	defer c.Close()
	cn, err := c.Conn(context.Background(), "n1")
	if err != nil {
		t.Fatalf("unenforced, the connection must still be handed out: %v", err)
	}
	cn.Close()
	if why := c.UnprovenAgents()["n1"]; why == "" {
		t.Error("a failed challenge must be reportable, not silently forgotten")
	}
}

// A client that cannot read its own secret cannot challenge anyone. Under
// enforcement that is a refusal, not a pass.
func TestProofCheck_UnreadableSecretRefusesUnderEnforcement(t *testing.T) {
	cfg := config.Config{AgentSecretFile: "/nonexistent/secret", RequireAgentProof: true}
	err := newProofCheck(cfg).run(context.Background(), nil, "n1")
	if !errors.Is(err, agenterr.ErrAgentUnproven) {
		t.Fatalf("want ErrAgentUnproven, got %v", err)
	}
}

// The challenge proves the agent on the connection it ran over. gRPC rebuilds
// a dropped transport by itself, so without more the proof would outlive the
// thing it was about: the connection could come back against a peer that was
// never challenged, and the client would keep using it.
//
// dial pins the certificate for the life of the connection, so it cannot.
// Here the agent restarts on the same address with a fresh certificate — what
// a real self-signed agent does, and what an impostor taking over the address
// looks like. The client cannot tell them apart, and must not carry the old
// proof over to either.
func TestClient_HeldConnectionCannotChangeCertificate(t *testing.T) {
	fc := newFakeCluster(t, "n1")
	c := New(fc.cfg)
	defer c.Close()

	cn, err := c.Conn(context.Background(), "n1")
	if err != nil {
		t.Fatal(err)
	}
	first := fc.agents["n1"]

	// Same address, new certificate.
	fc.stop("n1")
	second := fc.start(t, "n1")
	if bytes.Equal(first.cert.Certificate[0], second.cert.Certificate[0]) {
		t.Fatal("the fixture is wrong: the restarted agent must present a new certificate")
	}

	// The held connection must not come back against the new certificate. Give
	// gRPC room to try reconnecting; every attempt has to fail the pin.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		_, err = cn.Agent().Version(ctx, &pb.VersionRequest{})
		cancel()
		if err == nil {
			t.Fatal("the held connection reached an agent it never challenged")
		}
		time.Sleep(50 * time.Millisecond)
	}
	cn.done(err) // a transport failure retires it
	if n := second.count("Version", 0); n != 0 {
		t.Errorf("the restarted agent served %d calls on the old connection; want 0", n)
	}

	// The next acquisition dials afresh and challenges the new certificate,
	// so a restarted agent costs a dial, not an outage.
	fresh, err := c.Conn(context.Background(), "n1")
	if err != nil {
		t.Fatalf("a fresh connection to the restarted agent failed: %v", err)
	}
	fresh.Close()
	if n := second.count("Version", 0); n != 1 {
		t.Errorf("the new certificate was challenged %d times, want 1", n)
	}
}
