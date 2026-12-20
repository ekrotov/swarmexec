// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"

	"swarmshell/client/internal/imageref"
	"swarmshell/client/internal/resolve"
	"swarmshell/client/internal/swarmops"
	"swarmshell/internal/dockerfmt"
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
// the row bare. Seeding a newer status needs unexported swarmops state.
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

// treeTabWith is a Stacks/Services tab holding two services, rendered, with
// the cursor on the first.
func treeTabWith(t *testing.T) *treeTab {
	t.Helper()
	u := treeUI("cs", []resolve.Service{
		{Name: "web", Mode: "replicated", Running: 1, Desired: 1, Image: "nginx:1.27", Ports: "*:80->80/tcp"},
		{Name: "db", Mode: "replicated", Running: 1, Desired: 1, Image: "postgres:16"},
	}, nil)
	u.km = defaultKeybinds()
	// D flashes a message in the footer, so the footer has to exist; the
	// flash's timer then queues onto an application that never runs, which is
	// a goroutine parked for the rest of the test binary's life and nothing
	// more.
	u.buildFooter()
	u.app = tview.NewApplication()
	tt := u.treeTab()
	tt.groupByStack = false
	tt.render()
	tt.tree.SetCurrentNode(svcNodeNamed(t, tt, "web"))
	return tt
}

// rowWith is the index of the first row carrying sub, or -1.
func rowWith(rows []string, sub string) int {
	for i, r := range rows {
		if strings.Contains(r, sub) {
			return i
		}
	}
	return -1
}

// The user's verdict on the shipped panel was that tree, detail and footer read
// as one surface. The frame is the separator, and it is the same frame in both
// layouts.
func TestDetailIsFramedInBothLayouts(t *testing.T) {
	for _, tc := range []struct {
		name string
		w, h int
		// lines is the content inside the frame: two under the tree, and in
		// the box the same two plus the cpu and mem lines (here "not measured").
		lines int
	}{
		{"narrow", detailSideMinWidth - 1, 20, detailContentLines},
		{"wide", detailSideMinWidth, 20, detailContentLines + 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tt := treeTabWith(t)
			rows := drawPrimitive(t, tt.widget(), tc.w, tc.h)
			x, y, w, h := tt.detail.GetRect()
			ix, iy, iw, ih := tt.detail.GetInnerRect()
			if ix != x+1 || iy != y+1 || iw != w-2 || ih != h-2 {
				t.Fatalf("inner rect %d,%d %dx%d is not rect %d,%d %dx%d inset by a frame", ix, iy, iw, ih, x, y, w, h)
			}
			// The corner runes come from tview.Borders, which the theme
			// rewrites (rounded corners), so they are read rather than spelled
			// out here.
			corners := []struct {
				x, y int
				want rune
			}{
				{x, y, tview.Borders.TopLeft},
				{x + w - 1, y, tview.Borders.TopRight},
				{x, y + h - 1, tview.Borders.BottomLeft},
				{x + w - 1, y + h - 1, tview.Borders.BottomRight},
			}
			for _, c := range corners {
				row := []rune(rows[c.y])
				if c.x >= len(row) || row[c.x] != c.want {
					t.Errorf("no frame corner %q at %d,%d: row %q", string(c.want), c.x, c.y, rows[c.y])
				}
			}
			// The frame is the same in both layouts; what it holds is tc.lines.
			var filled int
			for i := iy; i < iy+ih; i++ {
				inner := []rune(rows[i])
				if ix < len(inner) && strings.TrimSpace(string(inner[ix:min(ix+iw, len(inner))])) != "" {
					filled++
				}
			}
			if filled != tc.lines {
				t.Errorf("%d content lines inside the frame, want exactly %d", filled, tc.lines)
			}
		})
	}
}

// Below the threshold the block stays under the tree; at or above it the block
// is a box to the right and the tree gets those rows back. Asserted on the
// drawn cells: the question is where the operator sees it.
func TestTreeTabDetailMovesBesideTheTree(t *testing.T) {
	const h = 20
	t.Run("narrow", func(t *testing.T) {
		tt := treeTabWith(t)
		rows := drawPrimitive(t, tt.widget(), detailSideMinWidth-1, h)
		img := rowWith(rows, "nginx:1.27")
		if img < 0 {
			t.Fatalf("no image line drawn at all:\n%s", strings.Join(rows, "\n"))
		}
		if db := rowWith(rows, "db  "); db < 0 || img <= db {
			t.Errorf("image line on row %d, last tree row %d: want the block UNDER the tree", img, db)
		}
		if strings.Contains(rows[img], "db  ") {
			t.Errorf("row %d = %q carries a tree row and the detail: the block must be under the tree", img, rows[img])
		}
	})
	t.Run("wide", func(t *testing.T) {
		tt := treeTabWith(t)
		rows := drawPrimitive(t, tt.widget(), detailSideMinWidth, h)
		img := rowWith(rows, "nginx:1.27")
		if img < 0 {
			t.Fatalf("no image line drawn at all:\n%s", strings.Join(rows, "\n"))
		}
		if !strings.Contains(rows[img], "db  ") {
			t.Errorf("row %d = %q: want the detail BESIDE a tree row", img, rows[img])
		}
		if i := strings.Index(rows[img], "image"); i < treeRowMinWidth {
			t.Errorf("the image line starts at column %d, want it right of the tree", i)
		}
		// And the tree has the bottom rows back: nothing of the block below it.
		for i := h - 2; i < h; i++ {
			if strings.Contains(rows[i], "image") || strings.Contains(rows[i], "ports") {
				t.Errorf("row %d = %q: the block must not also sit under the tree", i, rows[i])
			}
		}
	})
}

// Review Focus 3: dragging across the threshold must not steal the focus or
// move the cursor. tview switches layouts inside Draw, which is exactly when
// focus is fragile.
func TestTreeTabThresholdKeepsFocusAndCursor(t *testing.T) {
	tt := treeTabWith(t)
	tt.tree.SetCurrentNode(svcNodeNamed(t, tt, "db"))
	app := tview.NewApplication()
	app.SetFocus(tt.widget())
	if got := app.GetFocus(); got != tview.Primitive(tt.tree) {
		t.Fatalf("guard: focus is %T, want the tree before any draw", got)
	}

	scr := tcell.NewSimulationScreen("UTF-8")
	if err := scr.Init(); err != nil {
		t.Fatal(err)
	}
	defer scr.Fini()
	draw := func(w int) {
		scr.SetSize(w, 20)
		tt.widget().SetRect(0, 0, w, 20)
		tt.widget().Draw(scr)
		scr.Show()
	}
	for _, w := range []int{detailSideMinWidth, detailSideMinWidth - 1, detailSideMinWidth} {
		draw(w)
		// Guard: the drag really crossed the threshold each time, or the rest
		// of this would hold for a layout that never moved.
		dx, dy, _, _ := tt.detail.GetRect()
		if beside := w >= detailSideMinWidth; beside != (dx > 0 && dy == 0) {
			t.Fatalf("at width %d the block is at %d,%d, want it %s the tree", w, dx, dy,
				map[bool]string{true: "beside", false: "under"}[beside])
		}
		if got := app.GetFocus(); got != tview.Primitive(tt.tree) {
			t.Fatalf("at width %d the focus is %T, want the tree", w, got)
		}
		if !tt.tree.HasFocus() {
			t.Fatalf("at width %d the tree does not report focus", w)
		}
		n := tt.tree.GetCurrentNode()
		ref, ok := n.GetReference().(svcRef)
		if !ok || ref.name != "db" {
			t.Fatalf("at width %d the cursor stands on %v, want db", w, n.GetReference())
		}
		// D still works: dispatched at the primitive the application would
		// dispatch it to, it reaches the tab's handler and flips image_full.
		was := tt.imageFull
		tt.tree.InputHandler()(tcell.NewEventKey(tcell.KeyRune, 'D', tcell.ModNone), func(tview.Primitive) {})
		if tt.imageFull == was {
			t.Fatalf("at width %d, D did not reach the tab: image_full stayed %v", w, was)
		}
	}
}

// render widened to []string so the box beside the tree can be taller than the
// strip under it (Task 5 fills the extra lines). The renderers that exist now
// must still yield exactly two, or the block changes height as the cursor
// moves — which is what the fixed [2]string used to guarantee.
func TestEveryDetailRendererStillYieldsExactlyTwoLines(t *testing.T) {
	s := resolve.Service{Name: "web", Image: "nginx:1.27", Ports: "*:80->80/tcp"}
	c := resolve.Candidate{Service: "web", NodeName: "node-2", ContainerID: "3f9a2b7c1d4e5f60"}
	long := resolve.Service{Image: "registry.logle.io/internal-tools/admin@sha256:" + strings.Repeat("a", 64)}
	for _, w := range []int{0, 1, detailLabelWidth, 40, detailSideInnerMin, 120} {
		for name, got := range map[string][]string{
			"blank":          blankDetail(w),
			"service":        serviceDetailLines(s, " (1.4.0) ↑", w, false),
			"service full":   serviceDetailLines(long, "", w, true),
			"container":      containerDetailLines(s, "", c, w, false),
			"container full": containerDetailLines(long, "", c, w, true),
		} {
			if len(got) != detailContentLines {
				t.Errorf("width %d: %s renderer gave %d lines, want exactly %d", w, name, len(got), detailContentLines)
			}
		}
	}
	// And through the widget the tab installs.
	tt := treeTabWith(t)
	if got := tt.detail.render(detailSideInnerMin); len(got) != detailContentLines {
		t.Errorf("the installed renderer gave %d lines, want exactly %d", len(got), detailContentLines)
	}
}

// boxUI builds a tree tab with one service "web" and the given replicas, the
// detail laid out beside the tree, and the given readings keyed by container id.
func boxUI(t *testing.T, cands []resolve.Candidate, usage map[string]containerUsage) *treeTab {
	t.Helper()
	svcs := []resolve.Service{{Name: "web", Mode: "replicated", Running: len(cands), Desired: len(cands), Image: "nginx:1.27", Ports: "*:80->80/tcp"}}
	u := treeUI("cs", svcs, cands)
	u.usage = usage
	tt := u.treeTab()
	tt.render()
	tt.detail.beside = true
	return tt
}

func boxLines(tt *treeTab, n *tview.TreeNode) []string {
	var out []string
	for _, l := range tt.detailFor(n)(detailSideInnerMin) {
		out = append(out, stripTags(l))
	}
	return out
}

func webCands() []resolve.Candidate {
	return []resolve.Candidate{
		{Service: "web", Slot: 1, NodeName: "a", ContainerID: "c1"},
		{Service: "web", Slot: 2, NodeName: "b", ContainerID: "c2"},
		{Service: "web", Slot: 3, NodeName: "c", ContainerID: "c3"},
	}
}

// The box earns its width by naming the denominator: 93% of a 256MB limit and
// 93% of a 64GB node are different conversations.
func TestBox_NamesTheDenominator(t *testing.T) {
	limited := map[string]containerUsage{"c1": {
		CPUReady: true, CPURatio: 0.93, CPULimited: true, CPULimitCores: 0.5,
		MemBytes: 1, MemRatio: 0.93, MemLimited: true, MemLimitBytes: 256 << 20,
	}}
	tt := boxUI(t, webCands()[:1], limited)
	got := boxLines(tt, svcNodeNamed(t, tt, "web"))
	want := []string{"cpu    93% of 0.5-core limit", "       slot 1 on a", "mem    93% of 256MiB limit", "       slot 1 on a"}
	if len(got) != 6 || strings.Join(got[2:], "|") != strings.Join(want, "|") {
		t.Errorf("limited: got %q, want lines 3-6 %q", got, want)
	}

	free := map[string]containerUsage{"c1": {
		CPUReady: true, CPURatio: 0.93, CPULimitCores: 4,
		MemBytes: 1, MemRatio: 0.93, MemLimitBytes: 64 << 30,
	}}
	tt = boxUI(t, webCands()[:1], free)
	got = boxLines(tt, svcNodeNamed(t, tt, "web"))
	if !strings.HasPrefix(got[2], "cpu    93% of node's 4 cores") || !strings.HasPrefix(got[4], "mem    93% of node's 64GiB") {
		t.Errorf("unlimited: got %q, want the node's capacity named", got)
	}
}

// CPU and memory peak independently, so each line names its own replica, and
// each carries the denominator of THAT replica.
func TestBox_EachResourceNamesItsOwnReplica(t *testing.T) {
	usage := map[string]containerUsage{
		"c1": {CPUReady: true, CPURatio: 0.9, CPULimited: true, CPULimitCores: 1, MemBytes: 1, MemRatio: 0.1, MemLimitBytes: 8 << 30},
		"c2": {CPUReady: true, CPURatio: 0.2, CPULimitCores: 4, MemBytes: 1, MemRatio: 0.7, MemLimited: true, MemLimitBytes: 256 << 20},
		"c3": {CPUReady: true, CPURatio: 0.1, CPULimitCores: 4, MemBytes: 1, MemRatio: 0.1, MemLimitBytes: 8 << 30},
	}
	tt := boxUI(t, webCands(), usage)
	got := boxLines(tt, svcNodeNamed(t, tt, "web"))
	// each replica is on its own line, directly under its resource
	if got[2] != "cpu    90% of 1-core limit" || got[3] != "       slot 1 on a" {
		t.Errorf("cpu lines = %q", got[2:4])
	}
	if got[4] != "mem    70% of 256MiB limit" || got[5] != "       slot 2 on b" {
		t.Errorf("mem lines = %q", got[4:6])
	}
	if len(got) != 6 {
		t.Errorf("3 of 3 measured: got %d lines %q, want no coverage line", len(got), got)
	}
}

// Review Focus 5.
func TestBox_SaysWhenNotEveryReplicaWasMeasured(t *testing.T) {
	one := containerUsage{CPUReady: true, CPURatio: 0.5, CPULimitCores: 2, MemBytes: 1, MemRatio: 0.5, MemLimitBytes: 1 << 30}
	tt := boxUI(t, webCands(), map[string]containerUsage{"c1": one, "c2": one})
	got := boxLines(tt, svcNodeNamed(t, tt, "web"))
	// It leads the readings: a caveat about figures belongs before them, and
	// Draw drops a short box's LAST lines (see TestBox_AShortBoxKeepsTheCoverage).
	if len(got) != 7 || got[2] != "seen   2 of 3 replicas measured" {
		t.Errorf("2 of 3: got %q, want a coverage line right after the ports", got)
	}
}

// Draw stops at the box's height and drops what is left, so the last line is
// the first to go. On a 12-row terminal — four rows of tab chrome, two of
// frame — the box holds six lines and the seventh falls off. That must not be
// the coverage line: without it a service measured on 2 of 3 replicas shows
// its figures with full confidence, and the unmeasured replica could be the
// one at 99%. What falls off instead is a replica continuation line, whose
// resource line above it still carries the number.
func TestBox_AShortBoxKeepsTheCoverage(t *testing.T) {
	usage := map[string]containerUsage{
		"c1": {CPUReady: true, CPURatio: 0.9, CPULimited: true, CPULimitCores: 1, MemBytes: 1, MemRatio: 0.1, MemLimitBytes: 8 << 30},
		"c2": {CPUReady: true, CPURatio: 0.2, CPULimitCores: 4, MemBytes: 1, MemRatio: 0.7, MemLimited: true, MemLimitBytes: 256 << 20},
	}
	tt := boxUI(t, webCands(), usage)
	box := boxDrawn(t, tt, detailSideMinWidth, 8)
	if len(box) != 6 {
		t.Fatalf("the box drew %d inner lines, want the six a 12-row terminal leaves: %q", len(box), box)
	}
	if box[2] != "seen   2 of 3 replicas measured" {
		t.Errorf("drawn box = %q, want the coverage line to survive the cut", box)
	}
	// Guard: the box really was too short, or the assertion above holds for a
	// box that dropped nothing.
	if last := box[len(box)-1]; !strings.HasPrefix(last, "mem ") {
		t.Errorf("last drawn line = %q, want the mem line with its replica cut off", last)
	}
}

// boxDrawn draws the whole tab at w x h and returns what landed inside the
// detail's frame, trailing blanks trimmed — the drawn cells, so the question
// is what the operator actually sees.
func boxDrawn(t *testing.T, tt *treeTab, w, h int) []string {
	t.Helper()
	rows := drawPrimitive(t, tt.widget(), w, h)
	x, y, iw, ih := tt.detail.GetInnerRect()
	var out []string
	for i := y; i < y+ih && i < len(rows); i++ {
		r := []rune(rows[i])
		if x >= len(r) {
			out = append(out, "")
			continue
		}
		out = append(out, strings.TrimRight(string(r[x:min(x+iw, len(r))]), " "))
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return out
}

// Not measured must never look like 0%, and a non-nil WorstMem at ratio 0 is
// a measurement, not an absence.
func TestBox_UnmeasuredIsNotZero(t *testing.T) {
	// memory measured, cpu still waiting for its second sample
	usage := map[string]containerUsage{"c1": {CPUReady: false, MemBytes: 1, MemRatio: 0, MemLimitBytes: 1 << 30}}
	tt := boxUI(t, webCands()[:1], usage)
	got := boxLines(tt, svcNodeNamed(t, tt, "web"))
	if len(got) != 5 || got[2] != "cpu    not measured" || !strings.HasPrefix(got[3], "mem    0% of node's 1GiB") || got[4] != "       slot 1 on a" {
		t.Errorf("got %q", got)
	}
	// nothing measured at all
	tt = boxUI(t, webCands()[:1], nil)
	got = boxLines(tt, svcNodeNamed(t, tt, "web"))
	if got[2] != "cpu    not measured" || got[3] != "mem    not measured" {
		t.Errorf("no readings: got %q", got)
	}
}

// A container leaf shows its own values, not the service's folded ones.
func TestBox_ALeafShowsItsOwnValues(t *testing.T) {
	usage := map[string]containerUsage{
		"c1": {CPUReady: true, CPURatio: 0.9, CPULimitCores: 4, MemBytes: 1, MemRatio: 0.9, MemLimitBytes: 8 << 30},
		"c2": {CPUReady: true, CPURatio: 0.2, CPULimited: true, CPULimitCores: 2, MemBytes: 1, MemRatio: 0.3, MemLimited: true, MemLimitBytes: 512 << 20},
	}
	tt := boxUI(t, webCands()[:2], usage)
	leaf := tview.NewTreeNode("x").SetReference(webCands()[1])
	got := boxLines(tt, leaf)
	want := []string{"cpu    20% of 2-core limit", "mem    30% of 512MiB limit"}
	if len(got) != 4 || got[2] != want[0] || got[3] != want[1] {
		t.Errorf("leaf: got %q, want lines 3-4 %q (its own values, no replica to name)", got, want)
	}
	if !strings.HasPrefix(got[1], "node") {
		t.Errorf("leaf line 2 = %q, want the node line kept", got[1])
	}
}

// The narrow layout is still exactly two lines.
func TestNarrowDetailStaysTwoLines(t *testing.T) {
	usage := map[string]containerUsage{"c1": {CPUReady: true, CPURatio: 0.9, CPULimitCores: 4, MemBytes: 1, MemRatio: 0.9, MemLimitBytes: 8 << 30}}
	tt := boxUI(t, webCands(), usage)
	tt.detail.beside = false
	if n := len(tt.detailFor(svcNodeNamed(t, tt, "web"))(80)); n != detailContentLines {
		t.Errorf("narrow block has %d lines, want %d", n, detailContentLines)
	}
}

// A cut replica is marked, never silent: two long node names that differ only
// at the end must not render as the same string.
func TestBox_ACutReplicaIsMarked(t *testing.T) {
	one := containerUsage{CPUReady: true, CPURatio: 0.5, CPULimited: true, CPULimitCores: 2, MemBytes: 1, MemRatio: 0.5, MemLimitBytes: 1 << 30}
	line := func(node string) string {
		cands := []resolve.Candidate{{Service: "web", Slot: 1, NodeName: node, ContainerID: "c1"}}
		tt := boxUI(t, cands, map[string]containerUsage{"c1": one})
		return boxLines(tt, svcNodeNamed(t, tt, "web"))[3]
	}
	long := line("docker3v2-production-cluster-node-old")
	if !strings.HasSuffix(long, imageref.Ellipsis) || tview.TaggedStringWidth(long) > detailSideInnerMin {
		t.Errorf("long node: %q, want a marked cut within %d columns", long, detailSideInnerMin)
	}
	// a nine-character name, the case that forced the continuation line
	if nine := line("docker3v2"); nine != "       slot 1 on docker3v2" {
		t.Errorf("nine-character node: %q, want it whole", nine)
	}
	if short := line("node-a"); strings.Contains(short, imageref.Ellipsis) || !strings.HasSuffix(short, "slot 1 on node-a") {
		t.Errorf("short node: %q, want it whole", short)
	}
}

// A global service's task carries no slot — resolve leaves Slot at 0 — which is
// why slotText returns nothing for one and the leaf label omits the cell. The
// box has to agree: "slot 0 on node-a" names a replica that does not exist, and
// for a global service the node is the whole answer.
func TestBox_AGlobalServiceNamesOnlyTheNode(t *testing.T) {
	cands := []resolve.Candidate{{Service: "web", NodeName: "node-a", ContainerID: "c1"}}
	one := containerUsage{CPUReady: true, CPURatio: 0.5, CPULimited: true, CPULimitCores: 2, MemBytes: 1, MemRatio: 0.5, MemLimitBytes: 1 << 30}
	tt := boxUI(t, cands, map[string]containerUsage{"c1": one})
	got := boxLines(tt, svcNodeNamed(t, tt, "web"))
	for _, line := range got {
		if strings.Contains(line, "slot") {
			t.Fatalf("global service: line %q invents a slot; all lines %q", line, got)
		}
	}
	if len(got) != 6 || got[3] != "       node-a" || got[5] != "       node-a" {
		t.Errorf("got %q, want each replica line to be the node alone", got)
	}
}

// A left click on the detail block must not take the keyboard. tview's default
// Box.MouseHandler consumes MouseLeftDown by focusing the box, and Flex offers
// the event to each child until one takes it — so a click on the block (beside
// the tree, a 43-column full-height target) left j/k, Enter, the tab digits and
// D doing nothing until the operator clicked back onto the tree.
func TestDetailBlockDeclinesAClick(t *testing.T) {
	tt := treeTabWith(t)
	app := tview.NewApplication()
	app.SetFocus(tt.widget())
	setFocus := func(p tview.Primitive) { app.SetFocus(p) }
	drawPrimitive(t, tt.widget(), detailSideMinWidth, 20)
	if got := app.GetFocus(); got != tview.Primitive(tt.tree) {
		t.Fatalf("guard: focus is %T, want the tree before any click", got)
	}
	x, y, w, h := tt.detail.GetRect()
	if x <= 0 || w <= 0 || h <= 0 {
		t.Fatalf("guard: the block is at %d,%d %dx%d, want it beside the tree", x, y, w, h)
	}

	click := func(cx, cy int) bool {
		ev := tcell.NewEventMouse(cx, cy, tcell.Button1, tcell.ModNone)
		consumed, _ := tt.widget().MouseHandler()(tview.MouseLeftDown, ev, setFocus)
		return consumed
	}
	// Guard: the same machinery does deliver a click the tree wants.
	if tx, ty, tw, th := tt.tree.GetRect(); !click(tx+tw/2, ty+th/2) {
		t.Fatalf("guard: a click at %d,%d on the tree was not consumed", tx+tw/2, ty+th/2)
	}
	if consumed := click(x+w/2, y+h/2); consumed {
		t.Errorf("the detail block consumed a left click; it is not interactive")
	}
	if got := app.GetFocus(); got != tview.Primitive(tt.tree) {
		t.Fatalf("after the click the focus is %T, want it still on the tree", got)
	}
	// The real symptom: the keyboard still reaches the tab, dispatched where
	// the application would dispatch it.
	was := tt.imageFull
	app.GetFocus().InputHandler()(tcell.NewEventKey(tcell.KeyRune, 'D', tcell.ModNone), setFocus)
	if tt.imageFull == was {
		t.Errorf("after the click D did not reach the tab: image_full stayed %v", was)
	}
}

// A1: under the tree the block is a fixed detailNarrowHeight, and tview hands
// the tree whatever is left, which on a very low terminal is negative — and a
// negative tree height moves the fixed block UP, over whatever sits above the
// panel (the tab bar). Below detailNarrowMinHeight the block is dropped, and
// nothing may be drawn above the panel's own rect in any case.
func TestTheNarrowBlockDoesNotClimbOverWhatIsAboveThePanel(t *testing.T) {
	for h := 1; h <= detailNarrowMinHeight+1; h++ {
		t.Run(fmt.Sprintf("h%d", h), func(t *testing.T) {
			tt := treeTabWith(t)
			drawPrimitive(t, tt.widget(), detailSideMinWidth-1, h)
			_, py, _, ph := tt.panel.GetRect()
			_, dy, _, dh := tt.detail.GetRect()
			shown := h >= detailNarrowMinHeight
			if shown {
				if dy < py || dy+dh > py+ph {
					t.Errorf("block rect y=%d h=%d leaves the panel y=%d h=%d", dy, dh, py, ph)
				}
				_, _, _, treeH := tt.tree.GetRect()
				if treeH < detailNarrowMinHeight-detailNarrowHeight {
					t.Errorf("tree keeps %d rows, want at least %d", treeH, detailNarrowMinHeight-detailNarrowHeight)
				}
			} else if tt.panel.GetItemCount() != 1 {
				t.Errorf("%d items at h=%d: want only the tree, the block is dropped", tt.panel.GetItemCount(), h)
			}
		})
	}
}

// A2: "the tag is never cut" is the promise of imageref.Elide, and D must keep
// it when the reference is longer than both lines hold: the cut belongs in the
// middle (marked, at the start of line 2), never at the end where the tag is.
func TestTheFullKeyNeverCutsTheTagOfAnEndlesslyLongRepository(t *testing.T) {
	for _, width := range []int{30, 40, 90} {
		for _, tag := range []string{":v1", ":2.11.1-alpine"} {
			ref := "registry.logle.io/" + strings.Repeat("x", 300) + tag
			got := serviceDetailLines(resolve.Service{Image: ref}, " (2.11.1)", width, true)
			l2 := stripTags(got[1])
			if !strings.Contains(l2, tag) {
				t.Errorf("width %d: line 2 = %q, want the whole tag %q", width, l2, tag)
			}
			// The annotation rides along while the line has room for both.
			if len(tag+" (2.11.1)") <= width-detailLabelWidth-1 && !strings.HasSuffix(l2, tag+" (2.11.1)") {
				t.Errorf("width %d: line 2 = %q, want it to end in the tag and the annotation", width, l2)
			}
			if !strings.Contains(got[1], imageref.Ellipsis) {
				t.Errorf("width %d: line 2 = %q, want the cut marked", width, got[1])
			}
			if !strings.HasPrefix(strings.TrimPrefix(stripTags(got[0]), "image  "), "registry.logle.io/") {
				t.Errorf("width %d: line 1 = %q, want the registry the reference starts with", width, got[0])
			}
			for i, l := range got {
				if n := tview.TaggedStringWidth(l); n > width {
					t.Errorf("width %d: line %d is %d columns", width, i+1, n)
				}
			}
		}
	}
}

// A6: placeholder empties the tree but tview resets its current node only when
// the tree next DRAWS. The registry callback lands through QueueUpdateDraw, so
// on the visible tab a draw has always run in between; on a tab that is not
// showing (the Nodes tab, say) none has, GetCurrentNode still answers with the
// node that was just removed, and remarkServices rebuilt the detail for it:
// the old service's block under an error placeholder, until the operator
// moved the cursor. Nothing here simulates a draw, on purpose.
func TestARegistryResultDoesNotRestoreTheBlockUnderAPlaceholder(t *testing.T) {
	u := treeUI("cs", []resolve.Service{
		{Name: "web", Mode: "replicated", Running: 1, Desired: 1, Image: "nginx:1.27"},
	}, nil)
	tt := u.treeTab()
	tt.render()
	tt.tree.SetCurrentNode(svcNodeNamed(t, tt, "web"))
	tt.detail.setRender(tt.detailFor(tt.tree.GetCurrentNode()))

	tt.placeholder(tview.NewTreeNode("[red]cannot reach manager").SetSelectable(false))
	if tt.tree.GetCurrentNode() == nil {
		t.Fatal("guard: tview already dropped the current node, so this no longer models the gap")
	}
	tt.remarkServices()
	for i, line := range tt.detail.render(120) {
		if strings.TrimSpace(line) != "" {
			t.Errorf("line %d = %q, want it blank: the service it names is no longer in the tree", i+1, line)
		}
	}
}

// A7: the renderer detailFor installs for a container leaf. Its body picks the
// service of THIS leaf, hands the version annotation and the D state through,
// chooses the renderer by layout, and looks the leaf's own usage up by container
// id at draw time. Each of those is pinned below, and each pin was checked by
// breaking the line it covers and watching the test go red.
func leafTab(t *testing.T) (*treeTab, resolve.Candidate, resolve.Candidate) {
	t.Helper()
	longRef := "registry.logle.io/internal-tools/admin@sha256:" + strings.Repeat("c", 64)
	svcs := []resolve.Service{
		{Name: "db", Mode: "replicated", Running: 1, Desired: 1, Image: "postgres:16", Ports: "*:5432->5432/tcp"},
		{Name: "web", Mode: "replicated", Running: 2, Desired: 2, Image: "nginx:1.27", Ports: "*:80->80/tcp"},
		{Name: "admin", Mode: "replicated", Running: 1, Desired: 1, Image: longRef, ImageRef: longRef},
	}
	c1 := resolve.Candidate{Service: "web", Slot: 1, NodeName: "node-a", ContainerID: "0123456789abcdef0123"}
	c2 := resolve.Candidate{Service: "web", Slot: 2, NodeName: "node-b", ContainerID: "fedcba9876543210fedc"}
	cands := []resolve.Candidate{c1, c2, {Service: "db", Slot: 1, NodeName: "node-c", ContainerID: "dbdbdbdbdbdbdbdbdbdb"}, {Service: "admin", Slot: 1, NodeName: "node-d", ContainerID: "adadadadadadadadadad"}}
	u := treeUI("cs", svcs, cands)
	u.km = defaultKeybinds()
	u.buildFooter()
	u.app = tview.NewApplication()
	u.usage = map[string]containerUsage{
		c1.ContainerID: {CPUReady: true, CPURatio: 0.9, CPULimited: true, CPULimitCores: 4, MemBytes: 1, MemRatio: 0.9, MemLimited: true, MemLimitBytes: 1 << 30},
		// c2 is absent: no reading yet.
	}
	tt := u.treeTab()
	tt.suffixOverride = func(resolve.Service) (string, string) { return "", " ↑ 2.5.0" }
	tt.render()
	return tt, c1, c2
}

func leafLines(tt *treeTab, c resolve.Candidate, w int) []string {
	var out []string
	for _, l := range tt.detailFor(tview.NewTreeNode("x").SetReference(c))(w) {
		out = append(out, stripTags(l))
	}
	return out
}

func TestLeafRenderer_NarrowNamesTheServiceImageNodeAndId(t *testing.T) {
	tt, _, c2 := leafTab(t)
	tt.detail.beside = false
	got := leafLines(tt, c2, 80)
	if len(got) != detailContentLines {
		t.Fatalf("narrow leaf block has %d lines, want %d: %q", len(got), detailContentLines, got)
	}
	if !strings.HasPrefix(got[0], "image  nginx:1.27") || !strings.Contains(got[0], "↑ 2.5.0") {
		t.Errorf("line 1 = %q, want the leaf's own service's image and the annotation", got[0])
	}
	if got[1] != "node   node-b  fedcba987654" {
		t.Errorf("line 2 = %q, want the node and the 12-character container id", got[1])
	}
	db := resolve.Candidate{Service: "db", NodeName: "node-c", ContainerID: "dbdbdbdbdbdbdbdbdbdb"}
	if l := leafLines(tt, db, 80)[0]; !strings.Contains(l, "postgres:16") || strings.Contains(l, "nginx") {
		t.Errorf("a db leaf shows %q, want postgres:16: the service comes from the leaf, not the cursor or the first row", l)
	}
}

func TestLeafRenderer_BesideKeepsTheBlockAndAddsItsOwnReadings(t *testing.T) {
	tt, c1, c2 := leafTab(t)
	tt.detail.beside = true
	got := leafLines(tt, c1, detailSideInnerMin)
	if len(got) != 4 {
		t.Fatalf("box for a leaf has %d lines, want 4: %q", len(got), got)
	}
	if !strings.Contains(got[0], "nginx") || !strings.Contains(got[0], "↑ 2.5.0") || !strings.HasPrefix(got[1], "node   node-a") {
		t.Errorf("box head = %q, want the image, the annotation and the node", got[:2])
	}
	if got[2] != "cpu    90% of 4-core limit" || got[3] != "mem    90% of 1GiB limit" {
		t.Errorf("readings = %q, want the leaf's own", got[2:])
	}
	// A leaf nobody has measured says so; it must not borrow its sibling's
	// numbers and must not read as 0%.
	got = leafLines(tt, c2, detailSideInnerMin)
	if got[2] != "cpu    not measured" || got[3] != "mem    not measured" {
		t.Errorf("unmeasured leaf readings = %q, want not measured", got[2:])
	}
}

func TestLeafRenderer_AMeasuredZeroIsNotAbsent(t *testing.T) {
	tt, _, c2 := leafTab(t)
	tt.detail.beside = true
	tt.u.usage[c2.ContainerID] = containerUsage{CPUReady: true, CPURatio: 0, MemBytes: 1, MemRatio: 0}
	got := leafLines(tt, c2, detailSideInnerMin)
	if strings.Contains(got[2], "not measured") || !strings.HasPrefix(got[2], "cpu    0%") || !strings.HasPrefix(got[3], "mem    0%") {
		t.Errorf("readings = %q, want 0%% for a leaf that answered with zero", got[2:])
	}
}

func TestLeafRenderer_ReadsUsageAtDrawTimeNotWhenBuilt(t *testing.T) {
	tt, c1, _ := leafTab(t)
	tt.detail.beside = true
	render := tt.detailFor(tview.NewTreeNode("x").SetReference(c1))
	tt.u.usage[c1.ContainerID] = containerUsage{CPUReady: true, CPURatio: 0.5, CPULimited: true, CPULimitCores: 4, MemBytes: 1, MemRatio: 0.5, MemLimited: true, MemLimitBytes: 1 << 30}
	if got := stripTags(render(detailSideInnerMin)[2]); got != "cpu    50% of 4-core limit" {
		t.Errorf("cpu line = %q, want the reading as it is at draw time", got)
	}
}

func TestLeafRenderer_TheLayoutFlagIsReadAtDrawTime(t *testing.T) {
	tt, c1, _ := leafTab(t)
	tt.detail.beside = false
	render := tt.detailFor(tview.NewTreeNode("x").SetReference(c1))
	if n := len(render(80)); n != detailContentLines {
		t.Fatalf("narrow: %d lines", n)
	}
	tt.detail.beside = true
	if n := len(render(80)); n != 4 {
		t.Errorf("after the box appeared: %d lines, want 4 from the same renderer", n)
	}
}

func TestLeafRenderer_DCarriesIntoBothLayouts(t *testing.T) {
	tt, _, _ := leafTab(t)
	admin := resolve.Candidate{Service: "admin", NodeName: "node-d", ContainerID: "adadadadadadadadadad"}
	for _, beside := range []bool{false, true} {
		tt.detail.beside = beside
		w := 90
		if beside {
			w = 60
		}
		tt.setImageFull(false)
		if l := leafLines(tt, admin, w); !strings.HasPrefix(l[1], "node") {
			t.Errorf("beside=%v, D off: line 2 = %q, want the node", beside, l[1])
		}
		tt.setImageFull(true)
		l := leafLines(tt, admin, w)
		if strings.HasPrefix(l[1], "node") || !strings.Contains(l[1], "ccccc") {
			t.Errorf("beside=%v, D on: line 2 = %q, want the continuation of the digest in place of the node", beside, l[1])
		}
	}
}
