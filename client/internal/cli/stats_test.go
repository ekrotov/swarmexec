// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"strings"
	"testing"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"

	"swarmshell/client/internal/agentcall"
	"swarmshell/client/internal/clusterread"
	"swarmshell/client/internal/resolve"
	"swarmshell/internal/pb"
)

// A percentage is only meaningful with its denominator. A container with its
// own limit is measured against that limit — that is what gets it throttled or
// OOM-killed — and one without is measured against the node.
func TestUsageOfPicksTheRightDenominator(t *testing.T) {
	resp := &pb.StatsResponse{CpuReady: true, NodeCpus: 8, NodeMemoryTotalBytes: 16 << 30}

	// Own limits: 1.8 of 2 allotted cores and 900 MB of a 1 GB cap — both hot,
	// even though against the node they would look harmless.
	own := agentcall.UsageOf(&pb.ContainerStats{
		CpuPercent: 180, CpuLimitCores: 2,
		MemoryBytes: 900 << 20, MemoryLimitBytes: 1 << 30, MemoryLimited: true,
	}, resp)
	if !own.CPULimited || own.CPURatio < 0.89 || own.CPURatio > 0.91 {
		t.Errorf("cpu ratio = %.3f (limited=%v), want ~0.90 of its own limit", own.CPURatio, own.CPULimited)
	}
	if !own.MemLimited || own.MemRatio < 0.87 || own.MemRatio > 0.89 {
		t.Errorf("mem ratio = %.3f, want ~0.88 of its own limit", own.MemRatio)
	}
	if usageLevelOf(own) != usageCrit {
		t.Errorf("level = %v, want crit at 90%% of its own cpu limit", usageLevelOf(own))
	}

	// Same absolute usage, no limits: now it is a share of the node, and modest.
	free := agentcall.UsageOf(&pb.ContainerStats{
		CpuPercent:  180,
		MemoryBytes: 900 << 20, MemoryLimitBytes: 16 << 30,
	}, resp)
	if free.CPULimited {
		t.Error("a container with no cpu limit must not claim one")
	}
	if free.CPURatio < 0.22 || free.CPURatio > 0.23 {
		t.Errorf("cpu ratio = %.3f, want ~0.225 of eight cores", free.CPURatio)
	}
	if usageLevelOf(free) != usageOK {
		t.Errorf("level = %v, want ok", usageLevelOf(free))
	}
}

// A CPU reading that does not exist yet must not be read as 0%.
func TestUsageIgnoresUnreadyCPU(t *testing.T) {
	resp := &pb.StatsResponse{CpuReady: false, NodeCpus: 4, NodeMemoryTotalBytes: 8 << 30}
	// 7.7 of 8 GiB — comfortably past the 90% mark on memory alone.
	u := agentcall.UsageOf(&pb.ContainerStats{MemoryBytes: 7700 << 20, MemoryLimitBytes: 8 << 30}, resp)

	if u.CPUReady {
		t.Error("cpu should not be marked ready")
	}
	// Memory alone still decides the level — it is valid from the first reading.
	if usageLevelOf(u) != usageCrit {
		t.Errorf("level = %v, want crit from memory alone", usageLevelOf(u))
	}
	if got := clusterread.FormatCPUUsage(u); got != "…" {
		t.Errorf("cpu display = %q, want a placeholder rather than a number", got)
	}
	// The cell stays, as a dash: an unmeasured cpu is not a 0%.
	if got := usageBadge(u); !strings.Contains(got, cpuGlyph+"  –") || strings.Contains(got, cpuGlyph+" 0%") {
		t.Errorf("an unmeasured cpu must render as a dash, got %q", got)
	}
}

func TestLevelThresholds(t *testing.T) {
	cases := []struct {
		ratio float64
		want  usageLevel
	}{
		{0, usageOK}, {0.69, usageOK},
		{0.70, usageWarn}, {0.89, usageWarn},
		{0.90, usageCrit}, {1.5, usageCrit},
	}
	for _, tc := range cases {
		if got := levelOf(tc.ratio); got != tc.want {
			t.Errorf("levelOf(%.2f) = %v, want %v", tc.ratio, got, tc.want)
		}
	}
}

// The badge always carries both numbers; colour, from the warn threshold up,
// is what names the resource that is actually hot.
func TestUsageBadge(t *testing.T) {
	healthy := usageBadge(containerUsage{CPUReady: true, CPURatio: 0.4, MemRatio: 0.5})
	if !strings.Contains(healthy, "cpu 40%") || !strings.Contains(healthy, "mem 50%") ||
		strings.Contains(healthy, "red") || strings.Contains(healthy, "orange") {
		t.Errorf("a healthy container should carry both numbers, uncoloured, got %q", healthy)
	}

	hotCPU := usageBadge(containerUsage{CPUReady: true, CPURatio: 0.95, MemRatio: 0.1})
	if !strings.Contains(hotCPU, cpuGlyph) || !strings.Contains(hotCPU, "red") {
		t.Errorf("cpu at 95%% should badge red: %q", hotCPU)
	}
	if !strings.Contains(hotCPU, "mem 10%") || strings.Contains(hotCPU, "orange") {
		t.Errorf("memory is fine: its number shows, uncoloured: %q", hotCPU)
	}

	warmMem := usageBadge(containerUsage{CPUReady: true, CPURatio: 0.1, MemRatio: 0.75})
	if !strings.Contains(warmMem, memGlyph) || !strings.Contains(warmMem, "orange") {
		t.Errorf("memory at 75%% should badge orange: %q", warmMem)
	}

	both := usageBadge(containerUsage{CPUReady: true, CPURatio: 0.92, MemRatio: 0.8})
	if !strings.Contains(both, cpuGlyph) || !strings.Contains(both, memGlyph) {
		t.Errorf("both resources hot should badge both: %q", both)
	}
}

func usageCand(service, id string, slot int) resolve.Candidate {
	return resolve.Candidate{Service: service, ContainerID: id, Slot: slot}
}

// A service is as stressed as its WORST replica. Averaging would hide the one
// container that is about to die, which is the whole point of the badge.
func TestServiceUsageTakesThePeak(t *testing.T) {
	cands := []resolve.Candidate{usageCand("web", "c1", 1), usageCand("web", "c2", 2), usageCand("db", "c3", 1)}
	usage := map[string]containerUsage{
		"c1": {CPUReady: true, CPURatio: 0.10, MemRatio: 0.20, MemBytes: 100},
		"c2": {CPUReady: true, CPURatio: 0.95, MemRatio: 0.30, MemBytes: 200},
		"c3": {CPUReady: true, CPURatio: 0.99, MemRatio: 0.99, MemBytes: 999},
	}

	agg, ok := serviceUsage(usage, cands, "web")
	if !ok {
		t.Fatal("web has measured containers")
	}
	if agg.CPURatio < 0.94 || agg.CPURatio > 0.96 {
		t.Errorf("cpu = %.2f, want the peak (0.95), not an average", agg.CPURatio)
	}
	if agg.MemRatio < 0.29 || agg.MemRatio > 0.31 {
		t.Errorf("mem ratio = %.2f, want the peak (0.30)", agg.MemRatio)
	}
	// Absolute memory is the one figure that genuinely adds up across replicas.
	if agg.MemBytes != 300 {
		t.Errorf("mem bytes = %d, want 300 summed over web's replicas", agg.MemBytes)
	}
	// The other service's readings must not leak in.
	if agg.CPURatio > 0.96 {
		t.Error("db's usage leaked into web's roll-up")
	}

	if _, ok := serviceUsage(usage, cands, "nope"); ok {
		t.Error("a service with no measured containers should report none")
	}
	if _, ok := serviceUsage(map[string]containerUsage{}, cands, "web"); ok {
		t.Error("no readings at all should report none")
	}
}

func TestStatsSubjectContainers(t *testing.T) {
	all := []resolve.Candidate{usageCand("web", "c1", 1), usageCand("web", "c2", 2), usageCand("db", "c3", 1)}

	if got := (statsSubject{service: "web"}).containers(all); len(got) != 2 {
		t.Errorf("service subject picked %d containers, want both replicas", len(got))
	}
	got := (statsSubject{containerID: "c2"}).containers(all)
	if len(got) != 1 || got[0].ContainerID != "c2" {
		t.Errorf("container subject = %+v, want just c2", got)
	}
	if n := len((statsSubject{}).containers(all)); n != 0 {
		t.Errorf("an empty subject measures nothing, got %d", n)
	}
}

func TestInspModeCycles(t *testing.T) {
	m := inspModeTable
	for _, want := range []string{"stats", "raw json", "table"} {
		m = m.next()
		if m.label() != want {
			t.Fatalf("next label = %q, want %q", m.label(), want)
		}
	}
}

// A node reading must not be invented when no agent answered.
func TestNodeUsageSectionAbsentWhenUnknown(t *testing.T) {
	n := clusterread.NodeInfo{Hostname: "host-a", NanoCPUs: 4e9, MemoryBytes: 8 << 30}
	if got := nodeUsageSection(n, nodeUsage{}, false); got != "" {
		t.Errorf("no agent reading should render nothing, got %q", got)
	}

	got := nodeUsageSection(n, nodeUsage{CPUReady: true, CPUPercent: 200, MemBytes: 4 << 30, NodeCPUs: 4, NodeMem: 8 << 30}, true)
	for _, want := range []string{"in use by containers", "cpu", "memory", "containers only"} {
		if !strings.Contains(got, want) {
			t.Errorf("usage section missing %q:\n%s", want, got)
		}
	}

	// Before the second reading it must say it is measuring, not show 0%.
	warming := nodeUsageSection(n, nodeUsage{CPUReady: false, MemBytes: 1 << 30, NodeCPUs: 4, NodeMem: 8 << 30}, true)
	if !strings.Contains(warming, "measuring") {
		t.Errorf("an unready cpu reading should say so:\n%s", warming)
	}
}

func healthCands() []resolve.Candidate {
	return []resolve.Candidate{usageCand("web", "c1", 1), usageCand("web", "c2", 2), usageCand("web", "c3", 3)}
}

// The whole point of F7: a service whose containers fail their probes must stop
// reading as a calm "3/3". The colour is what said so, and it lied.
func TestHealthColorContradictsTheCount(t *testing.T) {
	cands := healthCands()
	full := serviceColor(3, 3) // what the row used to be, unconditionally

	// Every container failing is as bad as none running.
	allBad := clusterread.HealthOf(map[string]containerUsage{
		"c1": {Health: clusterread.HealthUnhealthy}, "c2": {Health: clusterread.HealthUnhealthy}, "c3": {Health: clusterread.HealthUnhealthy},
	}, cands, "web")
	if got := healthColor(full, allBad); got != tcell.ColorRed {
		t.Errorf("all unhealthy = %v, want red", got)
	}

	// Some failing is degradation, like a missing replica.
	someBad := clusterread.HealthOf(map[string]containerUsage{
		"c1": {Health: clusterread.HealthUnhealthy}, "c2": {Health: clusterread.HealthHealthy}, "c3": {Health: clusterread.HealthHealthy},
	}, cands, "web")
	if got := healthColor(full, someBad); got != tcell.ColorOrange {
		t.Errorf("one of three unhealthy = %v, want orange", got)
	}

	// All healthy must not change what the count already said.
	allGood := clusterread.HealthOf(map[string]containerUsage{
		"c1": {Health: clusterread.HealthHealthy}, "c2": {Health: clusterread.HealthHealthy}, "c3": {Health: clusterread.HealthHealthy},
	}, cands, "web")
	if got := healthColor(full, allGood); got != full {
		t.Errorf("all healthy = %v, want the count's own colour %v", got, full)
	}

	// No healthchecks at all: we know nothing, so we must not recolour.
	none := clusterread.HealthOf(map[string]containerUsage{}, cands, "web")
	if got := healthColor(full, none); got != full {
		t.Errorf("no verdicts = %v, want the count's own colour", got)
	}
	if none.Checked() != 0 || none.Unknown != 3 {
		t.Errorf("unread containers should count as unknown: %+v", none)
	}

	// A degraded service must not be painted *better* by healthy containers.
	degraded := serviceColor(1, 3)
	if got := healthColor(degraded, allGood); got != degraded {
		t.Errorf("healthy probes must not upgrade a degraded row: %v", got)
	}
}

func TestHealthBadges(t *testing.T) {
	cands := healthCands()
	usage := map[string]containerUsage{
		"c1": {Health: clusterread.HealthUnhealthy}, "c2": {Health: clusterread.HealthStarting}, "c3": {Health: clusterread.HealthHealthy},
	}
	h := clusterread.HealthOf(usage, cands, "web")
	if h.Unhealthy != 1 || h.Starting != 1 || h.Healthy != 1 || h.Total() != 3 {
		t.Fatalf("counts wrong: %+v", h)
	}

	// Unhealthy outranks starting: it is the one that needs acting on.
	badge := healthBadge(h)
	if !strings.Contains(badge, "1 unhealthy") || !strings.Contains(badge, "red") {
		t.Errorf("badge = %q, want the unhealthy count in red", badge)
	}
	if strings.Contains(badge, "starting") {
		t.Errorf("badge = %q, should not also report starting", badge)
	}

	// Starting alone is worth showing, but not in red.
	starting := healthBadge(clusterread.ServiceHealth{Starting: 2, Healthy: 1})
	if !strings.Contains(starting, "2 starting") || strings.Contains(starting, "red") {
		t.Errorf("starting badge = %q", starting)
	}

	// A healthy service gets no badge — it must not become wallpaper.
	if got := healthBadge(clusterread.ServiceHealth{Healthy: 3}); got != "" {
		t.Errorf("healthy service badge = %q, want none", got)
	}
	if got := healthBadge(clusterread.ServiceHealth{Unknown: 3}); got != "" {
		t.Errorf("a service with no healthchecks must not be badged, got %q", got)
	}

	// Per-container markers follow the same rule.
	if got := containerHealthBadge(clusterread.HealthUnhealthy); !strings.Contains(got, "unhealthy") {
		t.Errorf("container badge = %q", got)
	}
	for _, quiet := range []string{clusterread.HealthHealthy, "", "bogus"} {
		if got := containerHealthBadge(quiet); got != "" {
			t.Errorf("containerHealthBadge(%q) = %q, want none", quiet, got)
		}
	}
}

// A stack rolls health up like it rolls up updates and security findings. A
// stack row is what an operator scans first, so it must not read as calm while
// every service under it is failing its probes.
func TestStackHealthRollsUp(t *testing.T) {
	u := &ui{clusterState: &clusterState{
		usage: map[string]containerUsage{
			"c1": {Health: clusterread.HealthUnhealthy},
			"c2": {Health: clusterread.HealthHealthy},
			"c3": {Health: clusterread.HealthUnhealthy},
		},
	}}
	u.treeTab().st().cands = []resolve.Candidate{
		usageCand("web", "c1", 1), usageCand("web", "c2", 2), usageCand("api", "c3", 1),
	}
	svcs := []resolve.Service{{Name: "web"}, {Name: "api"}}

	h := u.treeTab().stackHealth(svcs)
	if h.Unhealthy != 2 || h.Healthy != 1 {
		t.Errorf("roll-up = %+v, want 2 unhealthy across both services", h)
	}
	if got := healthColor(serviceColor(3, 3), h); got != tcell.ColorOrange {
		t.Errorf("a stack with some unhealthy = %v, want orange rather than a calm full-count colour", got)
	}

	// With no readings at all the stack keeps the count's own colour.
	empty := (&ui{clusterState: &clusterState{}}).treeTab().stackHealth(svcs)
	if empty.Total() != 0 {
		t.Errorf("no readings should roll up to nothing, got %+v", empty)
	}
	if got := healthColor(serviceColor(3, 3), empty); got != serviceColor(3, 3) {
		t.Error("a stack with no health readings must not be recoloured")
	}
}

// The stats view is a table because a bare percentage is not readable on its
// own. Every cell must carry its own units, and the percentage must sit next to
// the figure it is a percentage of.
func TestStatsTableCellsCarryTheirUnits(t *testing.T) {
	cands := []resolve.Candidate{
		{Service: "web", ContainerID: "c1", Slot: 1, NodeName: "host-a"},
		{Service: "web", ContainerID: "c2", Slot: 2, NodeName: "host-b"},
	}
	usage := map[string]containerUsage{
		"c1": {
			CPUReady: true, CPUPercent: 180, CPULimitCores: 2, CPURatio: 0.9, CPULimited: true,
			MemBytes: 900 << 20, MemLimitBytes: 1 << 30, MemRatio: 0.88, MemLimited: true,
			Health: clusterread.HealthHealthy,
		},
		// c2 has no reading at all.
	}

	cells, measured := statsTableCells(cands, usage)
	if measured != 1 {
		t.Errorf("measured = %d, want 1", measured)
	}
	if len(cells) != 3 {
		t.Fatalf("got %d rows, want a header plus two containers", len(cells))
	}
	if cells[0][0] != "CONTAINER" || cells[0][3] != "CPU" || cells[0][4] != "MEMORY" {
		t.Errorf("header = %v", cells[0])
	}

	row := cells[1]
	if row[0] != "web.1" || row[1] != "host-a" || row[2] != "healthy" {
		t.Errorf("identity columns = %v", row[:3])
	}
	// The whole point: not "90%" on its own.
	if !strings.Contains(row[3], "1.80") || !strings.Contains(row[3], "2.00") || !strings.Contains(row[3], "cores") {
		t.Errorf("cpu cell = %q, want used-of-allowed with its unit", row[3])
	}
	if !strings.Contains(row[3], "90%") {
		t.Errorf("cpu cell = %q, should still carry the percentage", row[3])
	}
	if !strings.Contains(row[4], "/") || !strings.Contains(row[4], "88%") {
		t.Errorf("memory cell = %q, want used / limit and the percentage", row[4])
	}

	// A container with no reading says so in both columns rather than showing a
	// zero that would read as idle.
	if cells[2][3] != "no reading" || cells[2][4] != "no reading" {
		t.Errorf("unmeasured row = %v, want an explicit no-reading", cells[2])
	}
}

// "No healthcheck" is not the same as healthy and must not render as a blank.
func TestHealthCell(t *testing.T) {
	for verdict, want := range map[string]string{
		clusterread.HealthHealthy:   "healthy",
		clusterread.HealthUnhealthy: "unhealthy",
		clusterread.HealthStarting:  "starting",
		"":                          "none",
		"bogus":                     "none",
	} {
		if got := healthCell(verdict); got != want {
			t.Errorf("healthCell(%q) = %q, want %q", verdict, got, want)
		}
	}
}

// Columns line up across rows, and the last one is not padded so a selected
// row's highlight stops at the text.
func TestStatsTableAlignment(t *testing.T) {
	cells := [][]string{
		{"CONTAINER", "NODE", "CPU"},
		{"web.1", "a-very-long-hostname", "1.00 cores"},
		{"web.10", "h", "0.10 cores"},
	}
	w := columnWidths(cells)
	if w[0] != len("CONTAINER") || w[1] != len("a-very-long-hostname") {
		t.Errorf("widths = %v, want the widest cell per column", w)
	}
	r1, r2 := padRow(cells[1], w), padRow(cells[2], w)
	if strings.Index(r1, "1.00 cores") != strings.Index(r2, "0.10 cores") {
		t.Errorf("last column not aligned:\n%q\n%q", r1, r2)
	}
	if r2 != strings.TrimRight(r2, " ") {
		t.Errorf("row has trailing padding: %q", r2)
	}
}

// level is the container's overall level: the worse of cpu and memory, ignoring
// a CPU reading that is not ready yet.
func usageLevelOf(u containerUsage) usageLevel {
	lvl := levelOf(u.MemRatio)
	if u.CPUReady {
		lvl = worst(lvl, levelOf(u.CPURatio))
	}
	return lvl
}

// worst returns the more severe of two levels — a container is as alarming as
// its worst resource, so cpu and memory fold together this way, and so does a
// service over its containers.
func worst(a, b usageLevel) usageLevel {
	if b > a {
		return b
	}
	return a
}

func TestUsageCell_AlwaysFilled(t *testing.T) {
	if got := usageCell(true, 0.52, cpuGlyph); got != "cpu 52%" {
		t.Errorf("below threshold = %q, want the bare number", got)
	}
	got := usageCell(false, 0, cpuGlyph)
	if !strings.Contains(got, "–") || strings.Contains(got, "0%") {
		t.Errorf("unmeasured = %q, want a dash and no percentage", got)
	}
	if !strings.Contains(usageCell(true, 0.75, cpuGlyph), "orange") {
		t.Error("0.75 lost its warn colour")
	}
	if !strings.Contains(usageCell(true, 0.95, cpuGlyph), "red") {
		t.Error("0.95 lost its crit colour")
	}
}

func TestUsageBadge_NeverEmpty(t *testing.T) {
	got := usageBadge(containerUsage{})
	if tview.TaggedStringWidth(got) == 0 {
		t.Fatalf("an unmeasured container rendered nothing: %q", got)
	}
	for _, want := range []string{cpuGlyph, memGlyph, "–"} {
		if !strings.Contains(got, want) {
			t.Errorf("badge %q is missing %q", got, want)
		}
	}
}

// Review Focus 1: a measured zero and an unmeasured cell must differ.
func TestUsageBadge_ZeroIsNotUnmeasured(t *testing.T) {
	zero := usageBadge(containerUsage{CPUReady: true, CPURatio: 0, MemBytes: 1, MemRatio: 0})
	none := usageBadge(containerUsage{})
	if zero == none {
		t.Errorf("a measured 0%% renders the same as no reading: %q", zero)
	}
	if !strings.Contains(zero, "cpu 0%") {
		t.Errorf("a measured zero lost its number: %q", zero)
	}
}

// The leaves share the renderer with the service rows on purpose: the same
// number rendered two ways in two places is the defect this avoids.
func TestLeafRowsUseTheSameUsageRenderer(t *testing.T) {
	u := containerUsage{CPUReady: true, CPURatio: 0.52, MemRatio: 0.88}
	if usageBadge(u) == "" {
		t.Fatal("a measured leaf rendered nothing")
	}
	if tview.TaggedStringWidth(usageBadge(u)) != tview.TaggedStringWidth(usageBadge(containerUsage{})) {
		t.Error("a measured and an unmeasured badge differ in width; the columns will not line up")
	}
}

// Review Focus 2: CPU and memory can peak on different replicas. Folding them
// onto one "worst replica" would name a replica that is worst at nothing.
func TestServiceUsage_SeparateWorstPerResource(t *testing.T) {
	cands := []resolve.Candidate{
		{Service: "web", Slot: 1, NodeName: "a", ContainerID: "c1"},
		{Service: "web", Slot: 2, NodeName: "b", ContainerID: "c2"},
		{Service: "web", Slot: 3, NodeName: "c", ContainerID: "c3"},
	}
	usage := map[string]containerUsage{
		"c1": {CPUReady: true, CPURatio: 0.90, CPULimitCores: 4, MemRatio: 0.10},
		"c2": {CPUReady: true, CPURatio: 0.10, MemRatio: 0.95},
	}
	got, ok := serviceUsage(usage, cands, "web")
	if !ok {
		t.Fatal("a measured service reported nothing")
	}
	if got.WorstCPU == nil || got.WorstCPU.Slot != 1 {
		t.Errorf("worst cpu = %+v, want slot 1", got.WorstCPU)
	}
	if got.WorstMem == nil || got.WorstMem.Slot != 2 {
		t.Errorf("worst mem = %+v, want slot 2", got.WorstMem)
	}
	if got.CPULimitCores != 4 {
		t.Errorf("cpu limit = %v, want 4 (from the worst cpu replica)", got.CPULimitCores)
	}
	// Review Focus 5: c3 was never measured and that has to be visible.
	if got.Measured != 2 || got.Total != 3 {
		t.Errorf("coverage = %d/%d, want 2/3", got.Measured, got.Total)
	}
}

func TestServiceUsage_UnmeasuredResourceHasNoWorst(t *testing.T) {
	cands := []resolve.Candidate{{Service: "web", Slot: 1, ContainerID: "c1"}}
	usage := map[string]containerUsage{"c1": {MemRatio: 0.5}} // CPUReady false
	got, _ := serviceUsage(usage, cands, "web")
	if got.WorstCPU != nil {
		t.Errorf("worst cpu = %+v, want nil while cpu is unmeasured", got.WorstCPU)
	}
}
