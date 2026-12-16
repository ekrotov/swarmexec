// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package clusterread

import (
	"reflect"
	"testing"

	"swarmshell/client/internal/agentcall"
	"swarmshell/client/internal/resolve"
)

func TestStatsTargets(t *testing.T) {
	cands := []resolve.Candidate{
		{Service: "web", NodeID: "n1", ContainerID: "c1"},
		{Service: "hidden", NodeID: "n2", ContainerID: "c2"},
		{Service: "web", NodeID: "n1", ContainerID: "c3"},
	}
	nodes := []resolve.Node{{ID: "n1"}, {ID: "n2"}, {ID: "n3"}}
	mine, ask := StatsTargets(cands, nodes, func(svc string) bool { return svc == "web" }, false)
	if len(mine) != 2 || mine[0].ContainerID != "c1" || mine[1].ContainerID != "c3" {
		t.Errorf("mine = %+v", mine)
	}
	if !reflect.DeepEqual(ask, []resolve.Node{{ID: "n1"}}) {
		t.Errorf("ask = %+v, want only the node running a wanted container", ask)
	}
	if mine, ask := StatsTargets(cands, nodes, func(string) bool { return false }, false); mine != nil || ask != nil {
		t.Errorf("nothing wanted = %+v / %+v", mine, ask)
	}
	// all asks every node, including the ones running no wanted container: a
	// node busy with containers outside swarm is exactly the one to ask.
	if mine, ask := StatsTargets(cands, nodes, func(string) bool { return false }, true); mine != nil ||
		!reflect.DeepEqual(ask, nodes) {
		t.Errorf("all = %+v / %+v, want every node asked", mine, ask)
	}
}

func TestStatsRows(t *testing.T) {
	full := agentcall.ContainerUsage{CPUReady: true, CPUPercent: 50, MemBytes: 1 << 20, Health: "healthy"}
	memOnly := agentcall.ContainerUsage{MemBytes: 1 << 20}
	mine := []resolve.Candidate{
		{Service: "web", Slot: 1, NodeName: "a", ContainerID: "full0123456789"},
		{Service: "web", Slot: 2, NodeName: "a", ContainerID: "memonly"},
		{Service: "web", Slot: 3, NodeName: "a", ContainerID: "cold"},
		{Service: "web", Slot: 4, NodeName: "", ContainerID: "down"},
	}
	usage := map[string]agentcall.ContainerUsage{"full0123456789": full, "memonly": memOnly}
	got := StatsRows(mine, usage, map[string]bool{"a": true}, false)
	want := []StatsRow{
		{Service: "web", Slot: 1, Node: "a", Container: "full01234567", CPU: FormatCPUUsage(full),
			Memory: FormatMemUsage(full), Health: "healthy"},
		{Service: "web", Slot: 2, Node: "a", Container: "memonly", CPU: StatsWarmingUp,
			Memory: FormatMemUsage(memOnly), Note: StatsWarmingUpNote},
		{Service: "web", Slot: 3, Node: "a", Container: "cold", CPU: StatsWarmingUp, Memory: StatsWarmingUp, Note: StatsWarmingUpNote},
		{Service: "web", Slot: 4, Node: "-", Container: "down", CPU: StatsNoAgent, Memory: StatsNoAgent, Note: StatsNoAgentNote},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("rows =\n%+v\nwant\n%+v", got, want)
	}
	if rows := StatsRows(nil, nil, nil, false); rows == nil || len(rows) != 0 {
		t.Errorf("no containers = %#v, want an empty (not nil) list", rows)
	}
}

// Without all, a container no candidate claims is simply absent — the reading
// arrives (the Stats call carries no id filter) and is dropped here.
func TestStatsRows_OutsideSwarmNeedsAll(t *testing.T) {
	u := agentcall.ContainerUsage{CPUReady: true, CPUPercent: 10, MemBytes: 1 << 20, Name: "runner-job-7", Node: "b"}
	usage := map[string]agentcall.ContainerUsage{"ci0123456789ab": u}
	if rows := StatsRows(nil, usage, map[string]bool{"b": true}, false); len(rows) != 0 {
		t.Errorf("without all = %+v, want no rows", rows)
	}
	got := StatsRows(nil, usage, map[string]bool{"b": true}, true)
	want := []StatsRow{{Service: "-", Node: "b", Container: "runner-job-7", CPU: FormatCPUUsage(u), Memory: FormatMemUsage(u)}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("with all =\n%+v\nwant\n%+v", got, want)
	}
}

// An agent older than the name field sends "". The row must still appear —
// the node total already counts this container — with the id standing in.
func TestStatsRows_OutsideSwarmFallsBackToID(t *testing.T) {
	u := agentcall.ContainerUsage{CPUReady: true, MemBytes: 1 << 20, Node: "b"}
	got := StatsRows(nil, map[string]agentcall.ContainerUsage{"ci0123456789ab": u}, map[string]bool{"b": true}, true)
	if len(got) != 1 || got[0].Container != "ci0123456789" {
		t.Errorf("rows = %+v, want the short id as the container", got)
	}
}

// A claimed container must not appear twice: once as its service's row and
// again as an unnamed stranger.
func TestStatsRows_AllDoesNotDuplicateClaimed(t *testing.T) {
	u := agentcall.ContainerUsage{CPUReady: true, MemBytes: 1 << 20, Name: "web.1.abc", Node: "a"}
	mine := []resolve.Candidate{{Service: "web", Slot: 1, NodeName: "a", ContainerID: "c1"}}
	got := StatsRows(mine, map[string]agentcall.ContainerUsage{"c1": u}, map[string]bool{"a": true}, true)
	if len(got) != 1 || got[0].Service != "web" {
		t.Errorf("rows = %+v, want only the service row", got)
	}
}

// The extra rows come out of a map, so their order has to be imposed. Node
// first, then name.
func TestStatsRows_OutsideSwarmSorted(t *testing.T) {
	mk := func(name, node string) agentcall.ContainerUsage {
		return agentcall.ContainerUsage{CPUReady: true, MemBytes: 1 << 20, Name: name, Node: node}
	}
	usage := map[string]agentcall.ContainerUsage{
		"id1": mk("zeta", "a"), "id2": mk("alpha", "b"), "id3": mk("alpha", "a"), "id4": mk("beta", "a"),
	}
	for i := 0; i < 20; i++ {
		got := StatsRows(nil, usage, map[string]bool{"a": true, "b": true}, true)
		var order []string
		for _, r := range got {
			order = append(order, r.Node+"/"+r.Container)
		}
		want := []string{"a/alpha", "a/beta", "a/zeta", "b/alpha"}
		if !reflect.DeepEqual(order, want) {
			t.Fatalf("order = %v, want %v", order, want)
		}
	}
}
