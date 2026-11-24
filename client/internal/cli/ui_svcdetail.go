// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"strings"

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
// full is the state of the image_full key. It changes nothing yet; a later
// task gives it meaning by laying a long reference across both lines. It is
// taken now so the signature does not move twice.
func serviceDetailLines(s resolve.Service, suffix string, width int, full bool) [2]string {
	_ = full
	avail := width - detailLabelWidth
	if avail < 1 {
		// Not even room for a value: a label alone says nothing.
		return [2]string{}
	}
	image := dockerfmt.OrDash(s.Image)
	// Elide only the reference and keep the annotation whole: the version
	// hint is short and is what the operator looks for next to the image.
	if sw := tview.TaggedStringWidth(suffix); sw > 0 && avail-sw >= 8 {
		image = imageref.Elide(image, avail-sw) + suffix
	} else {
		image = imageref.Elide(image+suffix, avail)
	}
	var out [2]string
	out[0] = detailLine("image", clampWidth(image, avail))
	if s.Ports != "" {
		out[1] = detailLine("ports", clampWidth(s.Ports, avail))
	}
	return out
}

// containerDetailLines renders the detail block for a container leaf: line 1 is
// the service's image line, since a container runs its service's image, and
// line 2 names the node and the short container id. A zero resolve.Service (the
// service vanished since the render) gives a dashed image, not a panic. Like
// serviceDetailLines, each line is at most width columns wide, and full is
// inert for now.
func containerDetailLines(s resolve.Service, suffix string, c resolve.Candidate, width int, full bool) [2]string {
	out := serviceDetailLines(s, suffix, width, full)
	avail := width - detailLabelWidth
	if avail < 1 {
		return out
	}
	node := dockerfmt.OrDash(c.NodeName) + "  " + dockerfmt.ShortID(c.ContainerID)
	out[1] = detailLine("node", clampWidth(node, avail))
	return out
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
