// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package authmeta

import "testing"

const (
	testSecret = "s3cr3t"
	testNonce  = "nonce-1"
)

var testCert = []byte("agent-leaf-certificate-der")

// The two proofs are computed from the same secret and the same certificate.
// If they ever produced the same bytes, an attacker could take the agent's
// answer and present it as a client's credential, or the reverse — so the
// domain separator is not decoration, it is what keeps the two apart.
func TestProveAgent_IsNotTheClientsBinding(t *testing.T) {
	if got := ProveAgent(testSecret, testCert, ""); got == Bind(testSecret, testCert) {
		t.Fatal("the agent's proof and the client's binding must never coincide")
	}
}

// Each input must move the answer, or the proof does not prove what it claims.
func TestProveAgent_BindsToEveryInput(t *testing.T) {
	base := ProveAgent(testSecret, testCert, testNonce)
	for _, tc := range []struct {
		name string
		got  string
	}{
		// A different secret: an impostor who does not hold it cannot answer.
		{"secret", ProveAgent("other", testCert, testNonce)},
		// A different certificate: an impostor cannot relay a real agent's
		// answer onto their own connection.
		{"certificate", ProveAgent(testSecret, []byte("another-cert"), testNonce)},
		// A different nonce: a recorded answer cannot be replayed later.
		{"nonce", ProveAgent(testSecret, testCert, "nonce-2")},
	} {
		if tc.got == base {
			t.Errorf("changing the %s left the proof unchanged", tc.name)
		}
	}
	if ProveAgent(testSecret, testCert, testNonce) != base {
		t.Error("the same inputs must give the same proof")
	}
}

// The nonce is what makes each handshake unique, so two must not collide.
func TestNewNonce_Fresh(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 256; i++ {
		n, err := NewNonce()
		if err != nil {
			t.Fatal(err)
		}
		if n == "" || seen[n] {
			t.Fatalf("nonce %q is empty or repeated after %d draws", n, i)
		}
		seen[n] = true
	}
}
