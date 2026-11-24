// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"strings"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"

	"swarmexec/client/internal/imageref"
	"swarmexec/client/internal/resolve"
	"swarmexec/internal/dockerfmt"
)

// detailLabelWidth is the width of the label field of a detail line, the gap
// to the value included.
const detailLabelWidth = 7

// serviceDetailLines renders the two lines of the detail block under the
// service tree: the image with its version annotation, and the published
// ports. It is always exactly two lines, the second blank when the service
// publishes nothing, so the block never changes height as the cursor moves.
// Each line is tagged and at most width columns wide.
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
// about 120 columns and a narrow terminal cannot show that on one line, but
// two lines hold about 2*(width-detailLabelWidth) columns, which clears it on
// any ordinary terminal. Beyond that the second line ends in a marked cut, as
// everywhere else. A value that fits on line 1 leaves
// line 2 alone.
func serviceDetailLines(s resolve.Service, suffix string, width int, full bool) [2]string {
	out, _ := serviceDetail(s, suffix, width, full)
	return out
}

// serviceDetail is serviceDetailLines plus whether line 2 carries the
// continuation of the image, so a container leaf knows its node line yields.
func serviceDetail(s resolve.Service, suffix string, width int, full bool) ([2]string, bool) {
	avail := width - detailLabelWidth
	if avail < 1 {
		// Not even room for a value: a label alone says nothing.
		return [2]string{}, false
	}
	image := dockerfmt.OrDash(s.Image)
	var out [2]string
	if full && tview.TaggedStringWidth(image+suffix) > avail {
		head, rest := splitWidth(image+suffix, avail)
		if tview.TaggedStringWidth(rest) > avail {
			rest = clampWidth(rest, avail-1) + imageref.Ellipsis
			rest = clampWidth(rest, avail)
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
func containerDetailLines(s resolve.Service, suffix string, c resolve.Candidate, width int, full bool) [2]string {
	out, spilled := serviceDetail(s, suffix, width, full)
	avail := width - detailLabelWidth
	if avail < 1 || spilled {
		return out
	}
	node := dockerfmt.OrDash(c.NodeName) + "  " + dockerfmt.ShortID(c.ContainerID)
	out[1] = detailLine("node", clampWidth(node, avail))
	return out
}

// splitWidth cuts a plain string after the longest prefix of at most n columns.
func splitWidth(s string, n int) (head, rest string) {
	head = clampWidth(s, n)
	return head, s[len(head):]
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

// svcDetail is the two-line block under the service tree. It is dumb on
// purpose: Draw learns the real width and hands it to render, which returns the
// two tagged lines. Draw must not change any state, so nothing here calls
// SetText; the cursor swaps render and the next draw shows it.
type svcDetail struct {
	*tview.Box
	render func(width int) [2]string // never nil
}

func newSvcDetail() *svcDetail {
	d := &svcDetail{Box: tview.NewBox()}
	d.clear()
	return d
}

// setRender replaces what the block shows; a nil f blanks it.
func (d *svcDetail) setRender(f func(width int) [2]string) {
	if f == nil {
		f = blankDetail
	}
	d.render = f
}

// clear blanks the block while keeping its two lines of height.
func (d *svcDetail) clear() { d.render = blankDetail }

func blankDetail(int) [2]string { return [2]string{} }

// Draw prints the two lines inside the box's inner rectangle.
func (d *svcDetail) Draw(screen tcell.Screen) {
	d.Box.DrawForSubclass(screen, d)
	x, y, width, _ := d.GetInnerRect()
	for i, line := range d.render(width) {
		tview.Print(screen, line, x, y+i, width, tview.AlignLeft, tcell.ColorDefault)
	}
}

// detailFor is the renderer for what the cursor stands on: a service, a
// container leaf, or anything else (a stack row, the placeholder of an empty
// list, no node), which gives a blank block rather than none, so the list does
// not jump while filtering.
func (t *treeTab) detailFor(n *tview.TreeNode) func(width int) [2]string {
	if n == nil {
		return blankDetail
	}
	st := t.st()
	switch ref := n.GetReference().(type) {
	case svcRef:
		s := st.byName[ref.name]
		suffix := t.versionSuffixFor(s)
		return func(w int) [2]string { return serviceDetailLines(s, suffix, w, t.imageFull) }
	case resolve.Candidate:
		s := st.byName[ref.Service]
		suffix := t.versionSuffixFor(s)
		return func(w int) [2]string { return containerDetailLines(s, suffix, ref, w, t.imageFull) }
	}
	return blankDetail
}
