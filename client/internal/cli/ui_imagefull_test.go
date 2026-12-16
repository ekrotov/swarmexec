// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"strings"
	"testing"

	"github.com/rivo/tview"

	"swarmshell/client/internal/imageref"
	"swarmshell/client/internal/resolve"
)

// digestPinned is the case the shortened cell cannot serve: the hex is the
// whole point of the reference, and Elide cuts it to twelve characters.
const digestPinned = "registry.logle.io/internal-tools/cloud-prices-idealo/admin@sha256:" +
	"3f1a9c7e5b2d48a6f0c3e9b17d4a52c8e6f0b3d719a4c5e82f6b0d13a7c9e4f25"

// A reference too long for the block is shortened and marked as such, at the
// width the block is drawn at. With the image_full key on, the same reference
// is read in full across both lines (next test).
func TestTheDetailLineShortensADigestPinnedImageAndMarksTheCut(t *testing.T) {
	s := resolve.Service{Name: "admin", Image: digestPinned}
	got := serviceDetailLines(s, "", 60, false)[0]
	if !strings.Contains(got, imageref.Ellipsis) {
		t.Errorf("image line = %q, want it marked as shortened", got)
	}
	if strings.Contains(got, digestPinned) {
		t.Errorf("image line = %q, want the digest shortened", got)
	}
	if w := tview.TaggedStringWidth(got); w > 60 {
		t.Errorf("image line is %d columns wide, want at most 60: %q", w, got)
	}
}

// The version annotation rides along whatever the key says: it is the one part
// that is appended rather than elided, and dropping it would be easy to miss.
func TestTheDetailLineKeepsTheVersionAnnotationWithTheKeyOn(t *testing.T) {
	s := resolve.Service{Name: "web", Image: "nginx:1.27"}
	got := serviceDetailLines(s, " (1.4.0) ↑", 80, true)[0]
	if want := "nginx:1.27 (1.4.0) ↑"; !strings.Contains(got, want) {
		t.Errorf("image line = %q, want it to contain %q", got, want)
	}
}

// The case the key exists for: the whole digest, readable, at a width where the
// shortened line has to cut the hex to twelve characters.
func TestTheFullKeyKeepsTheWholeDigestReadableAcrossTheBlock(t *testing.T) {
	s := resolve.Service{Name: "admin", Image: digestPinned}
	got := serviceDetailLines(s, "", 90, true)
	hex := strings.TrimPrefix(digestPinned[strings.Index(digestPinned, "sha256:"):], "sha256:")
	joined := strings.TrimPrefix(stripTags(got[0]), "image  ") + strings.TrimLeft(stripTags(got[1]), " ")
	if joined != digestPinned || !strings.Contains(joined, hex) {
		t.Errorf("block = %q / %q, want the whole digest-pinned reference", got[0], got[1])
	}
	if strings.Contains(joined, imageref.Ellipsis) {
		t.Errorf("block = %q, want no cut", joined)
	}
}
