// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/rivo/tview"

	"swarmshell/client/internal/clusterread"
	"swarmshell/client/internal/portfwd"
	"swarmshell/client/internal/resolve"
)

// offsetOf is where a marker starts in a rendered row, in columns the terminal
// will actually use — which is what "the same column" has to mean here.
func offsetOf(row, marker string) int {
	i := strings.Index(row, marker)
	if i < 0 {
		return -1
	}
	return tview.TaggedStringWidth(row[:i])
}

func rowCols(svcs []resolve.Service) svcColumns {
	var c svcColumns
	c.growTo(serviceWidths(svcs))
	return c
}

// The readings are read DOWN the screen. A service that is busy on memory and
// idle on CPU used to print its lone "mem" figure exactly where every other
// row carried its CPU figure.
func TestMemoryReadingKeepsItsColumnWithoutACPUReading(t *testing.T) {
	svcs := []resolve.Service{{Name: "web", Mode: "replicated", Image: "nginx:1.27"}}
	cols := rowCols(svcs)

	both := serviceRow(svcs[0], cols, "",
		usageBadge(containerUsage{CPUReady: true, CPURatio: 0.93, MemRatio: 0.91}), "")
	memOnly := serviceRow(svcs[0], cols, "",
		usageBadge(containerUsage{CPUReady: true, CPURatio: 0.05, MemRatio: 0.88}), "")

	want, got := offsetOf(both, "mem "), offsetOf(memOnly, "mem ")
	if want < 0 || got < 0 {
		t.Fatalf("no memory reading rendered: both=%q memOnly=%q", both, memOnly)
	}
	if got != want {
		t.Errorf("memory reading at column %d without a CPU reading, %d with one\n both:    %q\n memOnly: %q",
			got, want, both, memOnly)
	}
}

// Ports are an operator's choice, not a property of the row's shape: whether a
// service publishes one must not move the readings of the rows around it.
func TestReadingsAlignWhetherOrNotAServicePublishesPorts(t *testing.T) {
	svcs := []resolve.Service{
		{Name: "web", Mode: "replicated", Image: "nginx:1.27", Ports: "*:80->80/tcp"},
		{Name: "job", Mode: "replicated", Image: "nginx:1.27"},
	}
	cols := rowCols(svcs)
	badge := usageBadge(containerUsage{CPUReady: true, CPURatio: 0.93, MemRatio: 0.91})

	withPorts := serviceRow(svcs[0], cols, "", badge, "")
	without := serviceRow(svcs[1], cols, "", badge, "")
	if a, b := offsetOf(withPorts, "cpu "), offsetOf(without, "cpu "); a != b || a < 0 {
		t.Errorf("CPU reading at column %d with ports, %d without\n with:    %q\n without: %q",
			a, b, withPorts, without)
	}
}

// A service turning unhealthy must not shove the numbers behind it sideways.
func TestHealthMarkerDoesNotMoveTheReadings(t *testing.T) {
	svcs := []resolve.Service{{Name: "web", Mode: "replicated", Image: "nginx:1.27"}}
	cols := rowCols(svcs)
	sick := strings.TrimSpace(healthBadge(clusterread.ServiceHealth{Unhealthy: 2}))
	cols.growTo(svcColumns{health: tview.TaggedStringWidth(sick)})
	badge := usageBadge(containerUsage{CPUReady: true, CPURatio: 0.93, MemRatio: 0.91})

	healthy := serviceRow(svcs[0], cols, "", badge, "")
	unhealthy := serviceRow(svcs[0], cols, sick, badge, "")
	if a, b := offsetOf(healthy, "cpu "), offsetOf(unhealthy, "cpu "); a != b || a < 0 {
		t.Errorf("CPU reading at column %d when healthy, %d when not\n healthy:   %q\n unhealthy: %q",
			a, b, healthy, unhealthy)
	}
	if !strings.Contains(unhealthy, "2 unhealthy") {
		t.Errorf("row = %q, want the health marker shown", unhealthy)
	}
}

// The marker still has to appear on a reading that lands before the column has
// been measured; it is padded once the width is known, never dropped.
func TestHealthMarkerShowsBeforeItsColumnIsMeasured(t *testing.T) {
	svcs := []resolve.Service{{Name: "web", Mode: "replicated", Image: "nginx:1.27"}}
	sick := strings.TrimSpace(healthBadge(clusterread.ServiceHealth{Starting: 1}))
	row := serviceRow(svcs[0], rowCols(svcs), sick, "", "")
	if !strings.Contains(row, "1 starting") {
		t.Errorf("row = %q, want the health marker shown with a zero-width column", row)
	}
}

func TestTheServiceRowNoLongerCarriesImageOrPorts(t *testing.T) {
	s := resolve.Service{Name: "web", Mode: "replicated", Running: 1, Desired: 1,
		Image: "nginx:1.27", Ports: "*:80->80/tcp"}
	row := serviceRow(s, serviceWidths([]resolve.Service{s}), "", "", "")
	for _, gone := range []string{"nginx", "80->80"} {
		if strings.Contains(row, gone) {
			t.Errorf("row = %q, still carries %q", row, gone)
		}
	}
	if !strings.Contains(row, "web") || !strings.Contains(row, "1/1") {
		t.Errorf("row = %q, want the name and the count", row)
	}
}

// The reason the whole change exists: the longest reference in the cluster no
// longer sets the width of a row that does not show it.
func TestOneLongImageNoLongerWidensTheList(t *testing.T) {
	short := resolve.Service{Name: "web", Mode: "replicated", Running: 1, Desired: 1, Image: "nginx:1.27"}
	long := resolve.Service{Name: "adm", Mode: "replicated", Running: 1, Desired: 1,
		Image: "registry.logle.io/internal-tools/cloud-prices-idealo/admin:c0996582"}
	alone := serviceRow(short, serviceWidths([]resolve.Service{short}), "", "", "")
	beside := serviceRow(short, serviceWidths([]resolve.Service{short, long}), "", "", "")
	if alone != beside {
		t.Errorf("a long image elsewhere changed this row:\n alone: %q\nbeside: %q", alone, beside)
	}
}

// The uptime is the last field of a leaf label and used to be unpadded, so
// every leaf's usage cells started at a different column. "3d" and "17h 4m"
// are different widths and the cells behind them moved with them.
func TestLeafLabels_UptimeIsAColumn(t *testing.T) {
	for _, withSlot := range []bool{false, true} {
		slot := 0
		if withSlot {
			slot = 2
		}
		cands := []resolve.Candidate{
			{ContainerID: "aaaaaaaaaaaa1", NodeName: "n1", Slot: slot, Uptime: 3 * 24 * time.Hour},
			{ContainerID: "bbbbbbbbbbbb2", NodeName: "n1", Slot: slot, Uptime: 17*time.Hour + 4*time.Minute},
		}
		w := leafColumnsOf(cands)
		a, b := w.label(cands[0]), w.label(cands[1])
		if wa, wb := tview.TaggedStringWidth(a), tview.TaggedStringWidth(b); wa != wb {
			t.Errorf("slot=%v: labels are %d and %d wide, so the badge after them moves:\n%q\n%q", withSlot, wa, wb, a, b)
		}
		badge := usageBadge(containerUsage{CPUReady: true, CPURatio: 0.5})
		if oa, ob := offsetOf(a+badge, badge), offsetOf(b+badge, badge); oa != ob {
			t.Errorf("slot=%v: badge starts at %d and %d", withSlot, oa, ob)
		}
	}
}

// The uptime was padded, but the two things drawn between it and the readings
// were not: the port-forward annotation and the health marker. A leaf that is
// "◌ starting", "✖ unhealthy" or has a forward open put its cpu and mem cells
// 12-13 columns right of its siblings' — during a rolling update, which is
// exactly when an operator expands a service to read them.
func TestLeafRows_TheMarkersAreColumnsToo(t *testing.T) {
	cands := []resolve.Candidate{
		{ContainerID: "aaaaaaaaaaaa1", NodeName: "n1", Slot: 1, Uptime: 3 * 24 * time.Hour},
		{ContainerID: "bbbbbbbbbbbb2", NodeName: "n1", Slot: 2, Uptime: 17*time.Hour + 4*time.Minute},
		{ContainerID: "cccccccccccc3", NodeName: "n1", Slot: 3, Uptime: time.Hour},
	}
	fwd := forwardMarker([]portfwd.Entry{{State: portfwd.StateActive, LocalAddr: "127.0.0.1:9090", Remote: 8080}})
	marks := []struct{ fwd, health string }{
		{"", ""},
		{"", containerHealthBadge(clusterread.HealthUnhealthy)},
		{fwd, containerHealthBadge(clusterread.HealthStarting)},
	}
	w := leafColumnsOf(cands)
	for _, m := range marks {
		w.growMarkers(m.fwd, m.health)
	}

	u := containerUsage{CPUReady: true, CPURatio: 0.5}
	badge := usageBadge(u)
	want := -1
	for i, m := range marks {
		row := w.row(w.label(cands[i]), m.fwd, m.health, u)
		at := offsetOf(row, badge)
		if at < 0 {
			t.Fatalf("row %q carries no usage cells", row)
		}
		if want < 0 {
			want = at
			continue
		}
		if at != want {
			t.Errorf("the readings start at column %d on a row with %q%q and at %d on the plain row:\n%q", at, m.fwd, m.health, want, row)
		}
	}
	// And a cluster with neither marker pays nothing for the two columns.
	plain := leafColumnsOf(cands)
	if got, bare := plain.row(plain.label(cands[0]), "", "", u), plain.label(cands[0])+badge; got != bare {
		t.Errorf("row with no markers = %q, want exactly the label and the cells %q", got, bare)
	}
}
