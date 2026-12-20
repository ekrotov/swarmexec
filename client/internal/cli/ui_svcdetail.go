// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"fmt"
	"strings"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"

	"swarmshell/client/internal/clusterread"
	"swarmshell/client/internal/imageref"
	"swarmshell/client/internal/resolve"
	"swarmshell/client/internal/swarmops"
	"swarmshell/internal/dockerfmt"
)

// detailLabelWidth is the width of the label field of a detail line, the gap
// to the value included.
const detailLabelWidth = 7

// detailAvail is the columns a detail line's value may take in a block width
// wide. It is the one place that subtracts the label, so the narrow block, the
// container leaf and the box cannot disagree about it.
func detailAvail(width int) int { return width - detailLabelWidth }

// The geometry of the detail block. Both layouts frame it, so both pay
// detailFrameCost, and the threshold that moves it beside the tree is the
// space the tree needs plus the space the framed box needs.
//
// Every figure here was MEASURED, not guessed, by rendering a realistic
// cluster and a realistic detail (a stack of three services with replicas,
// usage readings, a health marker and an update marker; the image reference
// "registry.logle.io/internal-tools/cloud-prices-idealo/admin:c0996582" with
// the annotation " (2.11.1) ↑ 2.12.0", 85 columns in all).
//
// To re-derive the 101: draw that tree onto a simulation screen far wider than
// it needs (300 columns, so nothing is clipped) and take the width of the
// widest row it draws. To re-derive the 41: call serviceDetailLines on that
// reference at falling widths and note the last width whose output still
// carries the final path element and the tag whole — one column less and
// imageref.Elide starts eating the tag.
const (
	// detailContentLines is the height of the block under the tree: the image
	// line and the ports (or node) line. The narrow layout is exactly these
	// two, whatever else the box beside the tree may grow.
	detailContentLines = 2

	// detailFrameCost is what SetBorder(true) takes off each axis — one row
	// above and below, one column left and right. GetInnerRect already
	// subtracts it, so it is named here only because the layout has to budget
	// for it: the block's fixed height and the threshold both include it.
	detailFrameCost = 2

	// detailNarrowHeight is the rows the framed block takes under the tree.
	detailNarrowHeight = detailContentLines + detailFrameCost

	// detailNarrowMinHeight is the panel height below which the block under
	// the tree is not drawn at all: it must leave the tree two rows, the
	// cursor row and one of context. The block's height is fixed and the
	// tree's is what is left, which tview computes as a negative number on a
	// very low terminal — and a negative height moves the fixed block UP, over
	// whatever sits above the panel (the tab bar). Clamping the index does not
	// help, the rect itself is wrong; so under this height the layout is the
	// tree alone, and the full reference is still a keypress away in inspect.
	detailNarrowMinHeight = detailNarrowHeight + 2

	// detailSideInnerMin is the narrowest USABLE width the box beside the tree
	// may have. Measured on the reference above: at 41 columns the final path
	// element and the tag survive whole ("…/admin:c0996582 (2.11.1) ↑ 2.12.0")
	// and only the registry host is elided; at 40 imageref.Elide starts eating
	// the tag itself, which is the part an operator identifies the image by —
	// that would make the move a regression rather than a trade. A realistic
	// ports line ("*:8080->8080/tcp, *:8443->8443/tcp", 34 columns + the
	// 7-column label) needs the same 41, and a node line needs 33, so 41
	// covers every line the block draws today.
	//
	// The box is still narrower than the strip it replaces, and on a very long
	// reference it elides where the strip would not. That is the trade the
	// move makes: two rows of list for the registry host on one line. The full
	// reference stays one keypress away (D, and inspect).
	detailSideInnerMin = 41

	// detailSideWidth is the box's allocated width, the frame included.
	detailSideWidth = detailSideInnerMin + detailFrameCost

	// treeRowMinWidth is what the tree itself needs. Measured as the widest row
	// a realistic cluster draws: 101 columns — tview's indentation for a
	// service row under a stack, the fold marker, the docker service ls-style
	// cells, the health marker, both usage cells and the update marker, which
	// is the row that reaches furthest right. tview clips rather than wraps, so below this the
	// readings at the end of the row are what falls off, and those are the
	// reason to look at the tab at all.
	//
	// The figure holds while a container leaf is no longer than the service
	// row in front of its readings. The readings of both row types share one
	// column (treeTab.alignUsage), so a leaf that is the longer of the two
	// widens every service row by max(0, leaf text + 1 - service text)
	// columns. Measured on three services named cloud-prices-admin, -api and
	// -worker, six unhealthy leaves, slots and uptimes of 12 days: no extra
	// column with a 2-character node name, 3 with "docker3v2", 14 with a
	// 20-character one. The threshold is not raised for that: a cluster with
	// long node names has a wider tree, and the figure stays what the
	// reference cluster needs, as it always was.
	treeRowMinWidth = 101

	// detailSideMinWidth is the narrowest width the TAB can be given and still
	// put the detail beside the tree instead of under it — the tab's width,
	// never the screen's: the context sidebar is its own full-height column
	// beside the tab, so measuring the screen would switch while the sidebar
	// is shown and squeeze the box by the sidebar's 17 to 31 columns.
	//
	// 101 + 43 = 144: the first width at which neither half is short of what
	// it was measured to need. The design's guide figure was ~130; it
	// reproduces as the same arithmetic with the health marker left out (86 +
	// 43), and the health marker is 15 columns that appear exactly when an
	// operator most needs the readings it sits in front of.
	detailSideMinWidth = treeRowMinWidth + detailSideWidth
)

// serviceDetailLines renders the two lines of the detail block: the image with
// its version annotation, and the published ports. It is always exactly two
// lines, the second blank when the service publishes nothing, so the block
// never changes height as the cursor moves. Each line is tagged and at most
// width columns wide.
//
// It returns a slice rather than a [2]string because the block beside the tree
// has room for more than two lines; this renderer does not use it, and the
// width it is handed is the block's, not the tab's, in either layout.
//
// Why a long reference is shortened, and how. An image reference is a URL an
// operator can make as long as they like, which is why it left the service row:
// one 72-column registry path with a nested namespace set the column for every
// row and pushed the readings off the edge, under the context sidebar. Here
// only this one line suffers, and the limit is the width the block is actually
// drawn at, not a constant. Past it imageref.Elide drops the namespace and marks
// the cut; the full reference is still one keypress away in inspect, and the
// image_full key (D) lifts the shortening for the digest a shortened reference
// cannot show: Elide cuts the hex to twelve characters, and a digest one cannot
// read in full is not a digest.
//
// full is the state of the image_full key. It changes where a value goes, not
// the order in which parts are dropped: a reference too wide for line 1 is
// split at the column limit and its continuation takes line 2, indented under
// the value and without a label, in place of the ports. The height stays two
// lines, which is why "uncapped" is not on offer: a digest-pinned reference is
// about 120 columns and a narrow terminal has no line that long, but two hold
// about 2*(width-detailLabelWidth) columns. Beyond that the second line starts
// with a marked cut in the middle of the reference, so both the registry and the
// tag stay readable. A value that fits on line 1 leaves
// line 2 alone.
//
// What that clears depends on where the block sits, because width is the
// BLOCK's, not the terminal's. Under the tree it is nearly the whole terminal
// and two lines hold ~220 columns, so D shows a digest-pinned reference whole.
// Beside the tree the box is detailSideWidth and two lines hold about 68, so D
// there ends in a marked cut and the whole reference has to be read in inspect
// (raw json). That is part of the trade detailSideMinWidth weighs: the box
// buys the list two rows and costs the longest references their last columns.
func serviceDetailLines(s resolve.Service, suffix string, width int, full bool) []string {
	out, _ := serviceDetail(s, suffix, width, full)
	return out
}

// serviceDetail is serviceDetailLines plus whether line 2 carries the
// continuation of the image, so a container leaf knows its node line yields.
func serviceDetail(s resolve.Service, suffix string, width int, full bool) ([]string, bool) {
	avail := detailAvail(width)
	if avail < 1 {
		// Not even room for a value: a label alone says nothing.
		return make([]string, detailContentLines), false
	}
	image := dockerfmt.OrDash(s.Image)
	out := make([]string, detailContentLines)
	if all := image + suffix; full && tview.TaggedStringWidth(all) > avail {
		head, rest := splitWidth(all, avail)
		if tview.TaggedStringWidth(rest) > avail {
			// Longer than both lines hold. The cut goes in the MIDDLE: line 1
			// keeps the start (the registry) and line 2 keeps the end, which
			// is where the tag and the annotation are. Cutting the end, as
			// the first version did, broke the promise Elide makes that the
			// tag is never cut, for exactly the references that make the
			// operator press D. A tag followed by a full digest wider than
			// the line still loses its tag; that is the one case left, and
			// the digest is what such a reference is identified by.
			tail := tailWidth(all, avail-1)
			if tag := imageref.Tag(image); tag != "" && !strings.Contains(tail, ":"+tag) {
				// The annotation would push the tag off the line; the tag
				// is what identifies the image, the annotation is a hint.
				tail = tailWidth(image, avail-1)
			}
			rest = imageref.Ellipsis + tail
		}
		out[0] = detailLine("image", head)
		out[1] = detailLine("", rest)
		return out, true
	}
	// Elide only the reference and keep the annotation whole: the version
	// hint is short and is what the operator looks for next to the image.
	if sw := tview.TaggedStringWidth(suffix); sw > 0 && avail-sw >= 8 {
		image = imageref.Elide(image, avail-sw) + suffix
	} else {
		image = imageref.Elide(image+suffix, avail)
	}
	out[0] = detailLine("image", clampWidth(image, avail))
	if s.Ports != "" {
		out[1] = detailLine("ports", clampWidth(s.Ports, avail))
	}
	return out, false
}

// containerDetailLines renders the detail block for a container leaf: line 1 is
// the service's image line, since a container runs its service's image, and
// line 2 names the node and the short container id. A zero resolve.Service (the
// service vanished since the render) gives a dashed image, not a panic. Like
// serviceDetailLines, each line is at most width columns wide; with full set a
// long reference displaces the node line the way it displaces the ports.
func containerDetailLines(s resolve.Service, suffix string, c resolve.Candidate, width int, full bool) []string {
	out, spilled := serviceDetail(s, suffix, width, full)
	avail := detailAvail(width)
	if avail < 1 || spilled {
		return out
	}
	node := dockerfmt.OrDash(c.NodeName) + "  " + dockerfmt.ShortID(c.ContainerID)
	out[1] = detailLine("node", clampWidth(node, avail))
	return out
}

// splitWidth cuts a plain string after the longest prefix of at most n columns.
// It cuts the BYTES of s at a rune boundary, so head+rest == s whatever s
// holds: an invalid byte is one column (tview draws it as U+FFFD) and stays
// where it was, instead of becoming a three-byte replacement character that
// makes a length taken from a rune copy overrun s.
func splitWidth(s string, n int) (head, rest string) {
	cut := 0
	for i := range s {
		if tview.TaggedStringWidth(s[:i]) > n {
			break
		}
		cut = i
	}
	if tview.TaggedStringWidth(s) <= n {
		cut = len(s)
	}
	return s[:cut], s[cut:]
}

// tailWidth is the counterpart of clampWidth from the other end: the longest
// suffix of s that is at most n columns wide.
func tailWidth(s string, n int) string {
	for i := range s {
		if tview.TaggedStringWidth(s[i:]) <= n {
			return s[i:]
		}
	}
	return ""
}

// detailLine pads the dimmed label to detailLabelWidth and appends the value
// in the default colour.
func detailLine(label, value string) string {
	pad := max(detailLabelWidth-len(label), 0)
	return "[gray]" + label + strings.Repeat(" ", pad) + "[-]" + value
}

// clampWidth cuts a plain string to at most n columns. imageref.Elide gives
// up below 8 columns, so the last word on the line's width is ours.
func clampWidth(s string, n int) string {
	r := []rune(s)
	for len(r) > 0 && tview.TaggedStringWidth(string(r)) > n {
		r = r[:len(r)-1]
	}
	return string(r)
}

// svcDetail is the detail block for the row under the cursor — under the tree
// on an ordinary terminal, a box to its right on a wide one (see treePanel).
// It is dumb on purpose: Draw learns the real width and hands it to render,
// which returns the tagged lines. Draw must not change any state, so nothing
// here calls SetText; the cursor swaps render and the next draw shows it.
type svcDetail struct {
	*tview.Box
	render func(width int) []string // never nil
	// beside is whether the block is drawn in the box beside the tree. The
	// panel sets it in layOut, before the block draws, and the renderer
	// reads it: the narrow block and the box are two renderers by design.
	beside bool
}

// newSvcDetail builds the block, framed.
//
// The frame is a separator, not decoration. Unframed, the shipped panel read
// as one undifferentiated surface — tree, detail and footer with nothing to
// say where one ended and the next began, which is what the operator reported
// on seeing it. A single rule line and a colour-only treatment were the other
// two answers put to them; the frame is the one they chose.
//
// The two rows it costs were argued over: they come off the list, and the list
// is the tab. They are paid because a block that cannot be told from the rows
// above it is not read at all, and because the same two rows come back — four
// of them — on any terminal wide enough to put the block beside the tree.
//
// The same frame is used in both layouts on purpose. One visual language, so
// moving the block beside the tree changes where it is and nothing else.
func newSvcDetail() *svcDetail {
	d := &svcDetail{Box: tview.NewBox()}
	d.SetBorder(true).SetBorderColor(palette.border)
	d.clear()
	return d
}

// setRender replaces what the block shows; a nil f blanks it.
func (d *svcDetail) setRender(f func(width int) []string) {
	if f == nil {
		f = blankDetail
	}
	d.render = f
}

// clear blanks the block while keeping its two lines of height.
func (d *svcDetail) clear() { d.render = blankDetail }

func blankDetail(int) []string { return make([]string, detailContentLines) }

// Draw prints the rendered lines inside the box's inner rectangle — inside,
// so the frame is already accounted for: the width handed to render is the
// usable width, not the allocated one.
//
// A renderer that returns more lines than the box is tall has them dropped
// rather than drawn over the frame or over the tree beside it. Under the tree
// the box is detailNarrowHeight and the lines are two, so nothing is dropped;
// the guard is for the box beside the tree, which is as tall as the tab.
func (d *svcDetail) Draw(screen tcell.Screen) {
	d.Box.DrawForSubclass(screen, d)
	x, y, width, height := d.GetInnerRect()
	for i, line := range d.render(width) {
		if i >= height {
			return
		}
		tview.Print(screen, line, x, y+i, width, tview.AlignLeft, tcell.ColorDefault)
	}
}

// MouseHandler declines every mouse event, deliberately.
//
// The block is not interactive: it shows what the cursor in the tree stands on
// and has no state of its own to point at, so it must never hold the focus.
// tview's default Box.MouseHandler would give it exactly that — it consumes
// MouseLeftDown inside the primitive's rect by focusing it, and Flex offers an
// event to each child until one consumes it, so a click the tree declines (not
// in its rect) landed here. This block has no InputHandler and the
// application's global keys are Ctrl-C and the help key alone, so that one
// click left j/k, Enter, the tab digits and D doing nothing until the operator
// clicked back onto the tree. Mouse input is on by default, and beside the
// tree this block is a 43-column, full-height target on the right half of the
// screen — where a mouse lands.
//
// Declining leaves the click with the Flex, which drops it, and the keyboard
// where it was. It is wrapped like every other mouse override in this package,
// so a SetMouseCapture on the block would still be consulted rather than
// silently dead.
func (d *svcDetail) MouseHandler() func(tview.MouseAction, *tcell.EventMouse, func(p tview.Primitive)) (bool, tview.Primitive) {
	return d.WrapMouseHandler(func(tview.MouseAction, *tcell.EventMouse, func(p tview.Primitive)) (bool, tview.Primitive) {
		return false, nil
	})
}

// treePanel is the Stacks/Services tab's body: the tree and the detail block,
// laid out under one another or side by side. It decides which at Draw time,
// because that is when tview first knows the size — and it measures the width
// the TAB was given (its own rect), never the screen's: the context sidebar is
// a full-height column beside the tab, so the screen is wider than the tab by
// however much the sidebar takes.
//
// No hysteresis band, deliberately. The decision is a pure function of the
// width this primitive is handed, and that width does not depend on the
// decision: the sidebar is sized from the SCREEN in the root layout's draw
// func, before any child draws, so nothing the panel does can change its own
// width on the next frame. With no feedback there is nothing to oscillate, and
// a band would only make the layout lag the drag. If a terminal is ever found
// that flickers here, a band belongs in layOut with the reason in this comment.
type treePanel struct {
	*tview.Flex
	tree   *tview.TreeView
	detail *svcDetail
	// beside and withBlock are the layout currently configured, so a resize
	// that crosses neither threshold rebuilds nothing.
	beside    bool
	withBlock bool
}

func newTreePanel(tree *tview.TreeView, detail *svcDetail) *treePanel {
	p := &treePanel{Flex: tview.NewFlex(), tree: tree, detail: detail}
	// Built narrow, not empty: the application focuses this primitive before
	// the first frame is ever drawn, and an empty Flex has no item to pass
	// that focus on to.
	p.layOut(false, true)
	return p
}

func (p *treePanel) Draw(screen tcell.Screen) {
	_, _, width, height := p.GetRect()
	p.layOut(width >= detailSideMinWidth, height >= detailNarrowMinHeight)
	p.Flex.Draw(screen)
}

// layOut (re)builds the Flex for one of the two layouts.
//
// It touches no focus. tview's application holds the focused primitive itself
// — Flex.Focus only delegates, once, when the panel is focused — so rebuilding
// the item list mid-draw cannot move the keyboard off the tree, and the tree
// is the same primitive in both layouts, cursor and all. Asking the
// application who has focus from inside a draw would deadlock (see
// sidebarFocused), so this does not ask.
//
// withBlock only matters under the tree: beside it the box is as tall as the
// tab, and a height too low for the stacked block is a height the tree wants
// whole (see detailNarrowMinHeight).
func (p *treePanel) layOut(beside, withBlock bool) {
	withBlock = withBlock || beside
	if beside == p.beside && withBlock == p.withBlock && p.GetItemCount() > 0 {
		return
	}
	p.beside = beside
	p.withBlock = withBlock
	p.detail.beside = beside
	p.Clear()
	if beside {
		p.SetDirection(tview.FlexColumn).
			AddItem(p.tree, 0, 1, true).
			AddItem(p.detail, detailSideWidth, 0, false)
		return
	}
	p.SetDirection(tview.FlexRow).AddItem(p.tree, 0, 1, true)
	if withBlock {
		p.AddItem(p.detail, detailNarrowHeight, 0, false)
	}
}

// detailFor is the renderer for what the cursor stands on: a service, a
// container leaf, or anything else (a stack row, the placeholder of an empty
// list, no node), which gives a blank block rather than none, so the list does
// not jump while filtering.
func (t *treeTab) detailFor(n *tview.TreeNode) func(width int) []string {
	if n == nil {
		return blankDetail
	}
	st := t.st()
	switch ref := n.GetReference().(type) {
	case svcRef:
		s := st.byName[ref.name]
		suffix := t.versionSuffixFor(s)
		return func(w int) []string {
			if !t.detail.beside {
				return serviceDetailLines(s, suffix, w, t.imageFull)
			}
			// Read at draw time, not captured: usage refreshes under a
			// cursor that has not moved. The pointers inside su point into
			// st.cands, which is only ever replaced wholesale and is consumed
			// here, within this one render.
			su, _ := serviceUsage(t.u.usage, st.cands, ref.name)
			return serviceBoxLines(s, suffix, w, t.imageFull, su)
		}
	case resolve.Candidate:
		s := st.byName[ref.Service]
		suffix := t.versionSuffixFor(s)
		return func(w int) []string {
			if !t.detail.beside {
				return containerDetailLines(s, suffix, ref, w, t.imageFull)
			}
			u, ok := t.u.usage[ref.ContainerID]
			return containerBoxLines(s, suffix, ref, w, t.imageFull, u, ok)
		}
	}
	return blankDetail
}

// serviceBoxLines is the box's renderer for a service: the two lines of the
// narrow block, the coverage when it is incomplete, then one line per resource.
//
// The row folds a service to its worst replica per resource and keeps nothing
// of where that came from. The box says what a scannable row cannot: what the
// percentage is OF (90% of a 256MiB limit is about to be OOM-killed, 90% of a
// node is another conversation) and which replica, on which node, holds it.
// CPU and memory peak independently, so each line names its own replica and
// the denominator of THAT replica; one shared "worst" line would name a
// replica that is worst at nothing.
//
// Accepted gap in the row, recorded here so the next round sees it: when only
// some replicas answered, the row shows the worst of what WAS measured with no
// hint that one is missing, and the unmeasured replica could be the one at
// 99%. The row has no room for that; the "seen" line is where it shows.
//
// Why "seen" comes BEFORE the readings and not after them, where it was first
// written. Draw stops at the box's height and drops whatever is left, from the
// bottom — so last meant first to go, and on a 12-row terminal (four rows of
// chrome, two of frame, six lines of box) the coverage line was the one line
// that vanished, silently, while every other cut in this panel is marked. It
// is a caveat about the numbers that follow, so stating it first both reads
// correctly and costs nothing: what a short box now drops is a replica
// continuation line, whose resource line above it still carries the figure.
func serviceBoxLines(s resolve.Service, suffix string, width int, full bool, su svcUsage) []string {
	out, _ := serviceDetail(s, suffix, width, full)
	avail := detailAvail(width)
	if avail < 1 {
		return out
	}
	if su.Measured > 0 && su.Measured < su.Total {
		out = append(out, detailLine("seen", clampWidth(fmt.Sprintf("%d of %d replicas measured", su.Measured, su.Total), avail)))
	}
	out = append(out, usageBoxLine("cpu", su.CPUReady && su.WorstCPU != nil, su.CPURatio, cpuDenominator(su.containerUsage), su.WorstCPU, avail)...)
	// A non-nil WorstMem only means some replica answered: memory has no ready
	// flag, so it is set even at ratio 0. It is a measurement, not an alarm.
	out = append(out, usageBoxLine("mem", su.WorstMem != nil, su.MemRatio, memDenominator(su.containerUsage), su.WorstMem, avail)...)
	return out
}

// containerBoxLines is the box's renderer for a container leaf: the leaf's own
// readings, not the folded ones, and no replica to name since the leaf is it.
func containerBoxLines(s resolve.Service, suffix string, c resolve.Candidate, width int, full bool, u containerUsage, measured bool) []string {
	out := containerDetailLines(s, suffix, c, width, full)
	avail := detailAvail(width)
	if avail < 1 {
		return out
	}
	out = append(out, usageBoxLine("cpu", measured && u.CPUReady, u.CPURatio, cpuDenominator(u), nil, avail)...)
	out = append(out, usageBoxLine("mem", measured, u.MemRatio, memDenominator(u), nil, avail)...)
	return out
}

// usageBoxLine is one resource: the ratio (coloured like the row) and what it
// is of, then, when there is a replica to name, a continuation line under the
// value with that replica and its node. "not measured" stands in for the whole
// value when there is no reading, so an absence never reads as 0%.
//
// The replica has its own line, as in the design's mockup, because appended to
// the percentage it did not fit: at the narrowest box the value area is 34
// columns and "50% of 2-core limit · #1 on docker3v2" is 37. The continuation
// is the same shape serviceDetail uses for an image that overflows: an empty
// label, the value indented under the value above. The one cut that remains is
// a node name too long for a whole line, and it is marked like an elided image
// reference, so an operator can tell a whole name from a cut one.
func usageBoxLine(label string, measured bool, ratio float64, denom string, from *resolve.Candidate, avail int) []string {
	if !measured {
		return []string{detailLine(label, "not measured")}
	}
	pct := clusterread.FormatRatio(ratio)
	rest := clampWidth(" of "+denom, max(avail-len(pct), 0))
	if c := usageColor(levelOf(ratio)); c != "" {
		pct = "[" + c + "]" + pct + "[-]"
	}
	out := []string{detailLine(label, pct+rest)}
	if from == nil {
		return out
	}
	// The slot cell comes from slotText, the same function the leaf label uses,
	// so the two surfaces cannot drift: a global service's task carries Slot 0
	// (resolve fills no slot for one), and "slot 0 on node-a" would name a
	// replica that does not exist. slotText is empty for those, and then the
	// node name is the whole answer — which is exactly what the line is for,
	// saying WHICH replica this reading came from.
	who := dockerfmt.OrDash(from.NodeName)
	if slot := slotText(*from); slot != "" {
		who = slot + " on " + who
	}
	if tview.TaggedStringWidth(who) > avail {
		who = clampWidth(who, max(avail-1, 0)) + imageref.Ellipsis
		who = clampWidth(who, avail)
	}
	return append(out, detailLine("", who))
}

// cpuDenominator names what a CPU ratio was computed against.
func cpuDenominator(u containerUsage) string {
	if u.CPULimited {
		return fmt.Sprintf("%g-core limit", u.CPULimitCores)
	}
	if u.CPULimitCores == 1 {
		return "node's 1 core"
	}
	if u.CPULimitCores > 0 {
		return fmt.Sprintf("node's %g cores", u.CPULimitCores)
	}
	return "node's cores"
}

// memDenominator is cpuDenominator for memory.
func memDenominator(u containerUsage) string {
	size := swarmops.FormatMemBytes(u.MemLimitBytes)
	switch {
	case u.MemLimited && size != "":
		return size + " limit"
	case size != "":
		return "node's " + size
	}
	return "node memory"
}
