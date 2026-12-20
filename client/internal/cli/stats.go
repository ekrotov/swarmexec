// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"fmt"
	"strings"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"

	"swarmshell/client/internal/agentcall"
	"swarmshell/client/internal/clusterread"
	"swarmshell/client/internal/resolve"
)

// Live resource usage is node-local: the manager API knows what the scheduler
// BOOKED against a node, not what is actually being used. So it comes from the
// agents — one Stats call per node, answered from that agent's background
// sampler — and is keyed back to containers here.

// containerUsage and nodeUsage are the agentcall shapes under the names the
// views use.
type (
	containerUsage = agentcall.ContainerUsage
	nodeUsage      = agentcall.NodeUsage
)

// usageLevel classifies a ratio for colouring. The thresholds are deliberately
// the ones an operator already thinks in.
type usageLevel int

const (
	usageOK usageLevel = iota
	usageWarn
	usageCrit
)

const (
	usageWarnAt = 0.70
	usageCritAt = 0.90
)

func levelOf(ratio float64) usageLevel {
	switch {
	case ratio >= usageCritAt:
		return usageCrit
	case ratio >= usageWarnAt:
		return usageWarn
	default:
		return usageOK
	}
}

// Resource markers. These sit at the END of a row, after the padded columns, so
// their colour tags cannot disturb the alignment — the same place the
// rolling-update badge lives.
//
// Always shown, even when nothing is wrong: the panel's job is "show me how it
// stands", not "warn me when it gets tight". Presence used to be the alarm and
// would have been wallpaper on every row; now the colour is.
//
// Words, not glyphs. These were ⚡ and ▣, which cost the same width and read as
// neither cpu nor memory to anyone who had not been told — and a marker whose
// meaning has to be looked up is not doing its job. "cpu"/"mem" also cannot
// fail to render, which no emoji can promise across terminals and fonts.
const (
	cpuGlyph = "cpu"
	memGlyph = "mem"
)

// usageColor maps a level to a tview colour tag. usageOK has none: a reading
// that is fine is shown plain, and the colour is what makes the alarm an alarm.
func usageColor(l usageLevel) string {
	switch l {
	case usageCrit:
		return "red"
	case usageWarn:
		return "orange"
	default:
		return ""
	}
}

// usageSlot is the width of one reading ("cpu 100%"), and every row reserves
// both slots whether it fills them or not.
//
// Both slots are always filled: the number below the thresholds, a dash when
// there is no reading. Printing only what crossed a threshold put a lone
// "mem 87%" exactly where every other row carries its CPU figure, and the
// column stopped meaning anything — the two are read down the screen, not
// across one line.
const usageSlot = len("cpu 100%")

// usageBadge renders a container's CPU and memory readings into those two
// fixed slots. It is never empty and its cells are padded, not trimmed, so a
// measured and an unmeasured badge have the same width and the columns line up
// down the screen — for service rows and container leaves alike.
func usageBadge(u containerUsage) string {
	cpu := usageCell(u.CPUReady, u.CPURatio, cpuGlyph)
	// Memory has no ready flag; a running container holds some bytes, so
	// neither bytes nor ratio means no reading rather than a measured zero.
	mem := usageCell(u.MemBytes > 0 || u.MemRatio > 0, u.MemRatio, memGlyph)
	return "  " + pad(cpu, usageSlot) + "  " + pad(mem, usageSlot)
}

// usageCell is one reading: the number, coloured from the warn threshold up,
// or a dash when there is no reading yet — "not measured" must never look
// like 0%.
func usageCell(ready bool, ratio float64, glyph string) string {
	if !ready {
		return glyph + "  –"
	}
	text := glyph + " " + clusterread.FormatRatio(ratio)
	if c := usageColor(levelOf(ratio)); c != "" {
		return "[" + c + "]" + text + "[-]"
	}
	return text
}

// pad widens a cell to w columns, counting what the terminal shows rather than
// what the string holds: these cells carry tview colour tags, and %-*s would
// pad by the tags' bytes and leave the column ragged. tview measures it with
// the same function it draws it with.
func pad(cell string, w int) string {
	if n := tview.TaggedStringWidth(cell); n < w {
		return cell + strings.Repeat(" ", w-n)
	}
	return cell
}

// svcUsage is a service's folded reading plus where each worst value came
// from. CPU and memory peak independently, so each carries its own candidate:
// one "worst replica" would name a replica that is worst at nothing.
type svcUsage struct {
	containerUsage                        // the folded values, as the row shows them
	WorstCPU, WorstMem *resolve.Candidate // nil when that resource was never measured
	Measured, Total    int                // replicas with a reading, and replicas in all
}

// serviceUsage folds a service's containers into one reading for its row: the
// highest ratio per resource, not the sum or the average. A service is as
// stressed as its worst replica — averaging would hide exactly the one about to
// be OOM-killed, and summing would invent a number that is no container's.
// The replica each maximum came from is kept, and so is how many replicas had
// a reading at all: a worst of three means less when only one was measured.
func serviceUsage(usage map[string]containerUsage, cands []resolve.Candidate, service string) (svcUsage, bool) {
	var out svcUsage
	for i := range cands {
		c := &cands[i]
		if c.Service != service {
			continue
		}
		out.Total++
		u, ok := usage[c.ContainerID]
		if !ok {
			continue
		}
		out.Measured++
		// Memory has no ready flag: a reading exists, so memory was measured.
		// CPU needs CPUReady (a first sample has no rate yet).
		if u.CPUReady && (out.WorstCPU == nil || u.CPURatio > out.CPURatio) {
			out.CPURatio, out.CPUPercent, out.CPULimited, out.CPULimitCores = u.CPURatio, u.CPUPercent, u.CPULimited, u.CPULimitCores
			out.WorstCPU = c
		}
		out.CPUReady = out.CPUReady || u.CPUReady
		if out.WorstMem == nil || u.MemRatio > out.MemRatio {
			out.MemRatio, out.MemLimited, out.MemLimitBytes = u.MemRatio, u.MemLimited, u.MemLimitBytes
			out.WorstMem = c
		}
		// Memory in absolute terms is the one figure that does add up across
		// replicas — that is what the service is costing the cluster.
		out.MemBytes += u.MemBytes
	}
	return out, out.Measured > 0
}

// healthBadge names a failing healthcheck on a row. Healthy and un-checked
// containers get nothing: the badge exists to contradict the running/desired
// count, and a badge on every row would stop doing that.
func healthBadge(h clusterread.ServiceHealth) string {
	switch {
	case h.Unhealthy > 0:
		return fmt.Sprintf("  [red]✖ %d unhealthy[-]", h.Unhealthy)
	case h.Starting > 0:
		return fmt.Sprintf("  [yellow]◌ %d starting[-]", h.Starting)
	default:
		return ""
	}
}

// containerHealthBadge is the same marker for a single container leaf.
func containerHealthBadge(health string) string {
	switch health {
	case clusterread.HealthUnhealthy:
		return "  [red]✖ unhealthy[-]"
	case clusterread.HealthStarting:
		return "  [yellow]◌ starting[-]"
	default:
		return ""
	}
}

// healthColor adjusts a service row's colour for what the healthchecks say.
//
// This is the point of the whole feature: the row was coloured by running vs
// desired alone, so a service whose every container fails its probe still read
// as a calm "3/3" in aqua. A failing probe is degradation of the same kind as a
// missing replica, so it is coloured the same way — every container failing is
// as bad as none running.
func healthColor(base tcell.Color, h clusterread.ServiceHealth) tcell.Color {
	switch {
	case h.Unhealthy == 0:
		return base
	case h.Unhealthy >= h.Checked():
		return tcell.ColorRed
	default:
		return tcell.ColorOrange
	}
}
