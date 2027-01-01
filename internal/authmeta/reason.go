// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package authmeta

import (
	"errors"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The reasons an agent attaches to an UNAUTHENTICATED status, as a
// google.rpc.ErrorInfo detail. CONTRACT.md §3.8 forbids a client from branching
// on the message text; before these existed the reference client had to anyway,
// because UNAUTHENTICATED has several causes and nothing on the wire told them
// apart.
//
// They are a wire contract of their own: an agent MUST keep sending a reason it
// has sent before, and a client MUST read an unknown one as "some
// authentication failure" rather than as no reason at all. An agent older than
// this attaches nothing, which is why the reference client still reads the
// message text as a fallback.
const (
	// ErrorDomain scopes the reasons below. ErrorInfo.Reason is unique only
	// within its domain, and an interceptor from elsewhere may attach its own
	// detail to the same status.
	ErrorDomain = "swarmshell.dev"

	// ReasonSecretMissing: no credential at all — typically a client
	// configured for mTLS talking to an agent in shared-secret mode.
	ReasonSecretMissing = "SECRET_MISSING"
	// ReasonSecretInvalid: a credential was sent and does not verify. The
	// binding proof did not match, or the raw secret did not.
	ReasonSecretInvalid = "SECRET_INVALID"
	// ReasonLegacyRefused: the caller sent the RAW secret to an agent started
	// without -allow-legacy-secret.
	ReasonLegacyRefused = "LEGACY_REFUSED"
	// ReasonBindingUnavailable: the caller sent a binding proof, but this agent
	// has no certificate to bind against and cannot check it.
	ReasonBindingUnavailable = "BINDING_UNAVAILABLE"
	// ReasonIdentityUnavailable: mTLS mode, and no identity could be taken from
	// the client certificate (no verified chain, or an empty Common Name).
	ReasonIdentityUnavailable = "IDENTITY_UNAVAILABLE"
)

// Unauthenticated builds the UNAUTHENTICATED status an agent returns: the
// operator-facing message, plus reason as a machine-readable ErrorInfo detail.
//
// If the detail cannot be attached — which needs a marshalling failure of a
// two-string message — the plain status is returned rather than no status at
// all. A client then falls back exactly as it does for an older agent.
func Unauthenticated(reason, msg string) error {
	st := status.New(codes.Unauthenticated, msg)
	with, err := st.WithDetails(&errdetails.ErrorInfo{Reason: reason, Domain: ErrorDomain})
	if err != nil {
		return st.Err()
	}
	return with.Err()
}

// ReasonOf returns the reason an agent attached to err, or "" when there is
// none: err is not a status, carries no ErrorInfo of this domain, or comes from
// an agent that predates the detail.
func ReasonOf(err error) string {
	if err == nil {
		return ""
	}
	var se interface{ GRPCStatus() *status.Status }
	if !errors.As(err, &se) {
		return ""
	}
	for _, d := range se.GRPCStatus().Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok && info.GetDomain() == ErrorDomain {
			return info.GetReason()
		}
	}
	return ""
}
