// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/rivo/tview"

	"swarmshell/client/internal/clusterread"
	"swarmshell/client/internal/resolve"
)

// usageAlignTab is a tree with every service expanded, drawn wide enough that
// nothing is clipped, so the rows are read as the operator sees them.
func usageAlignTab(t *testing.T, stacked bool, svcs []resolve.Service, cands []resolve.Candidate, usage map[string]containerUsage) (*treeTab, []string) {
	t.Helper()
	if stacked {
		for i := range svcs {
			svcs[i].Stack = "shop"
		}
	}
	u := treeUI("cs", svcs, cands)
	u.usage = usage
	tt := u.treeTab()
	tt.render()
	for _, s := range svcs {
		n := svcNodeNamed(t, tt, s.Name)
		n.SetExpanded(true)
		tt.markService(n)
	}
	return tt, drawPrimitive(t, tt.tree, 220, 40)
}

// screenCol is the column the usage cells start at in a drawn row: the first
// "cpu", read in columns, not bytes.
func screenCol(row string) int { return offsetOf(row, "cpu") }

// The cells are read DOWN the screen across both row types: a service's
// worst-replica figure and the leaf under it hold the same kind of number, and
// the eye goes from one to the other. They used to start 2 to 20 columns
// apart, by whatever the node names and service names happened to be.
func TestUsageCellsOfServiceRowsAndLeavesShareAColumn(t *testing.T) {
	long := "a-rather-long-node-name"
	for _, tc := range []struct {
		name  string
		svcs  []resolve.Service
		cands []resolve.Candidate
	}{
		{"short services, long node names",
			[]resolve.Service{{Name: "web", Mode: "replicated", Running: 1, Desired: 1}, {Name: "db", Mode: "replicated", Running: 1, Desired: 1}},
			[]resolve.Candidate{{Service: "web", Slot: 1, NodeName: long, ContainerID: "aaaaaaaaaaaa1", Uptime: 3 * time.Hour}, {Service: "db", Slot: 1, NodeName: long, ContainerID: "bbbbbbbbbbbb2", Uptime: 90 * time.Hour}}},
		{"long services, short node names",
			[]resolve.Service{{Name: "a-very-long-service-name-indeed", Mode: "replicated-job", Running: 1, Desired: 1}},
			[]resolve.Candidate{{Service: "a-very-long-service-name-indeed", Slot: 1, NodeName: "n1", ContainerID: "aaaaaaaaaaaa1", Uptime: time.Minute}}},
		{"global service, no slot column",
			[]resolve.Service{{Name: "agent", Mode: "global", Running: 3, Desired: 3}},
			[]resolve.Candidate{{Service: "agent", NodeName: "n1", ContainerID: "aaaaaaaaaaaa1", Uptime: time.Hour}}},
	} {
		for _, stacked := range []bool{false, true} {
			name := tc.name
			if stacked {
				name += ", under a stack"
			}
			t.Run(name, func(t *testing.T) {
				usage := map[string]containerUsage{}
				for _, c := range tc.cands {
					usage[c.ContainerID] = containerUsage{CPUReady: true, CPURatio: 0.5, MemBytes: 1, MemRatio: 0.5}
				}
				_, rows := usageAlignTab(t, stacked, append([]resolve.Service(nil), tc.svcs...), tc.cands, usage)
				svcCol, leafCol := -1, -1
				for _, r := range rows {
					switch {
					case strings.Contains(r, tc.svcs[0].Name) && screenCol(r) >= 0:
						svcCol = screenCol(r)
					case strings.Contains(r, tc.cands[0].ContainerID[:12]) && screenCol(r) >= 0:
						leafCol = screenCol(r)
					}
				}
				if svcCol < 0 || leafCol < 0 {
					t.Fatalf("a row is missing (service %d, leaf %d):\n%s", svcCol, leafCol, strings.Join(rows, "\n"))
				}
				if svcCol != leafCol {
					t.Errorf("usage cells start at column %d on the service row and %d on its container:\n%s", svcCol, leafCol, strings.Join(rows, "\n"))
				}
			})
		}
	}
}

func alignPair(t *testing.T, tt *treeTab) (svcCol, leafCol int) {
	t.Helper()
	svcCol, leafCol = -1, -1
	for _, r := range drawPrimitive(t, tt.tree, 220, 40) {
		switch {
		case strings.Contains(r, "web") && screenCol(r) >= 0:
			svcCol = screenCol(r)
		case strings.Contains(r, "aaaaaaaaaaaa") && screenCol(r) >= 0:
			leafCol = screenCol(r)
		}
	}
	return
}

func oneLeaf(node string) []resolve.Candidate {
	return []resolve.Candidate{{Service: "web", Slot: 1, NodeName: node, ContainerID: "aaaaaaaaaaaa1", Uptime: time.Hour}}
}

// A health marker lands after the tree is drawn and is wider than the leaf's
// natural row: remarkUsage must move BOTH row types, not just the leaf.
func TestUsageCellsStayAlignedWhenALeafTurnsUnhealthy(t *testing.T) {
	svcs := []resolve.Service{{Name: "web", Mode: "replicated", Running: 1, Desired: 1}}
	cands := oneLeaf("n1")
	tt, _ := usageAlignTab(t, false, svcs, cands, map[string]containerUsage{})
	before, _ := alignPair(t, tt)
	tt.u.usage = map[string]containerUsage{cands[0].ContainerID: {Health: clusterread.HealthUnhealthy}}
	tt.remarkUsage()
	svc, leaf := alignPair(t, tt)
	if svc != leaf {
		t.Errorf("after the marker: service cells at %d, leaf cells at %d", svc, leaf)
	}
	if svc < before {
		t.Errorf("the column moved left, from %d to %d", before, svc)
	}
}

// Only wider, until an explicit reload: a poll that finds shorter node names
// must not pull the readings left.
func TestUsageColumnOnlyGrowsUntilAReload(t *testing.T) {
	svcs := []resolve.Service{{Name: "web", Mode: "replicated", Running: 1, Desired: 1}}
	tt, _ := usageAlignTab(t, false, svcs, oneLeaf("a-rather-long-node-name"), map[string]containerUsage{})
	wide, _ := alignPair(t, tt)

	tt.st().cands = oneLeaf("n1")
	tt.render() // what a poll does
	svc, leaf := alignPair(t, tt)
	if svc != wide || leaf != wide {
		t.Errorf("after a poll with a shorter node: cells at %d/%d, want to stay at %d", svc, leaf, wide)
	}

	tt.st().resetCols = true
	tt.render() // what an explicit reload does
	svc, leaf = alignPair(t, tt)
	if svc != leaf || svc >= wide {
		t.Errorf("after a reload: cells at %d/%d, want aligned and narrower than %d", svc, leaf, wide)
	}
}

// A cluster with nothing running has no leaves to align with: the service
// rows must be exactly as wide as they were.
func TestNoLeavesCostTheServiceRowsNothing(t *testing.T) {
	svcs := []resolve.Service{{Name: "web", Mode: "replicated", Running: 0, Desired: 1}}
	tt, _ := usageAlignTab(t, false, svcs, nil, nil)
	if got, want := tt.st().cols.usage, tt.st().cols.textWidth(); got != want {
		t.Errorf("usage column %d with no containers, want the service row's own %d", got, want)
	}
}

// natural is a restatement of how label and row assemble a leaf; it must agree
// with them for every shape of label.
func TestLeafNaturalWidthIsTheWidthOfTheAssembledRow(t *testing.T) {
	cands := []resolve.Candidate{
		{ContainerID: "aaaaaaaaaaaa1", NodeName: "n1", Slot: 3, Uptime: time.Hour},
		{ContainerID: "bbbbbbbbbbbb2", NodeName: "node-two", Slot: 12, Uptime: 100 * time.Hour},
	}
	for _, cs := range [][]resolve.Candidate{cands, {{ContainerID: "cccccccccccc3", NodeName: "n1", Uptime: time.Minute}}} {
		w := leafColumnsOf(cs)
		w.growMarkers("  fwd", containerHealthBadge(clusterread.HealthStarting))
		for _, c := range cs {
			row := w.row(w.label(c), "  fwd", containerHealthBadge(clusterread.HealthStarting), containerUsage{})
			if got := tview.TaggedStringWidth(row) - tview.TaggedStringWidth(usageBadge(containerUsage{})); got != w.natural() {
				t.Errorf("%+v: row text is %d wide, natural() says %d", c, got, w.natural())
			}
		}
	}
}
