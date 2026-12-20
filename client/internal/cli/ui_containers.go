// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"swarmshell/client/internal/clientlog"
	"swarmshell/client/internal/clusterread"
	"swarmshell/client/internal/endpoint"
	"swarmshell/client/internal/resolve"
	"swarmshell/client/internal/swarmops"
	"swarmshell/internal/dockerfmt"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"
)

// treeTab is the Stacks/Services tab: the tree of stacks, services and their
// running containers, and the entry point to logs, exec, port-forward and the
// service inspect.
//
// It converted last (review A-02): the tree is the session's home widget, so
// more of the UI leans on it than on any table. The tree is still reachable as
// u.ctree for that reason — every dialog opened from it hands the keyboard
// back there — but it is built and owned here.
type treeTab struct {
	u    *ui
	tree *tview.TreeView
	// detail is the framed detail block for the row under the cursor; panel
	// holds it and the tree and decides, from the width the tab is given,
	// whether it hangs under the tree or beside it. Focus goes to the tree
	// inside it, in either layout.
	detail *svcDetail
	panel  *treePanel
	root   *tview.TreeNode // synthetic, hidden: stacks or services hang under it

	// Nest services under their stack. A preference of the operator's, not a
	// property of a cluster: it survives a switch. Only takes effect once a
	// service carries a stack label (see anyStacked).
	groupByStack bool

	// imageFull shows image references whole instead of shortened to the
	// detail block's width — the only way to read a digest. Like
	// groupByStack it is the operator's preference, not a cluster's property,
	// so it survives a switch.
	imageFull bool

	// suffixOverride replaces the registry lookup in versionMarkerFor and
	// versionSuffixFor. Tests only: the cache answers from the network and
	// cannot be scripted. It returns the two values separately because it
	// stands in for two helpers that read one status (swarmops.UpdateMarker and
	// swarmops.VersionSuffix), not for one string that two readers cut up.
	suffixOverride func(resolve.Service) (marker, suffix string)

	per perCluster[treeState]
	seq loadSeq // orders overlapping loads and polls (see loadSeq)
	// shownFor is the cluster whose services the tree holds, nil while it
	// shows an error. A render for another cluster first saves this one's
	// position — that is how a switch back lands where the operator was.
	shownFor *clusterState
}

// treeState is what the Stacks/Services tab knows about one cluster.
type treeState struct {
	// svcs / cands cache the most recent fetch so the "/" filter can re-render
	// locally without hitting the docker API on every keystroke (a remote call
	// over the ssh tunnel — doing it per keystroke makes typing crawl). svcs
	// drives the tree so every service shows, even one with no running task;
	// cands supplies the container leaves. Other views read them too (stack
	// logs, the security overlay, the inspect STATS view): it is the cluster's
	// service list as last seen.
	svcs  []resolve.Service
	cands []resolve.Candidate
	// loaded says whether the first fetch has happened. A cluster is connected
	// lazily on first switch, so "no services" and "not looked yet" stay
	// distinguishable.
	loaded bool
	// fetchErr is the outcome of the MOST RECENT fetch, kept separately from
	// loaded: a refresh can fail long after the first one succeeded, and then
	// svcs still holds the previous answer. Views that make a claim about the
	// cluster need to know the difference between "this is current" and "this
	// is the last thing we managed to read".
	fetchErr error

	// byName / cols cache the current services and the column widths so the
	// fold marker (▸/▾) can be rebuilt on a fold — and the docker service
	// ls-style row (mode, replicas, image, ports) stays aligned — without
	// re-rendering the whole tree. A service with no containers gets no marker
	// (nothing to expand), just padding so the rows still line up.
	byName map[string]resolve.Service
	cols   svcColumns
	// resetCols lets the next render start the column widths over. Set by the
	// explicit loaders only: an operator asking for a refresh, a service being
	// removed, a stack being deployed. The background poll must never set it,
	// or the widths follow every transient service again.
	resetCols bool
	// leafBase is each container row's label — its fixed cells, without the
	// markers and the usage cells — so new readings re-mark a row in place
	// (remarkUsage) instead of trying to cut the old markers back off.
	// leafCols holds the widths those markers and cells are padded to.
	leafBase map[string]string
	leafCols leafColumns

	// filter is the "/" query; empty shows everything. A candidate matches when
	// it is a substring of its service, container id or node (case-insensitive).
	filter string
	// pos is where the operator stood in this cluster's tree when it was last
	// shown: saved when the tree is rebuilt for another cluster, restored when
	// it shows this one again.
	pos treePos
}

func newTreeTab(u *ui) *treeTab {
	t := &treeTab{u: u, groupByStack: true}
	t.per.init = func() *treeState { return &treeState{} }
	t.tree = tview.NewTreeView()
	t.root = tview.NewTreeNode("")
	t.tree.SetRoot(t.root).SetTopLevel(1) // hide the synthetic root; services are top-level
	t.tree.SetSelectedFunc(t.onSelect)
	t.tree.SetInputCapture(t.keys)
	t.detail = newSvcDetail()
	t.tree.SetChangedFunc(func(n *tview.TreeNode) { t.detail.setRender(t.detailFor(n)) })
	t.panel = newTreePanel(t.tree, t.detail)
	u.ctree = t.tree
	return t
}

// treeTab is the session's Stacks/Services tab.
func (u *ui) treeTab() *treeTab { return u.tab("containers").(*treeTab) }

// st is the visible cluster's tree state.
func (t *treeTab) st() *treeState { return t.per.of(t.u.clusterState) }

// treePos is where the cursor stood and what was unfolded in one cluster's tree.
//
// A refresh restores both by reading them off the widget it is about to
// rebuild — which is right for a refresh and wrong for a switch, where the
// widget still holds the PREVIOUS cluster. So the position is saved per
// cluster whenever the tree is rebuilt for another one.
type treePos struct {
	container string // cursor on a container, by id
	service   string // else on a service, by name
	stack     string // else on a stack, by name
	svcFolds  map[string]bool
	stackFold map[string]bool
}

// posFromWidget reads the cursor and fold state out of the tree as it
// stands. This is the normal source: a refresh must put the operator back
// exactly where they were.
func (t *treeTab) posFromWidget() treePos {
	pos := treePos{svcFolds: map[string]bool{}, stackFold: map[string]bool{}}
	if n := t.tree.GetCurrentNode(); n != nil {
		switch ref := n.GetReference().(type) {
		case resolve.Candidate:
			pos.container = ref.ContainerID
		case svcRef:
			pos.service = ref.name
		case stackRef:
			pos.stack = ref.name
		}
	}
	t.root.Walk(func(n, _ *tview.TreeNode) bool {
		switch ref := n.GetReference().(type) {
		case svcRef:
			pos.svcFolds[ref.name] = n.IsExpanded()
			return false // a service's children are containers; nothing to record
		case stackRef:
			pos.stackFold[ref.name] = n.IsExpanded()
		}
		return true
	})
	return pos
}

// remember saves the position of the cluster the tree currently shows.
func (t *treeTab) remember() {
	if t.shownFor != nil {
		t.per.of(t.shownFor).pos = t.posFromWidget()
	}
}

// restorePos is where the cursor goes and what stays unfolded in the render
// about to happen, and marks the tree as showing the visible cluster.
//
// Normally that is whatever the tree shows right now — a render runs on every
// refresh, and the operator must not be moved by one. When the tree holds
// another cluster (a switch) or an error, the widget says nothing about this
// cluster, and the position saved for it wins instead. remember covers both:
// for the cluster on screen it has just saved what the widget shows.
func (t *treeTab) restorePos() treePos {
	t.remember()
	t.shownFor = t.u.clusterState
	return t.st().pos
}

// placeholder replaces the tree with an error state, keeping the position for
// the next render of this cluster.
func (t *treeTab) placeholder(nodes ...*tview.TreeNode) {
	t.remember()
	t.shownFor = nil
	// render resets the detail; this path replaces the tree without it, and
	// tview fires no changed callback for a tree with nothing selectable.
	t.detail.clear()
	t.root.ClearChildren()
	for _, n := range nodes {
		t.root.AddChild(n)
	}
}

func (t *treeTab) widget() tview.Primitive { return t.panel }
func (t *treeTab) enter()                  {}

func (t *treeTab) refresh() {
	t.load()
	t.u.loadUsage()
}

// footer is the widest footer and already fills a ~117-column terminal;
// anything past the edge wraps onto a hidden second row. So labels here are
// kept terse to make room for X (destructive, and it must not be the thing
// that silently falls off the end).
func (t *treeTab) footer() string {
	km, kl := t.u.km, keyLabel
	return fmt.Sprintf("[yellow]j/k[white] move  [yellow]Enter[white] open  [yellow]%s[white] logs  [yellow]%s/%s[white] fold  [yellow]%s[white] inspect  [yellow]%s[white] search  [yellow]%s[white] forward  [yellow]%s[white] risks  [yellow]%s[white] group  [yellow]%s[white] stack file  %s remove",
		kl(km.Logs), kl(km.Fold), kl(km.Unfold), kl(km.ContainerInspect), kl(km.Search), kl(km.Forward), kl(km.SecurityRisks), kl(km.StackGroup), kl(km.StackFile), keyTag(dangerKey(kl(km.ServiceRemove))))
}

func (t *treeTab) helpSection(h *helpWriter) {
	km, kl := t.u.km, keyLabel
	h.sec("Stacks/Services")
	h.line("Enter", "expand a service · open a container's menu")
	h.line(kl(km.Logs), "logs (container, service, or a whole stack)")
	h.line(kl(km.ContainerInspect), "inspect: service/task detail + editors")
	h.line(kl(km.Fold)+"/"+kl(km.Unfold), "fold / unfold")
	h.line(kl(km.Forward), "port-forward the task under the cursor")
	h.line(kl(km.SecurityRisks), "security-risks overlay (spec hardening checks)")
	h.line(kl(km.StackGroup), "group services by stack / flat list")
	h.line(kl(km.ImageFull), "full image reference: registry, namespace, whole digest")
	h.line(kl(km.StackFile), "stack file: export the stack, or compare one against it")
	h.danger(kl(km.ServiceRemove), "remove: service · container’s service · whole stack (confirmed)")
	h.line(kl(km.Search), "search services / containers / nodes")

	h.sec("Service inspect (" + kl(km.ContainerInspect) + ")")
	h.line("a", "actions menu: every action below, by its letter or Enter")
	h.line("Enter", "NETWORKS: expand a network → its containers")
	h.line("1 2 3", "table · stats (cpu/memory) · raw JSON")
	h.line("t", "cycle those three views")
	h.line("u", "set the image version (update / pin / revert)")
	h.line("d · s · f · e", "diff spec · scale · force-update · edit env")
	h.danger("X", "remove the service")
	h.line("a D · a R", "why (placement) · roll back to the previous version")
	h.line("a p l n", "edit ports · labels · networks")
	h.line("a S v r P", "edit secrets · mounts · resources · placement")
}

// yank copies the tree as displayed, indenting by depth so a stack-grouped
// tree copies as a grouped tree (and an ungrouped one is unchanged).
func (t *treeTab) yank(b *strings.Builder) {
	for _, stackOrSvc := range t.root.GetChildren() {
		fmt.Fprintln(b, trimFoldMarker(stackOrSvc.GetText()))
		for _, svc := range stackOrSvc.GetChildren() {
			fmt.Fprintf(b, "  %s\n", trimFoldMarker(svc.GetText()))
			for _, c := range svc.GetChildren() {
				fmt.Fprintf(b, "    %s\n", c.GetText())
			}
		}
	}
}

func (t *treeTab) searchText() string        { return t.st().filter }
func (t *treeTab) searchPlaceholder() string { return "filter services / containers / nodes" }

func (t *treeTab) setSearch(q string) {
	t.st().filter = q
	t.render()
}

// onSelect is Enter on a row: a container opens its action menu, a service or
// a stack folds or unfolds. Logs are on their own key.
func (t *treeTab) onSelect(node *tview.TreeNode) {
	if ref, ok := node.GetReference().(resolve.Candidate); ok {
		t.u.containerMenu(ref)
		return
	}
	switch {
	case isServiceNode(node):
		node.SetExpanded(!node.IsExpanded())
		t.markService(node)
	case isStackNode(node):
		node.SetExpanded(!node.IsExpanded())
		t.markStack(node)
	}
}

// remarkServices is what a finished background version check calls. The
// "↑ 2.12.0" annotation appears twice: as the marker at the end of every
// service row, and in the detail block, whose renderer captured the suffix when
// it was built. So every row is re-marked (markService asks versionSuffixFor
// again, and the registry has answered by now), and the detail is rebuilt for
// the node under the cursor.
func (t *treeTab) remarkServices() {
	eachServiceNode(t.root, t.markService)
	if t.shownFor == nil {
		// Under a placeholder (loading or error) the tree holds no service.
		// tview forgets its current node only on the next draw, so on a tab
		// that is not showing GetCurrentNode still names the node placeholder
		// just removed, and rebuilding the detail for it would put that
		// service's block back under the error.
		return
	}
	t.detail.setRender(t.detailFor(t.tree.GetCurrentNode()))
}

// versionSuffixFor is the full annotation for a service, " (2.11.1) ↑ 2.12.0",
// or "". It serves the detail block, where it follows the image reference and
// so can say what the tag resolved to. The service row has no reference, so it
// uses versionMarkerFor instead.
func (t *treeTab) versionSuffixFor(s resolve.Service) string {
	if t.suffixOverride != nil {
		_, suffix := t.suffixOverride(s)
		return suffix
	}
	u := t.u
	if u.regCache == nil {
		return ""
	}
	return swarmops.VersionSuffix(u.regCache.Status(u.ctx, s.ImageRef))
}

// versionMarkerFor is the row's marker: only "↑ 2.12.0", or "".
func (t *treeTab) versionMarkerFor(s resolve.Service) string {
	if t.suffixOverride != nil {
		marker, _ := t.suffixOverride(s)
		return marker
	}
	u := t.u
	if u.regCache == nil {
		return ""
	}
	return swarmops.UpdateMarker(u.regCache.Status(u.ctx, s.ImageRef))
}

// markService (re)renders a service row in place: the fold marker, the
// docker service ls-style columns and the version and usage markers.
func (t *treeTab) markService(n *tview.TreeNode) {
	st := t.st()
	ref, ok := n.GetReference().(svcRef)
	if !ok {
		return
	}
	svc := st.byName[ref.name]
	health, usage := t.svcBadges(ref.name)
	row := serviceRow(svc, st.cols, health, usage, t.versionMarkerFor(svc))
	switch {
	case len(n.GetChildren()) == 0:
		n.SetText("  " + row)
	case n.IsExpanded():
		n.SetText("▾ " + row)
	default:
		n.SetText("▸ " + row)
	}
}

// render rebuilds the tree from the visible cluster's cached fetch: measure
// the columns, filter, hang the services under their stacks, and put the
// cursor and the folds back where they were. It runs on every refresh, so
// none of it may move the operator.
func (t *treeTab) render() {
	st := t.st()
	pos := t.restorePos()
	t.root.ClearChildren()
	t.measure(st)
	// Rebuilt with the tree, so a container that has gone leaves no entry behind.
	st.leafBase = make(map[string]string, len(st.cands))
	st.leafCols = leafColumnsOf(st.cands)
	t.growLeafMarkers(st)
	t.alignUsage(st)

	var cur treeCursor
	// Group by stack unless the operator turned it off, and only when at least
	// one service actually carries a stack label — otherwise every row would
	// hang under a single pointless "(no stack)" parent.
	grouped := t.groupByStack && anyStacked(st.svcs)
	var stacks map[string]*tview.TreeNode // nil when flat: every service hangs under the root
	if grouped {
		stacks = t.addStackNodes(st.svcs, pos, &cur)
	}
	for _, row := range filterTree(st.svcs, st.cands, st.filter) {
		parent := t.root
		if n, ok := stacks[stackNameOf(row.svc)]; ok {
			parent = n
		}
		t.addService(st, parent, row, pos, &cur)
	}
	if grouped {
		t.pruneStacks()
	}
	if len(t.root.GetChildren()) == 0 {
		empty := emptyText("services", "nothing is deployed on this swarm")
		if strings.TrimSpace(st.filter) != "" {
			empty = fmt.Sprintf("(no matches for %q)", st.filter)
		}
		t.root.AddChild(tview.NewTreeNode(empty).SetColor(tcell.ColorGray).SetSelectable(false))
	}
	if n := cur.pick(t.root); n != nil {
		t.tree.SetCurrentNode(n)
	}
	// A rebuild without a cursor move must not leave the old block standing.
	t.detail.setRender(t.detailFor(t.tree.GetCurrentNode()))
}

// measure refreshes what the row markers read besides the tree itself: the
// services by name, and the column widths of the docker service ls-style rows.
//
// The widths are computed over every service, so the alignment stays stable
// while filtering — and merged into the widths already in use, so it stays
// stable over time too. Only an explicit reload (resetCols) starts over.
func (t *treeTab) measure(st *treeState) {
	if st.resetCols {
		st.cols = svcColumns{}
		st.resetCols = false
	}
	st.byName = make(map[string]resolve.Service, len(st.svcs))
	for _, s := range st.svcs {
		st.byName[s.Name] = s
	}
	st.cols.growTo(serviceWidths(st.svcs))
	t.growHealthColumn(st)
}

// growHealthColumn widens the health column to fit the markers the readings
// currently produce.
//
// It is not part of serviceWidths because that measures the services alone,
// and whether a service is unhealthy is not a property of its spec: it is a
// reading that lands after the tree is drawn and changes between refreshes.
// Hence also the call from remarkUsage — a service that turns unhealthy
// between measurements still has to be able to claim its column.
func (t *treeTab) growHealthColumn(st *treeState) {
	w := 0
	for _, s := range st.svcs {
		if h, _ := t.svcBadges(s.Name); h != "" {
			w = max(w, tview.TaggedStringWidth(h))
		}
	}
	st.cols.growTo(svcColumns{health: w})
}

// growLeafMarkers is growHealthColumn for the container rows: it widens the
// forward and health columns to fit the markers the current forwards and
// readings produce.
//
// Separate from leafColumnsOf for the same reason growHealthColumn is separate
// from serviceWidths — neither marker is a property of the container's spec.
// Both land after the tree is built and change between refreshes, hence also
// the call from remarkUsage: a container that turns unhealthy, or gains a
// forward, between measurements still has to be able to claim its column. It
// only ever grows between rebuilds, so a marker that goes away does not pull
// the readings left under the operator's eyes mid-refresh; the next render
// measures from scratch.
func (t *treeTab) growLeafMarkers(st *treeState) {
	for _, c := range st.cands {
		st.leafCols.growMarkers(t.leafForwards(c), containerHealthBadge(t.u.usage[c.ContainerID].Health))
	}
}

// leafForwards is the forward annotation of one container on the visible
// cluster.
func (t *treeTab) leafForwards(c resolve.Candidate) string {
	return forwardMarker(t.u.forwards.ForContainer(t.u.activeCtx, c.ContainerID))
}

// leafText assembles a container row from its cached label and what is
// currently known about it.
func (t *treeTab) leafText(st *treeState, c resolve.Candidate) string {
	u := t.u.usage[c.ContainerID]
	return st.leafCols.row(st.leafBase[c.ContainerID], t.leafForwards(c), containerHealthBadge(u.Health), u)
}

// serviceWidths is the widest cell of each service-row column over svcs.
func serviceWidths(svcs []resolve.Service) svcColumns {
	var w svcColumns
	for _, s := range svcs {
		w.name = max(w.name, len(dockerfmt.OrDash(s.Name)))
		w.mode = max(w.mode, len(dockerfmt.OrDash(s.Mode)))
		w.repl = max(w.repl, len(progressCount(s)))
	}
	return w
}

// leafColumns are the widths of everything a container row carries in front of
// its usage cells: the node, slot and uptime cells of the label, then the port-
// forward annotation and the health marker. All of them are measured over every
// container so the readings at the end of the row line up down the screen,
// whatever the node names are, whether a task carries a slot, how long a
// container has run ("3d0h" against "17h4m"), whether a forward is open on it
// and whether its healthcheck is failing.
//
// The two marker columns are the same answer serviceRow gives for the service
// row's health marker, and for the same reason: appended at whatever length
// they happen to have, "◌ starting" or "✖ unhealthy" put a leaf's cpu and mem
// cells 13 columns right of its siblings' — during a rolling update, which is
// exactly when an operator expands a service to read them.
//
// node, slot and up come from the candidates alone; fwd and health are readings
// that land after the tree is built and change between refreshes, so they are
// grown separately (growMarkers, from treeTab.growLeafMarkers) rather than
// measured here. Both are zero wide while the cluster shows neither, which is
// the usual case, and then the row is exactly what it was.
type leafColumns struct {
	node, slot, up, fwd, health int
	// usage is the width the leaf's text is padded to before its usage cells.
	// It is not measured from the leaves: it is the service rows' figure
	// (svcColumns.usage) translated into this row's own coordinates, so the
	// cells of both row types start on one screen column.
	usage int
}

// treeLevelStep is how far tview indents a node past its parent: one column of
// graphics (the branch glyph) plus the node's default indent of two. It is
// what puts a container leaf three columns right of the service row above it,
// in every grouping, because a leaf is always exactly one level below its
// service. The test that draws both rows pins this against tview itself.
const treeLevelStep = 3

// foldMarkerWidth is the "▾ " markService puts in front of a service row's
// text and a leaf does not have.
const foldMarkerWidth = 2

// natural is the width of a leaf's text up to its usage cells when nothing is
// padded: the label (see label) and the two marker columns.
func (w leafColumns) natural() int {
	label := 12 + 2 + w.node + 2 + w.up
	if w.slot > 0 {
		label += w.slot + 2
	}
	return label + w.fwd + w.health
}

// alignUsage makes the usage cells of the service rows and of the container
// leaves start on the same screen column, and returns whether it moved.
//
// The two row types are assembled from different cells (a name, a mode and a
// replica count; a container id, a node, a slot and an uptime), so their
// natural widths differ by whatever the cluster's names happen to be, and the
// readings are read DOWN the screen across both: a service's worst figure and
// the leaf under it hold the same kind of number. The cells start where the
// wider row ends, and the narrower one is padded up to it.
//
// The tview indent is part of the sum and is not in the text: a leaf sits
// treeLevelStep columns right of its service, and the service row carries a
// fold marker the leaf lacks. Because the offset is between a service and ITS
// leaves it does not depend on whether stacks group the services, which is
// what lets one rule hold for every tree: with or without a stack node above
// them, all services are at one depth and all leaves one deeper.
//
// Only ever wider, like every column here and for the same reason (see
// svcColumns.growTo): the figure joins st.cols, which an explicit reload alone
// resets, so a leaf column that is narrower after a refresh does not pull the
// readings left under the operator's eyes. Leaves count only while there are
// any, so a cluster with nothing running pays nothing for them.
func (t *treeTab) alignUsage(st *treeState) {
	target := st.cols.textWidth()
	if len(st.cands) > 0 {
		target = max(target, st.leafCols.natural()+treeLevelStep-foldMarkerWidth)
	}
	st.cols.growTo(svcColumns{usage: target})
	st.leafCols.usage = st.cols.usage + foldMarkerWidth - treeLevelStep
}

func leafColumnsOf(cands []resolve.Candidate) leafColumns {
	var w leafColumns
	for _, c := range cands {
		w.node = max(w.node, len(dockerfmt.OrDash(c.NodeName)))
		w.slot = max(w.slot, len(slotText(c)))
		w.up = max(w.up, len(uptimeText(c)))
	}
	return w
}

// growMarkers widens the forward and health columns to fit one leaf's markers.
func (w *leafColumns) growMarkers(fwd, health string) {
	w.fwd = max(w.fwd, tview.TaggedStringWidth(fwd))
	w.health = max(w.health, tview.TaggedStringWidth(health))
}

// row is a container row as it is drawn: the label, the two marker columns
// padded to their measured width, then the usage cells. It is the one place
// the parts are put together — the tree builds rows here and remarkUsage
// rebuilds them here, so a re-marked row cannot be assembled differently from
// the one it replaces.
//
// label is passed in rather than built from c because the tree caches it
// (treeState.leafBase): the label is fixed for the life of a row while the
// markers and the readings behind them are not.
func (w leafColumns) row(label, fwd, health string, u containerUsage) string {
	return pad(label+pad(fwd, w.fwd)+pad(health, w.health), w.usage) + usageBadge(u)
}

// uptimeText is a container's uptime cell.
func uptimeText(c resolve.Candidate) string { return "up " + uptime(c.Uptime) }

// slotText is a task's slot cell, empty for a global service's task.
func slotText(c resolve.Candidate) string {
	if c.Slot > 0 {
		return fmt.Sprintf("slot %d", c.Slot)
	}
	return ""
}

// label is a container row without its markers. The slot column only exists
// when some task has a slot.
func (w leafColumns) label(c resolve.Candidate) string {
	if w.slot > 0 {
		return fmt.Sprintf("%-12s  %-*s  %-*s  %-*s", dockerfmt.ShortID(c.ContainerID), w.node, dockerfmt.OrDash(c.NodeName), w.slot, slotText(c), w.up, uptimeText(c))
	}
	return fmt.Sprintf("%-12s  %-*s  %-*s", dockerfmt.ShortID(c.ContainerID), w.node, dockerfmt.OrDash(c.NodeName), w.up, uptimeText(c))
}

// shownService is a service row the "/" filter keeps, with the containers to
// list under it.
type shownService struct {
	svc   resolve.Service
	cands []resolve.Candidate
}

// filterTree applies the "/" query to the services and their containers, in
// service order. A service whose name matches lists all its containers;
// otherwise only the containers that match themselves (by service, id or
// node). A service is hidden only if neither it nor any of its containers
// matches — so a service with no running task still shows while unfiltered.
func filterTree(svcs []resolve.Service, cands []resolve.Candidate, filter string) []shownService {
	q := strings.ToLower(strings.TrimSpace(filter))
	byService := containersByService(cands)
	var out []shownService
	for _, s := range svcs {
		nameMatch := q == "" || strings.Contains(strings.ToLower(s.Name), q)
		var shown []resolve.Candidate
		for _, c := range byService[s.Name] {
			if nameMatch || candidateMatches(c, q) {
				shown = append(shown, c)
			}
		}
		if !nameMatch && len(shown) == 0 {
			continue
		}
		out = append(out, shownService{svc: s, cands: shown})
	}
	return out
}

// containersByService groups the running containers by their service, each
// group in the fetch's order.
func containersByService(cands []resolve.Candidate) map[string][]resolve.Candidate {
	out := map[string][]resolve.Candidate{}
	for _, c := range cands {
		out[c.Service] = append(out[c.Service], c)
	}
	return out
}

// candidateMatches reports whether a container matches q, which is already
// lower case: a substring of its service, container id or node.
func candidateMatches(c resolve.Candidate, q string) bool {
	return strings.Contains(strings.ToLower(c.Service), q) ||
		strings.Contains(strings.ToLower(c.ContainerID), q) ||
		strings.Contains(strings.ToLower(c.NodeName), q)
}

// treeCursor collects, while the tree is built, the rows the cursor may land
// on afterwards.
type treeCursor struct {
	leaf, service, stack *tview.TreeNode // where it stood: a container, else a service, else a stack
	first                *tview.TreeNode // the first service row, for a cursor that stood nowhere still shown
}

// pick is the row the cursor goes to: the most specific one it stood on that
// is still there, else the first service, else the first row at all (grouped
// with every stack collapsed, or the empty state).
func (c treeCursor) pick(root *tview.TreeNode) *tview.TreeNode {
	switch {
	case c.leaf != nil:
		return c.leaf
	case c.service != nil:
		return c.service
	case c.stack != nil:
		return c.stack
	case c.first != nil:
		return c.first
	case len(root.GetChildren()) > 0:
		return root.GetChildren()[0]
	}
	return nil
}

// addStackNodes creates the stack rows up front, in groupByStack's order
// (alphabetical, unstacked last), so the tree order does not depend on which
// service happened to be seen first. A stack the operator has not touched
// starts open. Stacks the filter leaves empty are dropped again by
// pruneStacks.
func (t *treeTab) addStackNodes(svcs []resolve.Service, pos treePos, cur *treeCursor) map[string]*tview.TreeNode {
	nodes := map[string]*tview.TreeNode{}
	for _, row := range groupByStack(svcs) {
		expanded, seen := pos.stackFold[row.Name]
		if !seen {
			expanded = true
		}
		n := tview.NewTreeNode("").
			SetReference(stackRef{name: row.Name}).
			SetExpanded(expanded)
		nodes[row.Name] = n
		t.root.AddChild(n)
		if row.Name == pos.stack {
			cur.stack = n
		}
	}
	return nodes
}

// addService hangs one service row and its container leaves under parent.
// Services start collapsed (spec); one the operator expanded stays open, and
// so does the one holding the container the cursor stood on.
func (t *treeTab) addService(st *treeState, parent *tview.TreeNode, row shownService, pos treePos, cur *treeCursor) {
	s := row.svc
	health, usage := t.svcBadges(s.Name)
	svcNode := tview.NewTreeNode(serviceRow(s, st.cols, health, usage, t.versionMarkerFor(s))).
		SetColor(t.svcColor(s)).
		SetReference(svcRef{name: s.Name}).
		SetExpanded(pos.svcFolds[s.Name])
	parent.AddChild(svcNode)
	if cur.first == nil {
		cur.first = svcNode
	}
	if s.Name == pos.service {
		cur.service = svcNode
	}
	for _, c := range row.cands {
		// Keep the marker-free label: re-marking a row when new readings land
		// then just re-assembles it, instead of trying to cut the old markers
		// back off a string that also carries the forward annotation.
		st.leafBase[c.ContainerID] = st.leafCols.label(c)
		leaf := tview.NewTreeNode(t.leafText(st, c)).SetReference(c)
		svcNode.AddChild(leaf)
		if c.ContainerID == pos.container {
			cur.leaf = leaf
			svcNode.SetExpanded(true) // reveal the previously-selected leaf
		}
	}
	// Marker depends on the final child count / expanded state, so set it
	// once the leaves are attached.
	t.markService(svcNode)
}

// pruneStacks drops the stacks the filter emptied and labels the rest — the
// summary counts what actually ended up under each, so it follows the filter.
func (t *treeTab) pruneStacks() {
	kept := make([]*tview.TreeNode, 0, len(t.root.GetChildren()))
	for _, n := range t.root.GetChildren() {
		if isStackNode(n) && len(n.GetChildren()) == 0 {
			continue
		}
		t.markStack(n)
		kept = append(kept, n)
	}
	t.root.SetChildren(kept)
}

// markStack (re)renders a stack group row from the services currently under it:
// name, service count, aggregate tasks, and the update/risk counts. Called after
// the children are attached and again on a fold, like markService.
func (t *treeTab) markStack(n *tview.TreeNode) {
	st := t.st()
	ref, ok := n.GetReference().(stackRef)
	if !ok {
		return
	}
	var members []resolve.Service
	for _, child := range n.GetChildren() {
		if sref, ok := child.GetReference().(svcRef); ok {
			if s, found := st.byName[sref.name]; found {
				members = append(members, s)
			}
		}
	}
	rows := groupByStack(members)
	summary := stackRow{Name: ref.name}
	if len(rows) > 0 {
		summary = rows[0]
		summary.Name = ref.name // members may be unstacked; keep the node's name
	}

	marker := "▾"
	if !n.IsExpanded() {
		marker = "▸"
	}
	var extra strings.Builder
	if summary.Updating > 0 {
		fmt.Fprintf(&extra, "  [yellow]⟳ %d[-]", summary.Updating)
	}
	if summary.Risky > 0 {
		fmt.Fprintf(&extra, "  [red]🛡 %d[-]", summary.Risky)
	}
	// Health rolls up like the other markers. A stack whose services are all
	// failing their probes would otherwise read as calm at exactly the level an
	// operator scans first — the same misleading "everything is up" one tier
	// above the service rows.
	health := t.stackHealth(summary.Services)
	extra.WriteString(healthBadge(health))
	n.SetText(fmt.Sprintf("%s %s  [gray](%d svc · %d/%d)[-]%s",
		marker, ref.name, len(summary.Services), summary.Running, summary.Desired, extra.String()))
	n.SetColor(healthColor(serviceColor(summary.Running, summary.Desired), health))
}

// removeUnderCursor removes whatever the tree cursor is on, so it can be
// deleted from the tree itself rather than only from inside the inspect overlay
// (i → X). Each row removes what it IS: a container leaf resolves to its owning
// service, because a task alone cannot be removed; a stack row removes the
// stack, with `docker stack rm`'s reach.
func (t *treeTab) removeUnderCursor() {
	u := t.u
	n := t.tree.GetCurrentNode()
	if n == nil {
		return
	}
	switch ref := n.GetReference().(type) {
	case svcRef:
		u.openRemoveService(ref.name, t.tree, t.load)
	case resolve.Candidate:
		// A task cannot be removed on its own — swarm would just reschedule it.
		// Offer the owning service, which is what the operator means.
		if ref.Service == "" {
			return
		}
		u.openRemoveService(ref.Service, t.tree, t.load)
	case stackRef:
		u.openRemoveStack(ref.name, t.tree, t.load)
	}
}

// stackNameOf is a service's stack, or the unstacked bucket label.
func stackNameOf(s resolve.Service) string {
	if name := strings.TrimSpace(s.Stack); name != "" {
		return name
	}
	return noStackLabel
}

// anyStacked reports whether at least one service carries a stack label.
func anyStacked(svcs []resolve.Service) bool {
	for _, s := range svcs {
		if strings.TrimSpace(s.Stack) != "" {
			return true
		}
	}
	return false
}

func sortCands(cands []resolve.Candidate) {
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].Service != cands[j].Service {
			return cands[i].Service < cands[j].Service
		}
		if cands[i].Slot != cands[j].Slot {
			return cands[i].Slot < cands[j].Slot
		}
		return cands[i].NodeName < cands[j].NodeName
	})
}

// fetchTree does the two manager round-trips (off the UI goroutine) and
// returns sorted results. It is instrumented so a slow manager shows up in the
// log viewer. ctx and r are the caller's, captured on the UI goroutine: read
// from u here, off the loop, they would be whichever cluster is visible by the
// time the goroutine runs.
func fetchTree(ctx context.Context, r *resolve.Resolver) ([]resolve.Service, []resolve.Candidate, error) {
	svcs, cands, err := clusterread.ServicesAndContainers(ctx, r, "ui.containers")
	if err != nil {
		return nil, nil, err
	}
	sortCands(cands)
	return svcs, cands, nil
}

// apply updates the tree from a fetch result. UI-goroutine only.
func (t *treeTab) apply(svcs []resolve.Service, cands []resolve.Candidate, err error) {
	st := t.st()
	u := t.u
	st.fetchErr = err
	if err != nil {
		nodes := []*tview.TreeNode{tview.NewTreeNode(errorText(err)).SetColor(tcell.ColorRed).SetSelectable(false)}
		if endpoint.Active() && endpoint.IsAuthError(err) {
			// After a cancelled sign-in nothing asks again on its own; say how.
			nodes = append(nodes, tview.NewTreeNode(fmt.Sprintf("ssh could not sign in — press %c to be asked again", u.km.Refresh)).
				SetColor(tcell.ColorYellow).SetSelectable(false))
		}
		t.placeholder(nodes...)
		u.offerSSHAdd(u.clusterState, err, t.load)
		return
	}
	st.svcs = svcs
	st.cands = cands
	st.loaded = true // this cluster has been looked at; "empty" now means empty
	t.render()
}

// loadSync fetches and applies on the caller's goroutine — used at
// startup, before app.Run, where QueueUpdateDraw would deadlock.
func (t *treeTab) loadSync() {
	st := t.st()
	u := t.u
	st.resetCols = true
	svcs, cands, err := fetchTree(u.ctx, u.r)
	t.apply(svcs, cands, err)
}

// load refreshes without freezing the event loop: it fetches off the
// UI goroutine (two manager round-trips that used to run inline and stall the
// whole TUI) and applies the result via QueueUpdateDraw.
//
// It is the EXPLICIT reload: the refresh key, a removed service, a
// deployed stack, a closed terminal, a cluster becoming visible. Those may
// narrow the columns again; the background poll may not.
func (t *treeTab) load() {
	st := t.st()
	u := t.u
	st.resetCols = true
	endpoint.ResetDeclines() // an explicit reload may ask ssh's questions again
	gen, ctx, r := u.generation(), u.ctx, u.r
	if r == nil || ctx == nil {
		return // no cluster connected: nothing to list
	}
	id := t.seq.start()
	go func() {
		svcs, cands, err := fetchTree(ctx, r)
		u.onCluster(gen, func() {
			if t.seq.fresh(id) {
				t.apply(svcs, cands, err)
			}
		})
	}()
}

// autoRefresh re-lists services/containers off the UI goroutine on a
// timer so a container replaced by a rolling update (or a scaled service) shows
// up without pressing r. render restores the cursor and expanded
// services, so the refresh is unobtrusive. A transient probe error is ignored
// rather than clobbering the tree with an error node.
//
// It skips while an overlay is open — the tree is hidden, and its periodic
// render on the UI goroutine would compete with keystrokes in the
// overlay (laggy input) — and never overlaps itself (a slow probe over ssh can
// outlast the tick).
func (t *treeTab) autoRefresh() {
	u := t.u
	ctx, r := u.ctx, u.r
	if r == nil || ctx == nil {
		return
	}
	// Cheap gate: skip the fetch when an overlay is known to be open. Best
	// effort by design — the invariant is enforced below, on the UI goroutine.
	busy := &u.autoRefreshBusy // this cluster's flag, taken here: the goroutine must not look u.clusterState up
	if u.anyOverlayOpen() || !busy.CompareAndSwap(false, true) {
		return
	}
	gen := u.generation()
	id := t.seq.start()
	go func() {
		defer busy.Store(false)
		svcs, cands, err := fetchTree(ctx, r)
		if err != nil || ctx.Err() != nil {
			return // transient error, or the run is ending
		}
		u.onCluster(gen, func() {
			// The gate that matters, asked where the answer is exact: an
			// overlay may have opened while we were fetching, and rebuilding
			// the tree underneath one is what pulls its focus away.
			if u.overlayOpen() || !t.seq.fresh(id) {
				return
			}
			t.apply(svcs, cands, nil)
		})
	}()
}

func (u *ui) openTerminal(c resolve.Candidate, command []string, tty bool, user string) {
	app, ac, dcli, f, ctx, ctree := u.app, u.agents, u.dcli, u.f, u.ctx, u.ctree
	ep := resolve.Endpoint{DialHost: c.DialHost, ContainerID: c.ContainerID, NodeID: c.NodeID, NodeName: c.NodeName}
	tctx, tcancel := context.WithCancel(ctx)
	tv := newTerminalView(app)
	asUser := ""
	if user != "" {
		asUser = " as " + user
	}
	tv.SetTitle(fmt.Sprintf(" %v%s · %s · %s on %s — Ctrl-] detach ", command, asUser, dockerfmt.OrDash(c.Service), dockerfmt.ShortID(c.ContainerID), dockerfmt.OrDash(c.NodeName)))
	// While the shell is open, turn OFF tview's mouse capture so the local
	// terminal emulator's native click-drag selection / copy works on the
	// pane's output — tcell's mouse reporting otherwise suppresses it, and the
	// pane forwards no mouse of its own. Restored to the operator's setting on
	// close.
	prevMouse := u.mouseEnabled
	ov := u.overlayFor(pageTerm, ctree, "")
	// Close is already idempotent, so the sync.Once this used to need is the
	// overlay's. What stays here is what is specific to a terminal: the mouse
	// goes back to the app, the session is cancelled, the tree reloads.
	closeTerm := func() {
		app.EnableMouse(prevMouse)
		tcancel()
		ov.Close()
		u.treeTab().load()
	}
	tv.detach = closeTerm
	tv.run(tctx, ac, terminalSession{ep: ep, command: command, tty: tty, user: user}, f.connectTimeout, func(code int, rerr error) {
		// This runs on the session goroutine. Explaining the error can ask the
		// manager (is the agent deployed?), so it happens here, bounded, and
		// only the finished text goes to the UI loop.
		explained := ""
		if rerr != nil && tctx.Err() == nil {
			ectx, ecancel := context.WithTimeout(ctx, f.connectTimeout)
			explained = explainSession(ectx, ac.Config(), dcli, rerr).Error()
			ecancel()
		}
		app.QueueUpdateDraw(func() {
			switch {
			case tctx.Err() != nil:
				closeTerm() // user detached (Ctrl-]) — just close
			case rerr != nil:
				closeTerm()
				u.info(explained)
			case code == 126 || code == 127:
				// The shell could not start (127 = not found, 126 = not
				// executable — e.g. no bash in the image). Keep the pane up so
				// the error output stays readable. Any OTHER exit code means the
				// shell ran and the user ended it (exit / Ctrl-D), possibly with
				// a non-zero last-command status — so close the pane, don't make
				// the user dismiss it a second time.
				tv.showEnded(fmt.Sprintf("[swarmshell] %v exited with code %d — press any key to close", command, code))
			default:
				closeTerm() // shell exited (user typed exit / Ctrl-D) — close
			}
		})
	})
	app.EnableMouse(false) // hand the mouse to the terminal for native copy
	ov.show(tv, tv)
}

func (u *ui) containerMenu(c resolve.Candidate) {
	ac, f, ctree := u.agents, u.f, u.ctree
	ep := resolve.Endpoint{DialHost: c.DialHost, ContainerID: c.ContainerID, NodeID: c.NodeID, NodeName: c.NodeName}
	list := tview.NewList().ShowSecondaryText(false)
	list.SetBorder(true).SetTitle(fmt.Sprintf(" %s on %s — checking shells… ", dockerfmt.OrDash(c.Service), dockerfmt.OrDash(c.NodeName)))
	ov := u.overlayFor(pageMenu, ctree, footerKeys("j/k", "move", "Enter", "select", "Esc", "cancel"))
	closeMenu := ov.Close

	// Optimistic until the shell probe returns; then unavailable shells grey.
	bashOK, shOK, probed := true, true, false
	render := func() {
		cur := list.GetCurrentItem()
		list.Clear()
		list.AddItem("logs", "", 0, func() { closeMenu(); u.showLogs(c) })
		list.AddItem(shellLabel("bash", bashOK, probed), "", 0, func() {
			if bashOK {
				closeMenu()
				u.openTerminal(c, []string{"bash"}, true, "")
			}
		})
		list.AddItem(shellLabel("sh", shOK, probed), "", 0, func() {
			if shOK {
				closeMenu()
				// tty=true: an interactive sh needs a PTY so its line discipline
				// turns ^C into SIGINT for the foreground process (and gives line
				// editing / job control), same as bash.
				u.openTerminal(c, []string{"sh"}, true, "")
			}
		})
		// Shell in as a specific user/UID (docker exec -u), for images whose
		// default user lacks the tools or permissions you need.
		list.AddItem("shell as user…", "", 0, func() {
			closeMenu()
			u.userPrompt(c, func(usr string) {
				if bashOK {
					u.openTerminal(c, []string{"bash"}, true, usr)
				} else {
					u.openTerminal(c, []string{"sh"}, true, usr) // PTY: ^C → SIGINT, line editing
				}
			})
		})
		list.AddItem("port forward", "", 0, func() { closeMenu(); u.portPrompt(c) })
		// The two halves of `swarmshell cp`, on the container the tree is
		// pointing at. Container-to-container stays on the command line: it
		// needs a second container picked, which this UI has nowhere else.
		list.AddItem("copy file out of container…", "", 0, func() { closeMenu(); u.copyFilePrompt(c, ep, copyFromContainer) })
		list.AddItem("copy file into container…", "", 0, func() { closeMenu(); u.copyFilePrompt(c, ep, copyIntoContainer) })
		list.AddItem("inspect container (node-local)", "", 0, func() { closeMenu(); u.inspectContainer(c, ep) })
		list.AddItem("copy container id", "", 0, func() { closeMenu(); u.copyToClipboard(c.ContainerID) })
		// Red like every other destructive action (dangerKey, "remove service").
		list.AddItem("[red]kill task (swarm reschedules it)[-]", "", 0, func() { closeMenu(); u.confirmKillTask(c, ep) })
		list.AddItem("cancel", "", 0, closeMenu)
		if cur >= 0 && cur < list.GetItemCount() {
			list.SetCurrentItem(cur)
		}
	}
	render()
	list.SetInputCapture(func(ev *tcell.EventKey) *tcell.EventKey {
		if ev.Key() == tcell.KeyEscape {
			closeMenu()
			return nil
		}
		return vimListKeys(ev)
	})

	async(u, "ui.containers.probeShells", func(ctx context.Context) ([2]bool, error) {
		b, s := ac.ProbeShells(ctx, ep, f.connectTimeout)
		return [2]bool{b, s}, nil
	}, func(ok [2]bool, _ error) {
		bashOK, shOK, probed = ok[0], ok[1], true
		list.SetTitle(fmt.Sprintf(" %s on %s — actions ", dockerfmt.OrDash(c.Service), dockerfmt.OrDash(c.NodeName)))
		render()
	})

	// Height tracks the item count: 11 items plus the border.
	ov.show(centered(list, 48, 13), list)
}

// inspectContainer opens the inspect overlay on the node-local `docker
// container inspect` of c, fetched from its node's agent (InspectContainer) —
// the runtime state the manager's task inspect cannot show. The document is
// never logged: it carries the container's environment.
func (u *ui) inspectContainer(c resolve.Candidate, ep resolve.Endpoint) {
	ac, ctx, timeout := u.agents, u.ctx, u.f.connectTimeout
	u.showInspect(fmt.Sprintf("container %s (%s) on %s", dockerfmt.ShortID(c.ContainerID), dockerfmt.OrDash(c.Service), dockerfmt.OrDash(c.NodeName)),
		"ui.inspect.container", "", statsSubject{containerID: c.ContainerID},
		func() ([]swarmops.InspectLine, string, error) {
			raw, err := ac.InspectContainer(ctx, ep, timeout)
			if err != nil {
				return nil, "", err
			}
			return swarmops.ContainerInspectViews(raw)
		})
}

// copyToClipboard puts text on the system clipboard (OSC52, like the yank key)
// and says so in the footer.
func (u *ui) copyToClipboard(text string) {
	if u.screen == nil || text == "" {
		return
	}
	u.screen.SetClipboard([]byte(text))
	u.flash(" [green]✓ copied to clipboard[white]")
}

// confirmKillTask asks before SIGKILLing c through its node's agent
// (KillContainer). Swarm, not the agent, replaces the task — the confirm text
// says so, because "kill" alone reads as "and it stays dead".
func (u *ui) confirmKillTask(c resolve.Candidate, ep resolve.Endpoint) {
	ac, timeout := u.agents, u.f.connectTimeout
	msg := fmt.Sprintf("Kill task container %s of %s on %s?\n\n"+
		"It gets SIGKILL now; Swarm then starts a replacement task per the "+
		"service's restart policy.", dockerfmt.ShortID(c.ContainerID), dockerfmt.OrDash(c.Service), dockerfmt.OrDash(c.NodeName))
	u.confirm(msg, "Kill", u.ctree, func() {
		u.app.SetFocus(u.ctree)
		u.flash(" killing " + dockerfmt.ShortID(c.ContainerID) + "…")
		mutateDo(u, "ui.containers.kill", "container kill", func(ctx context.Context) error {
			return ac.KillContainer(ctx, ep, timeout)
		}, func(err error) {
			if err != nil {
				u.info("Kill failed: " + err.Error())
				return
			}
			u.flash(" [green]✓ killed " + dockerfmt.ShortID(c.ContainerID) + " — swarm reschedules the task[white]")
			u.treeTab().load()
		})
	})
}

// svcBadges is a service row's health marker and its resource readings — the
// worst across its containers — kept apart because each lands in its own
// column and a single string could not be padded into two.
//
// The usage cell is never empty — before the first reading it is the
// unmeasured badge, so the first frame already has its columns. Health is
// empty when there is nothing to say.
func (t *treeTab) svcBadges(service string) (health, usage string) {
	st := t.st()
	u := t.u
	if len(u.usage) == 0 {
		return "", usageBadge(containerUsage{})
	}
	health = strings.TrimSpace(healthBadge(clusterread.HealthOf(u.usage, st.cands, service)))
	agg, _ := serviceUsage(u.usage, st.cands, service)
	return health, usageBadge(agg.containerUsage)
}

// stackHealth folds the healthcheck verdicts of every container under a stack
// into one count.
func (t *treeTab) stackHealth(services []resolve.Service) clusterread.ServiceHealth {
	st := t.st()
	u := t.u
	var out clusterread.ServiceHealth
	if len(u.usage) == 0 {
		return out
	}
	for _, svc := range services {
		h := clusterread.HealthOf(u.usage, st.cands, svc.Name)
		out.Healthy += h.Healthy
		out.Unhealthy += h.Unhealthy
		out.Starting += h.Starting
		out.Unknown += h.Unknown
	}
	return out
}

// svcColor is the tree colour for a service row: the progress verdict,
// overridden when the healthchecks disagree with it.
func (t *treeTab) svcColor(s resolve.Service) tcell.Color {
	st := t.st()
	u := t.u
	base := progressColor(s)
	if len(u.usage) == 0 {
		return base
	}
	return healthColor(base, clusterread.HealthOf(u.usage, st.cands, s.Name))
}

// loadUsage refreshes the live resource readings in the background and re-marks
// the tree when they land.
//
// Deliberately not part of fetchTree: usage comes from the node agents
// rather than the manager, is best-effort, and can be slower than the tree
// fetch. Folding it in would make the whole tree wait on the slowest agent —
// and an agent too old to know the RPC would then break the view instead of
// just leaving the badges off.
func (u *ui) loadUsage() {
	v, ok := u.connected()
	if !ok {
		return
	}
	ctx, ac, r, timeout := v.ctx, v.ac, v.r, v.f.connectTimeout
	// Fetched even while an overlay is open: the inspect STATS view shows these
	// readings and promises to refresh, and the history must not have a hole
	// for every minute someone spends in a dialog. The fan-out runs off the
	// main loop; what an overlay must not pay for is remarkUsage's walk of the
	// whole tree, so only that waits until the tree is on screen again.
	busy := &u.usageBusy // this cluster's flag, taken here: the goroutine must not look u.clusterState up
	if !busy.CompareAndSwap(false, true) {
		return
	}
	gen := u.generation()
	go func() {
		defer busy.Store(false)
		start := time.Now()
		nodes, err := r.Nodes(ctx)
		if err != nil {
			clientlog.Timed("ui.loadUsage", start, err)
			return
		}
		byContainer, byNode := ac.Usage(ctx, nodes, timeout)
		clientlog.Timed("ui.loadUsage", start, nil)
		if ctx.Err() != nil {
			return
		}
		u.onCluster(gen, func() {
			u.usage, u.nodeUse = byContainer, byNode
			if u.usageHist == nil {
				u.usageHist = map[string]*usageRing{}
			}
			recordUsage(u.usageHist, time.Now(), byContainer)
			if u.onUsage != nil {
				u.onUsage()
			}
			if u.active == "nodes" {
				u.nodeTab().render() // CPU% / MEM% come from this pass
			}
			if u.overlayOpen() {
				return // the badges catch up when the tree is back
			}
			// Re-mark rather than rebuild: the readings only change row text, and
			// rebuilding would fight the operator's cursor and fold state.
			u.treeTab().remarkUsage()
		})
	}()
}

// remarkUsage refreshes the badge on every row in place, leaving the tree's
// shape, cursor and fold state alone.
func (t *treeTab) remarkUsage() {
	st := t.st()
	t.growHealthColumn(st)
	t.growLeafMarkers(st)
	t.alignUsage(st)
	t.root.Walk(func(n, parent *tview.TreeNode) bool {
		switch ref := n.GetReference().(type) {
		case svcRef:
			t.markService(n)
			if svc, ok := st.byName[ref.name]; ok {
				n.SetColor(t.svcColor(svc))
			}
		case resolve.Candidate:
			if _, ok := st.leafBase[ref.ContainerID]; ok {
				n.SetText(t.leafText(st, ref))
			}
		}
		return true
	})
}

// keys is the key handler of the container tree.
//
// On the tree the search key opens search and fold/unfold (h/l by default)
// collapse/expand the service under the cursor; j/k stay down/up via the
// shared keys.
func (t *treeTab) keys(ev *tcell.EventKey) *tcell.EventKey {
	// g / G (and Home / End) jump the SELECTION to the first / last row. tview's
	// tree only scrolls on them and leaves the cursor where it was — off screen,
	// so the next j or Enter acts on a row the operator can no longer see.
	if top, ok := treeEdgeKey(ev); ok {
		if n := treeEdgeNode(t.root, top); n != nil {
			t.tree.SetCurrentNode(n)
		}
		return nil
	}
	if ev.Key() == tcell.KeyRune {
		for _, b := range t.runeBindings() {
			if b.key == ev.Rune() {
				b.run()
				return nil
			}
		}
	}
	return t.u.tabKeys(ev)
}

// treeBinding is one key of the tree: the rune and what it does.
type treeBinding struct {
	key rune
	run func()
}

// runeBindings is the tree's own keys, from the live keymap — add a tree key
// here. Order matters only when keys.yaml binds two actions to one key: the
// first one wins, as the switch this replaced did.
func (t *treeTab) runeBindings() []treeBinding {
	u, km := t.u, t.u.km
	return []treeBinding{
		{km.Search, func() { u.startSearch("containers") }},
		{km.ContainerInspect, u.inspectCurrent},
		{km.Logs, t.logsUnderCursor},
		{km.SecurityRisks, u.showSecurityRisks},
		// Remove the service under the cursor, without the detour through the
		// inspect overlay. Destructive, so it defaults to capital X (like X in
		// the inspect) and is always behind a confirm.
		{km.ServiceRemove, t.removeUnderCursor},
		{km.Fold, t.fold},
		{km.Unfold, t.unfold},
		{km.StackFile, u.openStackFileMenu},
		{km.StackGroup, t.toggleStackGroup},
		{km.ImageFull, t.toggleImageFull},
		{km.Forward, t.forwardUnderCursor},
	}
}

// logsUnderCursor opens the logs of the row under the cursor.
func (t *treeTab) logsUnderCursor() {
	if n := t.tree.GetCurrentNode(); n != nil {
		t.u.showLogsForNode(n)
	}
}

// fold collapses the node under the cursor. tview's TreeView has no fold key
// — Left/Right only move the cursor — so fold explicitly. On a node that
// cannot fold (a container leaf, or an already-closed service inside a
// stack), step out to the parent instead, so repeated presses walk up:
// container → service → stack.
func (t *treeTab) fold() {
	n := t.tree.GetCurrentNode()
	if n == nil {
		return
	}
	switch {
	case isStackNode(n):
		n.SetExpanded(false)
		t.markStack(n)
	case isServiceNode(n) && n.IsExpanded():
		n.SetExpanded(false)
		t.markService(n)
	default:
		if p := parentOf(t.root, n); p != nil && p != t.root {
			t.tree.SetCurrentNode(p)
		}
	}
}

// unfold expands the node under the cursor; if it is already open, it
// descends into it.
func (t *treeTab) unfold() {
	n := t.tree.GetCurrentNode()
	if n == nil || !(isServiceNode(n) || isStackNode(n)) {
		return
	}
	if n.IsExpanded() && len(n.GetChildren()) > 0 {
		t.tree.SetCurrentNode(n.GetChildren()[0])
		return
	}
	n.SetExpanded(true)
	if isStackNode(n) {
		t.markStack(n)
	} else {
		t.markService(n)
	}
}

// toggleStackGroup toggles stack grouping. Only meaningful once something
// carries a stack label; say so rather than redrawing an identical tree.
func (t *treeTab) toggleStackGroup() {
	u := t.u
	if !anyStacked(t.st().svcs) {
		u.flash(" [gray]no service carries a stack label[white]")
		return
	}
	t.groupByStack = !t.groupByStack
	t.render()
	if t.groupByStack {
		u.flash(" [green]grouped by stack[white]")
	} else {
		u.flash(" [green]flat service list[white]")
	}
}

// toggleImageFull switches the detail block between the shortened image
// reference and the whole one — registry, namespace and the full digest.
func (t *treeTab) toggleImageFull() {
	t.setImageFull(!t.imageFull)
	if t.imageFull {
		t.u.flash(" [green]full image references, digests included[white]")
	} else {
		t.u.flash(" [green]image references shortened to fit[white]")
	}
}

// setImageFull applies the preference and redraws. It is split out of the key
// handler so the redraw can be exercised without a running application: flash
// writes straight into the footer widget, which a test has no reason to build.
func (t *treeTab) setImageFull(on bool) {
	t.imageFull = on
	t.render()
}

// forwardUnderCursor opens the port-forward form. On a service node it
// forwards to the task under the cursor — exactly one, like kubectl does with
// a pod. Forwarding "the service" would have to load-balance, which makes
// debugging misleading.
func (t *treeTab) forwardUnderCursor() {
	n := t.tree.GetCurrentNode()
	if n == nil {
		return
	}
	if c, ok := n.GetReference().(resolve.Candidate); ok {
		t.u.portPrompt(c)
	} else if kids := n.GetChildren(); len(kids) > 0 {
		if c, ok := kids[0].GetReference().(resolve.Candidate); ok {
			t.u.portPrompt(c)
		}
	}
}

// treeEdgeKey reports whether ev asks for the first (top) or last row: g / Home
// or G / End.
func treeEdgeKey(ev *tcell.EventKey) (top, ok bool) {
	switch {
	case ev.Key() == tcell.KeyHome, ev.Key() == tcell.KeyRune && ev.Rune() == 'g':
		return true, true
	case ev.Key() == tcell.KeyEnd, ev.Key() == tcell.KeyRune && ev.Rune() == 'G':
		return false, true
	}
	return false, false
}

// treeEdgeNode returns the first or last row the tree shows under root (which
// itself is hidden): the first top-level node, or the deepest last node along
// the expanded branches.
func treeEdgeNode(root *tview.TreeNode, top bool) *tview.TreeNode {
	kids := root.GetChildren()
	if len(kids) == 0 {
		return nil
	}
	if top {
		return kids[0]
	}
	n := kids[len(kids)-1]
	for n.IsExpanded() && len(n.GetChildren()) > 0 {
		c := n.GetChildren()
		n = c[len(c)-1]
	}
	return n
}
