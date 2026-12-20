// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"strings"
	"testing"

	"swarmshell/client/internal/portfwd"
)

// The message has to name the cluster. Since forwards survive a cluster switch,
// the thing holding port 8080 is often something the operator started somewhere
// they are not currently looking — and "address already in use" never says so.
func TestPortConflictNamesTheClusterAndService(t *testing.T) {
	u := &ui{forwards: portfwd.NewRegistry()}
	e := u.forwards.Add("prod", cand("abc123456789", "api", "node-1"), 8080, 80, func() {})
	u.forwards.MarkActive(e.ID, "127.0.0.1:8080")

	msg, clash := u.portConflict(8080)
	if !clash {
		t.Fatal("an active forward on that port must be reported as a conflict")
	}
	for _, want := range []string{"8080", "api", "prod"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q does not mention %q", msg, want)
		}
	}
}

// The tree row carries one marker per forward on that container. The markers
// themselves are portfwd's (Entry.Label); joining them into the row's forward
// column is this package's, and an empty list must contribute nothing at all —
// the column is zero wide on a cluster with no forward open.
func TestForwardMarker(t *testing.T) {
	if got := forwardMarker(nil); got != "" {
		t.Errorf("no forwards should give no marker, got %q", got)
	}

	active := portfwd.Entry{State: portfwd.StateActive, LocalAddr: "127.0.0.1:9090", Remote: 8080}
	starting := portfwd.Entry{State: portfwd.StateStarting, Local: 6000, Remote: 5432}
	failed := portfwd.Entry{State: portfwd.StateFailed, Local: 7070, Remote: 443}

	got := forwardMarker([]portfwd.Entry{active, starting, failed})
	if !strings.HasPrefix(got, "  ") {
		t.Errorf("marker %q must carry its own separator", got)
	}
	for _, want := range []string{"9090→8080", "…→5432", "✗→443"} {
		if !strings.Contains(got, want) {
			t.Errorf("annotation %q missing %q", got, want)
		}
	}
}
