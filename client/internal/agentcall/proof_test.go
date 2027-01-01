// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package agentcall

import (
	"context"
	"errors"
	"strings"
	"testing"

	"swarmshell/client/internal/agenterr"
	"swarmshell/client/internal/config"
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

	// A restarted agent is a new certificate and a new connection, so it is
	// asked again — which is the point: the old answer would not fit.
	fc.stop("n1")
	a := fc.start(t, "n1")
	cn, err := c.Conn(context.Background(), "n1")
	if err != nil {
		t.Fatal(err)
	}
	cn.Close()
	if n := a.count("Version", 0); n != 1 {
		t.Errorf("the restarted agent was challenged %d times, want 1", n)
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
