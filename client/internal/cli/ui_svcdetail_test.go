// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"strings"
	"testing"

	"github.com/rivo/tview"

	"swarmexec/client/internal/imageref"
	"swarmexec/client/internal/resolve"
)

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
	if !strings.Contains(got[0], "-") {
		t.Errorf("line 1 = %q, want a dash for a service with no image", got[0])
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
	for _, w := range []int{0, 1, detailLabelWidth, detailLabelWidth + 1} {
		got := serviceDetailLines(resolve.Service{Image: "nginx:1.27"}, "", w, false)
		for i, line := range got {
			if n := tview.TaggedStringWidth(line); n > max(w, 0) {
				t.Errorf("width %d: line %d is %d columns wide", w, i+1, n)
			}
		}
	}
}
