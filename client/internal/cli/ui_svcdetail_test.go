// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"regexp"
	"strings"
	"testing"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"

	"swarmexec/client/internal/imageref"
	"swarmexec/client/internal/resolve"
	"swarmexec/client/internal/swarmops"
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

// svcNodeNamed finds the service node of the given name in the tree, by its
// svcRef, and fails the test when there is none.
func svcNodeNamed(t *testing.T, tt *treeTab, name string) *tview.TreeNode {
	t.Helper()
	var found *tview.TreeNode
	tt.root.Walk(func(n, _ *tview.TreeNode) bool {
		if ref, ok := n.GetReference().(svcRef); ok && ref.name == name {
			found = n
			return false
		}
		return true
	})
	if found == nil {
		t.Fatalf("no service node named %q in the tree", name)
	}
	return found
}

func TestTheDetailFollowsTheCursor(t *testing.T) {
	svcs := []resolve.Service{
		{Name: "web", Mode: "replicated", Running: 1, Desired: 1, Image: "nginx:1.27", Ports: "*:80->80/tcp"},
		{Name: "db", Mode: "replicated", Running: 1, Desired: 1, Image: "postgres:16"},
	}
	u := treeUI("cs", svcs, nil)
	tt := u.treeTab()
	tt.render()
	// tview fires the changed callback while it draws (SetCurrentNode alone
	// does not), so each step draws the tree onto a simulation screen.
	screen := tcell.NewSimulationScreen("")
	if err := screen.Init(); err != nil {
		t.Fatal(err)
	}
	defer screen.Fini()
	tt.tree.SetRect(0, 0, 120, 20)
	for _, want := range []struct{ name, image string }{{"web", "nginx:1.27"}, {"db", "postgres:16"}, {"web", "nginx:1.27"}} {
		tt.tree.SetCurrentNode(svcNodeNamed(t, tt, want.name))
		tt.tree.Draw(screen)
		if got := tt.detail.render(120)[0]; !strings.Contains(got, want.image) {
			t.Errorf("detail for %q = %q, want %q", want.name, got, want.image)
		}
	}
}

// Review Focus 3.
func TestAStackRowHasNoDetail(t *testing.T) {
	svcs := []resolve.Service{{Name: "web", Mode: "replicated", Running: 1, Desired: 1, Image: "nginx:1.27", Stack: "front"}}
	u := treeUI("cs", svcs, nil)
	tt := u.treeTab()
	tt.render()
	stack := tt.root.GetChildren()[0]
	if !isStackNode(stack) {
		t.Fatal("expected a stack row at the top of the tree")
	}
	for i, line := range tt.detailFor(stack)(120) {
		if strings.TrimSpace(line) != "" {
			t.Errorf("stack detail line %d = %q, want it blank", i+1, line)
		}
	}
}

// Review Focus 4.
func TestAnEmptyFilterResultClearsTheDetail(t *testing.T) {
	u := treeUI("cs", []resolve.Service{
		{Name: "web", Mode: "replicated", Running: 1, Desired: 1, Image: "nginx:1.27"},
	}, nil)
	tt := u.treeTab()
	tt.render()
	// Guard: the detail really shows the service before the filter empties
	// the list, or a never-filled block would pass for a cleared one.
	if got := tt.detail.render(120)[0]; !strings.Contains(got, "nginx:1.27") {
		t.Fatalf("before the filter, detail = %q, want the image", got)
	}
	tt.st().filter = "nothing-matches-this"
	tt.render()
	for i, line := range tt.detail.render(120) {
		if strings.TrimSpace(line) != "" {
			t.Errorf("line %d = %q, want the detail blank when nothing is listed", i+1, line)
		}
	}
}

func TestTheFullKeyRunsALongReferenceOverBothLines(t *testing.T) {
	ref := "registry.logle.io/internal-tools/admin@sha256:" + strings.Repeat("a", 64)
	s := resolve.Service{Name: "admin", Image: ref, Ports: "*:9090->9090/tcp"}

	got := serviceDetailLines(s, "", 90, true)
	// Line 2 is indented under the value; the label field is not part of it.
	joined := strings.TrimPrefix(stripTags(got[0]), "image  ") + strings.TrimLeft(stripTags(got[1]), " ")
	if joined != ref {
		t.Errorf("both lines together = %q, want exactly the reference", joined)
	}
	if strings.Contains(stripTags(got[0])+stripTags(got[1]), "9090") {
		t.Error("the ports line must yield while the reference needs it")
	}
	if !strings.HasPrefix(stripTags(got[1]), strings.Repeat(" ", detailLabelWidth)) {
		t.Errorf("line 2 = %q, want the continuation indented under the value", got[1])
	}
	for i, line := range got {
		if n := tview.TaggedStringWidth(line); n > 90 {
			t.Errorf("line %d is %d columns wide, want at most 90", i+1, n)
		}
	}
}

func TestAReferenceThatFitsLeavesThePortsLineAlone(t *testing.T) {
	s := resolve.Service{Name: "web", Image: "nginx:1.27", Ports: "*:80->80/tcp"}
	got := serviceDetailLines(s, "", 90, true)
	if !strings.Contains(got[1], "*:80->80/tcp") {
		t.Errorf("line 2 = %q, want the ports: the image needed no second line", got[1])
	}
}

// Even two lines run out eventually; the cut is still marked.
func TestTwoLinesAreStillNotInfinite(t *testing.T) {
	ref := "registry.logle.io/" + strings.Repeat("x", 300) + ":v1"
	got := serviceDetailLines(resolve.Service{Image: ref}, "", 40, true)
	if !strings.Contains(got[1], imageref.Ellipsis) {
		t.Errorf("line 2 = %q, want the cut marked", got[1])
	}
	if n := tview.TaggedStringWidth(got[1]); n > 40 {
		t.Errorf("line 2 is %d columns wide, want at most 40", n)
	}
}

func TestTheFullKeyDisplacesTheNodeLineOnAContainerLeaf(t *testing.T) {
	ref := "registry.logle.io/internal-tools/admin@sha256:" + strings.Repeat("b", 64)
	c := resolve.Candidate{NodeName: "worker-7", ContainerID: "0123456789abcdef"}
	got := containerDetailLines(resolve.Service{Image: ref}, "", c, 90, true)
	if strings.Contains(got[1], "worker-7") || !strings.Contains(stripTags(got[1]), strings.Repeat("b", 20)) {
		t.Errorf("line 2 = %q, want the continuation, not the node", got[1])
	}
	short := containerDetailLines(resolve.Service{Image: "nginx:1"}, "", c, 90, true)
	if !strings.Contains(short[1], "worker-7") {
		t.Errorf("line 2 = %q, want the node when the image fits", short[1])
	}
}

// The error placeholder replaces the tree without going through render, so it
// must blank the detail itself: tview fires the changed callback only for a
// current node, and every placeholder node is unselectable.
func TestThePlaceholderClearsTheDetail(t *testing.T) {
	u := treeUI("cs", []resolve.Service{
		{Name: "web", Mode: "replicated", Running: 1, Desired: 1, Image: "nginx:1.27"},
	}, nil)
	tt := u.treeTab()
	tt.render()
	if got := tt.detail.render(120)[0]; !strings.Contains(got, "nginx:1.27") {
		t.Fatalf("guard: detail = %q, want the image before the placeholder", got)
	}
	tt.placeholder(tview.NewTreeNode("[red]cannot reach manager").SetSelectable(false))
	for i, line := range tt.detail.render(120) {
		if strings.TrimSpace(line) != "" {
			t.Errorf("line %d = %q, want it blank under the error placeholder", i+1, line)
		}
	}
}

// A registry check landing must reach the detail, the one widget that shows
// the annotation; the closure captured the suffix when it was built.
func TestARegistryResultRefreshesTheDetail(t *testing.T) {
	u := treeUI("cs", []resolve.Service{
		{Name: "web", Mode: "replicated", Running: 1, Desired: 1, Image: "nginx:1.27"},
	}, nil)
	tt := u.treeTab()
	suffix := ""
	tt.suffixOverride = func(resolve.Service) (string, string) { return "", suffix }
	tt.render()
	tt.tree.SetCurrentNode(svcNodeNamed(t, tt, "web"))
	tt.detail.setRender(tt.detailFor(tt.tree.GetCurrentNode()))
	if got := stripTags(tt.detail.render(120)[0]); strings.Contains(got, "2.5.0") {
		t.Fatalf("guard: %q already carries the annotation", got)
	}
	suffix = " ↑ 2.5.0"
	tt.remarkServices()
	if got := stripTags(tt.detail.render(120)[0]); !strings.Contains(got, "↑ 2.5.0") {
		t.Errorf("detail after the registry result = %q, want the annotation", got)
	}
}

// D, end to end through the renderer the tree installs: the closure must read
// the live t.imageFull.
func TestImageFullReachesTheInstalledDetail(t *testing.T) {
	ref := "registry.logle.io/internal-tools/admin@sha256:" + strings.Repeat("a", 64)
	u := treeUI("cs", []resolve.Service{
		{Name: "admin", Mode: "replicated", Running: 1, Desired: 1, Image: ref, ImageRef: ref, Ports: "*:9090->9090/tcp"},
	}, nil)
	tt := u.treeTab()
	tt.render()
	tt.tree.SetCurrentNode(svcNodeNamed(t, tt, "admin"))
	tt.detail.setRender(tt.detailFor(tt.tree.GetCurrentNode()))

	tt.setImageFull(true)
	got := tt.detail.render(90)
	joined := strings.TrimPrefix(stripTags(got[0]), "image  ") + strings.TrimLeft(stripTags(got[1]), " ")
	if joined != ref {
		t.Errorf("with D on, both lines = %q, want the whole reference", joined)
	}
	if strings.Contains(stripTags(got[1]), "9090") {
		t.Error("with D on, the ports line must yield")
	}

	tt.setImageFull(false)
	got = tt.detail.render(90)
	if !strings.Contains(stripTags(got[1]), "9090") {
		t.Errorf("with D off, line 2 = %q, want the ports back", got[1])
	}
	if strings.Contains(stripTags(got[0]), strings.Repeat("a", 64)) {
		t.Error("with D off, the digest must be shortened again")
	}
}

// The row marker is the arrow and the new version; the resolved current
// version belongs beside the image in the detail block, not in the row.
func TestRowMarkerOmitsTheCurrentVersion(t *testing.T) {
	u := treeUI("cs", []resolve.Service{
		{Name: "web", Mode: "replicated", Running: 1, Desired: 1, Image: "nginx:1.27"},
	}, nil)
	tt := u.treeTab()
	tt.suffixOverride = func(resolve.Service) (string, string) { return "↑ 3.10.1", " (3.9.0) ↑ 3.10.1" }
	tt.render()
	row := stripTags(svcNodeNamed(t, tt, "web").GetText())
	if !strings.Contains(row, "↑ 3.10.1") || strings.Contains(row, "3.9.0") {
		t.Errorf("row = %q, want the arrow and 3.10.1 without the parenthesised current version", row)
	}
}

// Without an override the marker comes from the registry cache. A nil cache
// and a ref the cache does not check (no :latest, no version tag) both leave
// the row bare. Seeding a newer status needs unexported swarmops state; see
// the fix report for why no test-only constructor was added.
func TestRowMarkerWithoutOverrideIsEmptyWhenNothingIsKnown(t *testing.T) {
	u := treeUI("cs", []resolve.Service{
		{Name: "web", Mode: "replicated", Running: 1, Desired: 1, Image: "nginx"},
	}, nil)
	tt := u.treeTab()
	svc := resolve.Service{Name: "web", ImageRef: "nginx"}
	u.regCache = nil
	if got := tt.versionMarkerFor(svc); got != "" {
		t.Errorf("nil cache: marker = %q, want empty", got)
	}
	u.regCache = swarmops.NewRegistryCache(nil)
	if got := tt.versionMarkerFor(svc); got != "" {
		t.Errorf("unchecked ref: marker = %q, want empty", got)
	}
}
