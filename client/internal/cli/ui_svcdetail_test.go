// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"regexp"
	"strings"
	"testing"

	"github.com/rivo/tview"

	"swarmexec/client/internal/imageref"
	"swarmexec/client/internal/resolve"
	"swarmexec/internal/dockerfmt"
)

// stripTags removes the colour tags from a tagged line, leaving the text as it
// appears on screen.
func stripTags(s string) string { return colourTag.ReplaceAllString(s, "") }

var colourTag = regexp.MustCompile(`\[[a-z]*\]|\[-\]`)

func TestTheServiceDetailShowsImageAndPorts(t *testing.T) {
	s := resolve.Service{Name: "web", Image: "nginx:1.27", Ports: "*:80->80/tcp"}
	got := serviceDetailLines(s, " (1.4.0) ↑", 120, false)
	if !strings.Contains(got[0], "nginx:1.27 (1.4.0) ↑") {
		t.Errorf("line 1 = %q, want the image with its annotation", got[0])
	}
	if !strings.Contains(got[1], "*:80->80/tcp") {
		t.Errorf("line 2 = %q, want the published ports", got[1])
	}
}

func TestTheServiceDetailKeepsItsSecondLineWithoutPorts(t *testing.T) {
	s := resolve.Service{Name: "web", Image: "nginx:1.27"}
	got := serviceDetailLines(s, "", 120, false)
	if strings.TrimSpace(got[1]) != "" {
		t.Errorf("line 2 = %q, want it blank for a service that publishes nothing", got[1])
	}
}

// Review Focus 1.
func TestTheServiceDetailDashesAnEmptyImage(t *testing.T) {
	got := serviceDetailLines(resolve.Service{Name: "web"}, "", 120, false)
	if v := strings.TrimPrefix(stripTags(got[0]), "image  "); v != "-" {
		t.Errorf("line 1 value = %q, want exactly a dash for a service with no image", v)
	}
}

func TestTheServiceDetailElidesOnlyWhenItMustAndMarksTheCut(t *testing.T) {
	long := "registry.logle.io/internal-tools/cloud-prices-idealo/admin:c0996582"
	whole := serviceDetailLines(resolve.Service{Image: long}, "", 120, false)
	if !strings.Contains(whole[0], long) {
		t.Errorf("at width 120 = %q, want the reference whole", whole[0])
	}
	cut := serviceDetailLines(resolve.Service{Image: long}, "", 40, false)
	if !strings.Contains(cut[0], imageref.Ellipsis) {
		t.Errorf("at width 40 = %q, want the cut marked", cut[0])
	}
	if w := tview.TaggedStringWidth(cut[0]); w > 40 {
		t.Errorf("line 1 is %d columns wide, want at most 40", w)
	}
}

// Review Focus 2.
func TestTheServiceDetailSurvivesAWidthTooSmallForItsLabel(t *testing.T) {
	s := resolve.Service{Image: "nginx:1.27", Ports: "*:80->80/tcp"}
	for _, w := range []int{0, 1, detailLabelWidth, detailLabelWidth + 1} {
		got := serviceDetailLines(s, "", w, false)
		for i, line := range got {
			if n := tview.TaggedStringWidth(line); n > max(w, 0) {
				t.Errorf("width %d: line %d is %d columns wide", w, i+1, n)
			}
		}
	}
	// The other half: where it fits, the values are there.
	got := serviceDetailLines(s, "", 40, false)
	if !strings.Contains(stripTags(got[0]), "nginx:1.27") {
		t.Errorf("width 40: line 1 = %q, want the image", got[0])
	}
	if !strings.Contains(stripTags(got[1]), "*:80->80/tcp") {
		t.Errorf("width 40: line 2 = %q, want the ports", got[1])
	}
	// Ports clamp at a narrow width: cut, never wider than the line.
	narrow := serviceDetailLines(resolve.Service{Image: "x", Ports: "*:8080->8080/tcp"}, "", detailLabelWidth+6, false)
	if n := tview.TaggedStringWidth(narrow[1]); n > detailLabelWidth+6 || !strings.Contains(stripTags(narrow[1]), "*:8080") {
		t.Errorf("narrow ports line = %q (%d columns), want a clamped but present value", narrow[1], n)
	}
}

func TestTheContainerDetailInheritsTheImageAndNamesItsNode(t *testing.T) {
	s := resolve.Service{Name: "web", Image: "nginx:1.27"}
	c := resolve.Candidate{Service: "web", NodeName: "node-2", ContainerID: "3f9a2b7c1d4e5f60"}
	got := containerDetailLines(s, "", c, 120, false)
	if !strings.Contains(got[0], "nginx:1.27") {
		t.Errorf("line 1 = %q, want the service's image", got[0])
	}
	if !strings.Contains(got[1], "node-2") || !strings.Contains(got[1], dockerfmt.ShortID(c.ContainerID)) {
		t.Errorf("line 2 = %q, want the node and the short container id", got[1])
	}
}

// Review Focus 5: the service vanished between the render and the cursor move.
func TestTheContainerDetailDashesAServiceItCannotFind(t *testing.T) {
	c := resolve.Candidate{Service: "gone", NodeName: "node-2", ContainerID: "3f9a2b7c1d4e"}
	got := containerDetailLines(resolve.Service{}, "", c, 120, false)
	if v := strings.TrimPrefix(stripTags(got[0]), "image  "); v != "-" {
		t.Errorf("line 1 value = %q, want exactly a dash rather than a panic or a blank", v)
	}
	if !strings.Contains(got[1], "node-2") {
		t.Errorf("line 2 = %q, the node is known even when the service is not", got[1])
	}
}
