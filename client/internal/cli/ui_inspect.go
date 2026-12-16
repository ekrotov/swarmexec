// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"

	"swarmshell/client/internal/clientlog"
	"swarmshell/client/internal/clusterread"
	"swarmshell/client/internal/resolve"
	"swarmshell/client/internal/swarmops"
	"swarmshell/internal/dockerfmt"
)

// inspectView is one open inspect overlay: a table rendered from structured
// inspect lines (or the raw JSON), with its own key handling and sub-overlays
// (spec diff, the actions menu, the image version picker). Its state was
// formerly ~11 locals shared by the closures inside showInspect; promoting them
// onto a struct lets the render half (populate) and the input half (handleKey)
// be plain methods instead of one ~375-line closure nest.
type inspectView struct {
	u       *ui
	title   string
	op      string                                         // clientlog label for the initial fetch
	editSvc string                                         // "" for a task/container inspect — disables the service editor keys
	subject statsSubject                                   // what the STATS view measures
	fetch   func() ([]swarmops.InspectLine, string, error) // pure data source (see inspect.go)

	table      *tview.Table
	tabs       *tview.TextView // the view strip, pinned above the scrolling table
	frame      *tview.Flex     // strip + table; carries the border and title
	lines      []swarmops.InspectLine
	rawJSON    string
	plain      []string        // plain text of each current row, for copy
	rowNet     map[int]string  // table row -> network name, for collapsible net rows
	rowUpgrade map[int]string  // table row -> target image ref, for the upgrade row
	hasUpgrade bool            // an upgrade row is present (for the footer hint)
	upInfo     *upgradeInfo    // the upgrade's picker data, so "u" works from any row
	expanded   map[string]bool // which networks are expanded
	loaded     bool
	mode       inspMode

	setHelp func(string)
	ov      *overlay
}

// newInspectWidgets builds the overlay's three widgets and their nesting. The
// border belongs to the FRAME, not the table: that is what keeps the tab strip
// inside the box and pinned while the table scrolls beneath it.
//
// It is a function of its own so the tests build the same arrangement the app
// does — populate writes to all three, and a test double missing one of them
// would only fail at the moment it is dereferenced.
func newInspectWidgets() (*tview.Table, *tview.TextView, *tview.Flex) {
	table := tview.NewTable().SetSelectable(true, false)
	tabs := tview.NewTextView().SetDynamicColors(true)
	frame := tview.NewFlex().SetDirection(tview.FlexRow).
		AddItem(tabs, 1, 0, false).
		AddItem(table, 0, 1, true)
	frame.SetBorder(true)
	return table, tabs, frame
}

// showInspect opens an inspect overlay for one entity. title/op are display and
// logging labels; editSvc is the service name for a service inspect (enabling the
// editor keys) or "" for a task/container; fetch yields the structured + raw
// views. It builds an inspectView and hands off to its methods.
//
// The overlay has two views: a tabular, operator-first summary (default) and
// the raw daemon JSON, toggled with `t`. fetch runs off the UI goroutine so a
// slow manager cannot freeze the loop.
func (u *ui) showInspect(title string, op string, editSvc string, subject statsSubject, fetch func() ([]swarmops.InspectLine, string, error)) {
	table, tabs, frame := newInspectWidgets()
	iv := &inspectView{
		u:          u,
		title:      title,
		op:         op,
		editSvc:    editSvc,
		subject:    subject,
		fetch:      fetch,
		table:      table,
		tabs:       tabs,
		frame:      frame,
		rowNet:     map[int]string{},
		rowUpgrade: map[int]string{},
		expanded:   map[string]bool{},
		setHelp:    func(string) {},
	}
	iv.open()
}

// inspMode is which of the overlay's three views is showing. "t" cycles them
// rather than each getting its own key: they are the same object read three
// ways, and the footer names whichever comes next.
type inspMode int

const (
	inspModeTable inspMode = iota // the operator-first tabular summary
	inspModeStats                 // live resource usage (see stats.go)
	inspModeRaw                   // the raw daemon JSON
)

// next cycles table -> stats -> raw -> table.
func (m inspMode) next() inspMode { return (m + 1) % 3 }

func (m inspMode) label() string {
	switch m {
	case inspModeStats:
		return "stats"
	case inspModeRaw:
		return "raw json"
	default:
		return "table"
	}
}

// inspModes is the strip's order, and the order the digits 1-3 select.
var inspModes = []inspMode{inspModeTable, inspModeStats, inspModeRaw}

// inspTabStrip renders the overlay's views as a tab bar, in the same shape as
// the main window's: the label, then the digit that selects it, the current one
// in the accent colour.
//
// It exists because naming only the NEXT view — which is all the footer's "t"
// hint could do — hid the whole feature. An operator who never pressed "t"
// twice had no way to learn there was a resource-usage view at all, and the one
// hint they did see ("t raw json", once they were in stats) described something
// else. Three named tabs say what the overlay holds without anyone having to
// step through it.
func inspTabStrip(active inspMode) string {
	var b strings.Builder
	for i, m := range inspModes {
		lbl, num := "[#94a3b8]", "[#64748b]"
		if m == active {
			lbl, num = "[#2dd4bf::b]", "[#2dd4bf::b]"
		}
		fmt.Fprintf(&b, "  %s%s[-::B] %s%d[-::B] ", lbl, m.label(), num, i+1)
	}
	return b.String()
}

// statsSubject says what the STATS view should measure: a whole service (every
// container of it) or one container.
type statsSubject struct {
	service     string
	containerID string
}

// keysText builds the footer key hints for the current mode.
func (iv *inspectView) keysText() string {
	// Front-load the escape hatches ("Esc/<quit> back" and "? help") so that,
	// when this dense line overflows a narrow terminal, it is the tail of
	// actions that clips — never the way out or the pointer to the full key
	// list. "?" opens the complete reference (showHelp).
	//
	// The views are named by the strip at the top of the overlay, so the footer
	// only has to say how to reach them. It used to name the next one instead,
	// which was the only place they were named at all — and it could never show
	// more than one of the three.
	km := iv.u.km
	parts := []string{"[yellow]Esc/" + keyLabel(km.Quit) + "[white] back", "[yellow]?[white] help", "[yellow]j/k[white] move",
		"[yellow]" + keyLabel(km.Copy) + "/Enter[white] copy line", "[yellow]1-3/t[white] view"}
	if iv.editSvc != "" {
		// The ~14 editor actions live behind the "a" menu (showActions);
		// the footer stays short. X (destructive) stays a bare key.
		parts = append(parts, "[yellow]a[white] actions", keyTag(dangerKey("X"))+" remove")
		// "u" is offered whenever a version can be set at all, not just when a
		// newer one exists — pinning or rolling back to a specific tag is just
		// as valid. The wording distinguishes the two.
		switch {
		case iv.hasUpgrade:
			parts = append(parts, "[yellow]u[white] update version")
		case iv.upInfo != nil:
			parts = append(parts, "[yellow]u[white] set version")
		}
	}
	return " " + strings.Join(parts, "  ")
}

func (iv *inspectView) setFooter(status string) {
	t := iv.keysText()
	if status != "" {
		t = " " + status + "  ·" + t
	}
	iv.setHelp(t)
}

// populate renders the table from the current lines (or raw JSON) — the view
// half of the overlay. It rebuilds the row→network and row→upgrade maps used by
// handleKey and keeps the selection stable across re-renders.
func (iv *inspectView) populate() {
	table := iv.table
	// The strip names the current view, so the title no longer repeats it.
	iv.frame.SetTitle(" inspect " + iv.title + " ")
	iv.tabs.SetText(inspTabStrip(iv.mode))
	keepRow, _ := table.GetSelection()
	table.Clear()
	iv.plain = iv.plain[:0]
	clear(iv.rowNet)
	clear(iv.rowUpgrade)
	iv.hasUpgrade = false
	iv.upInfo = nil
	if !iv.loaded {
		table.SetCell(0, 0, loadingCell())
		iv.plain = append(iv.plain, "")
		iv.setFooter("")
		return
	}
	p := &inspRows{iv: iv, firstSel: -1}
	switch iv.mode {
	case inspModeRaw:
		for _, ln := range strings.Split(iv.rawJSON, "\n") {
			p.put(ln, tcell.ColorWhite, false, true, ln, "")
		}
	case inspModeStats:
		for _, ln := range iv.statsLines() {
			p.put(ln.text, ln.color, ln.bold, ln.text != "", strings.TrimSpace(ln.text), "")
		}
	default:
		for _, ln := range iv.lines {
			iv.putLine(p, ln)
		}
	}
	table.ScrollToBeginning()
	firstSel := max(p.firstSel, 0)
	if keepRow > 0 && keepRow < p.r {
		table.Select(keepRow, 0)
	} else {
		table.Select(firstSel, 0)
	}
	iv.setFooter("")
}

// inspRows is populate's row writer: put adds the next table row together
// with its plain (copy) text and network key, and remembers the first row the
// cursor may land on.
type inspRows struct {
	iv       *inspectView
	r        int // the next row
	firstSel int // -1 until a selectable row is written
}

func (p *inspRows) put(text string, color tcell.Color, bold, selectable bool, plainText, net string) {
	cell := tview.NewTableCell(tview.Escape(text)).SetTextColor(color).SetSelectable(selectable)
	if bold {
		cell.SetAttributes(tcell.AttrBold)
	}
	p.iv.table.SetCell(p.r, 0, cell)
	p.iv.plain = append(p.iv.plain, plainText)
	if net != "" {
		p.iv.rowNet[p.r] = net
	}
	if selectable && p.firstSel < 0 {
		p.firstSel = p.r
	}
	p.r++
}

// putLine writes one line of the service view, styled by its kind.
func (iv *inspectView) putLine(p *inspRows, ln swarmops.InspectLine) {
	switch ln.Kind {
	case swarmops.InspectTitle:
		p.put(ln.Text, tcell.ColorAqua, true, false, ln.Text, "")
	case swarmops.InspectHeader:
		p.put(ln.Text, tcell.ColorAqua, false, false, ln.Text, "")
	case swarmops.InspectDim:
		p.put(ln.Text, tcell.ColorGray, false, false, ln.Text, "")
	case swarmops.InspectBlank:
		p.put("", tcell.ColorWhite, false, false, "", "")
	case swarmops.InspectNet:
		iv.putNet(p, ln)
	case swarmops.InspectUpgrade:
		iv.rowUpgrade[p.r] = ln.Upgrade // the row this line is about to occupy
		p.put("  "+ln.Text, tcell.ColorYellow, true, true, ln.Text, "")
		iv.hasUpgrade = true
		iv.upInfo = &upgradeInfo{
			repo:    ln.UpRepo,
			current: ln.UpCurrent,
			target:  ln.Upgrade,
			newer:   ln.UpNewer,
			all:     ln.UpAll,
		}
	case swarmops.InspectImage:
		// Renders like any field, but it is what makes "u" available even
		// when no newer version exists: pinning or rolling back to a
		// specific tag is a normal thing to want.
		p.put(ln.Text, tcell.ColorWhite, false, true, strings.TrimSpace(ln.Text), "")
		if ln.UpRepo != "" && iv.upInfo == nil {
			iv.upInfo = &upgradeInfo{
				repo:    ln.UpRepo,
				current: ln.UpCurrent,
				newer:   ln.UpNewer,
				all:     ln.UpAll,
			}
		}
	case swarmops.InspectUpdate:
		color := tcell.ColorYellow // updating
		if ln.UpdateState == "rollback_started" {
			color = tcell.ColorOrange
		}
		p.put("  "+ln.Text, color, true, false, ln.Text, "")
	default: // swarmops.InspectField
		p.put(ln.Text, tcell.ColorWhite, false, true, ln.Text, "")
	}
}

// putNet writes a network row and, when expanded, its drill-down. Two levels:
// the network row expands to its DNS names, and below them a "N containers"
// row expands to the addresses of the containers behind the VIP.
func (iv *inspectView) putNet(p *inspRows, ln swarmops.InspectLine) {
	head := fmt.Sprintf("  %s %s%s", expandMarker(iv.expanded[ln.Net]), ln.Text, lockIcon(ln.Encrypted))
	if ln.Addr != "" {
		head += fmt.Sprintf("  %s %s", ln.AddrLabel, ln.Addr)
	}
	if ln.Note != "" {
		head += "  (" + ln.Note + ")"
	} else {
		head += fmt.Sprintf("  (%d dns names)", ln.Count)
	}
	// Copying a network row yields the address rather than the name:
	// it is the one value on the row you paste somewhere else.
	p.put(head, tcell.ColorWhite, false, true, netRowCopy(ln), ln.Net)
	if !iv.expanded[ln.Net] {
		return
	}
	for _, c := range ln.Children {
		p.put("      "+c, tcell.ColorGray, false, true, c, "")
	}
	if len(ln.Tasks) == 0 {
		return
	}
	key := netTasksKey(ln.Net)
	p.put(fmt.Sprintf("      %s %s", expandMarker(iv.expanded[key]), plural(len(ln.Tasks), "container")),
		tcell.ColorWhite, false, true, "", key)
	if iv.expanded[key] {
		for _, t := range ln.Tasks {
			p.put("          "+t.Text, tcell.ColorGray, false, true, t.Copy, "")
		}
	}
}

// netTasksKey is the collapse key of a network's container drill-down, kept
// distinct from the network's own key so the two levels toggle independently.
// A NUL cannot occur in a Docker network name, so it can never collide.
func netTasksKey(net string) string { return "\x00containers\x00" + net }

// plural renders a count with its noun: "1 container", "3 containers".
func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

func expandMarker(expanded bool) string {
	if expanded {
		return "-"
	}
	return "+"
}

func lockIcon(encrypted bool) string {
	if encrypted {
		return " 🔒"
	}
	return ""
}

// netRowCopy is what y/Enter yields on a network row: its address without the
// mask — the value an operator wants to paste — falling back to the network
// name when the attachment has none.
func netRowCopy(ln swarmops.InspectLine) string {
	if ln.Addr != "" {
		return swarmops.StripMask(ln.Addr)
	}
	return ln.Text
}

func (iv *inspectView) copyLine() {
	r, _ := iv.table.GetSelection()
	if r < 0 || r >= len(iv.plain) {
		return
	}
	txt := strings.TrimSpace(iv.plain[r])
	if txt == "" || iv.u.screen == nil {
		return
	}
	iv.u.screen.SetClipboard([]byte(txt))
	// Never the text itself. In the raw-JSON view every line of the service
	// inspect is selectable, including "Env": ["POSTGRES_PASSWORD=hunter2" ],
	// so logging the row verbatim persists a secret in cleartext to
	// swarmshell.log — where it outlives the session and travels with any log
	// collection. The row index and length are enough to trace a copy.
	clientlog.L().Debug("inspect copy", "row", r, "chars", len([]rune(txt)))
	iv.setFooter("[green]✓ copied to clipboard[white]")
}

func (iv *inspectView) close() {
	if iv.ov != nil {
		iv.ov.Close() // runs releaseUsage
	} else {
		iv.releaseUsage()
	}
}

// releaseUsage stops the usage pass feeding this view. It hangs on the overlay's
// onClose so that a cluster switch, which closes the overlay without calling
// close, ends it too.
func (iv *inspectView) releaseUsage() {
	if iv.u.onUsageOwner == iv {
		iv.u.onUsage, iv.u.onUsageOwner = nil, nil
	}
}

// reload re-fetches the inspect (after an edit) and refreshes the tree.
func (iv *inspectView) reload() {
	u := iv.u
	u.treeTab().load()
	async(u, iv.op+".reload", iv.fetchCtx, func(d inspData, err error) {
		if err != nil || !u.pages.HasPage(pageInspect) {
			return
		}
		iv.lines, iv.rawJSON, iv.loaded = d.lines, d.raw, true
		iv.populate()
	})
}

// openDiff shows a unified diff of the service's current spec against its
// PreviousSpec (what the last rolling update changed). Service-only.
func (iv *inspectView) openDiff() {
	u := iv.u
	pages, dcli, svc := u.pages, u.dcli, iv.editSvc
	tv := tview.NewTextView().SetDynamicColors(true).SetScrollable(true).SetWrap(false)
	tv.SetBorder(true).SetTitle(fmt.Sprintf(" diff %s — previous → current ", iv.editSvc))
	dov := u.overlayFor(pageInspectDiff, iv.table, footerKeys("j/k", "scroll", "g/G", "top/bottom", "Esc", "back"))
	closeDiff := dov.Close
	tv.SetInputCapture(func(ev *tcell.EventKey) *tcell.EventKey {
		if ev.Key() == tcell.KeyEscape || (ev.Key() == tcell.KeyRune && (ev.Rune() == iv.u.km.Quit || ev.Rune() == 'd')) {
			closeDiff()
			return nil
		}
		return ev
	})
	tv.SetText(loadingText)
	dov.show(centered(tv, 100, 32), tv)
	async(u, "ui.inspect.diff", func(ctx context.Context) (swarmops.SpecDiff, error) {
		return swarmops.LoadSpecDiff(ctx, dcli, svc)
	}, func(d swarmops.SpecDiff, derr error) {
		lines, hasPrev := d.Lines, d.HasPrev
		if !pages.HasPage(pageInspectDiff) {
			return
		}
		switch {
		case derr != nil:
			tv.SetText("[red]error: " + tview.Escape(derr.Error()) + "[white]")
		case !hasPrev:
			tv.SetText("[gray]No previous version to diff — this service has not been updated since it was created.[white]")
		case len(lines) == 0:
			tv.SetText("[gray]No field-level differences between the current and previous spec (only metadata changed).[white]")
		default:
			var b strings.Builder
			b.WriteString("previous → current   ([red]- removed[white]  [green]+ added[white])\n\n")
			for _, l := range lines {
				switch {
				case strings.HasPrefix(l, "+ "):
					b.WriteString("[green]" + tview.Escape(l) + "[white]\n")
				case strings.HasPrefix(l, "- "):
					b.WriteString("[red]" + tview.Escape(l) + "[white]\n")
				default:
					b.WriteString(tview.Escape(l) + "\n")
				}
			}
			tv.SetText(b.String())
			tv.ScrollToBeginning()
		}
	})
}

// openRollback rolls the service back to its previous spec. The diff is shown
// first, inside the confirm: "current → previous" is exactly the reverse of the
// diff view, so the operator sees what will be undone before agreeing to it —
// the reason to do this here rather than on the command line.
func (iv *inspectView) openRollback() {
	u := iv.u
	dcli := u.dcli
	svc := iv.editSvc

	async(u, "ui.inspect.rollback.diff", func(ctx context.Context) (swarmops.SpecDiff, error) {
		return swarmops.LoadSpecDiff(ctx, dcli, svc)
	}, func(d swarmops.SpecDiff, err error) {
		lines, hasPrev := d.Lines, d.HasPrev
		switch {
		case err != nil:
			u.info("rollback: " + err.Error())
			return
		case !hasPrev:
			// Not an error: the service simply has never been updated.
			u.info(fmt.Sprintf("%q has no previous version to roll back to —\nit has not been updated since it was created.", svc))
			return
		}

		u.confirm(rollbackConfirmText(svc, lines), "Roll back", iv.table, func() {
			mutateDo(u, "ui.inspect.rollback", "rollback", func(ctx context.Context) error {
				return swarmops.RollbackService(ctx, dcli, svc)
			}, func(rerr error) {
				if rerr != nil {
					u.info("rollback failed: " + rerr.Error())
					return
				}
				u.flash(fmt.Sprintf(" [green]✓ rolling back %q[white]", svc))
				iv.reload()
			})
		})
	})
}

// rollbackDiffPreviewLines caps the diff shown inside the confirm dialog; the
// full diff stays one key away (d).
const rollbackDiffPreviewLines = 12

// rollbackConfirmText builds the confirm body for a rollback. diffLines come
// from serviceDiffLines and read previous → current; a rollback reverses that,
// so the markers are swapped: what the update ADDED will be removed, and what it
// REMOVED will come back. Getting this the wrong way round would show the
// operator the opposite of what is about to happen, so it is kept pure and
// tested rather than inlined in the overlay.
func rollbackConfirmText(svc string, diffLines []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Roll %q back to its previous version?\n\n", svc)
	switch {
	case len(diffLines) == 0:
		b.WriteString("[gray]No field-level differences between the versions\n(only metadata changed).[white]\n")
	default:
		b.WriteString("This will undo:\n")
		shown := 0
		for _, l := range diffLines {
			if shown >= rollbackDiffPreviewLines {
				fmt.Fprintf(&b, "[gray]… and %d more (press d for the full diff)[white]\n", len(diffLines)-shown)
				break
			}
			switch {
			case strings.HasPrefix(l, "+ "): // added by the update → removed again
				b.WriteString("[red]- " + tview.Escape(strings.TrimPrefix(l, "+ ")) + "[white]\n")
			case strings.HasPrefix(l, "- "): // removed by the update → restored
				b.WriteString("[green]+ " + tview.Escape(strings.TrimPrefix(l, "- ")) + "[white]\n")
			default:
				b.WriteString(tview.Escape(l) + "\n")
			}
			shown++
		}
	}
	b.WriteString("\n[gray]The manager performs a rolling rollback using the\nservice's own rollback settings.[white]")
	return b.String()
}

// openVersionPicker opens the image-version picker for this service. Shared by
// the "u" key, Enter on the upgrade row, and the actions menu, so all three
// reach the same flow rather than three spellings of it.
func (iv *inspectView) openVersionPicker() {
	if iv.upInfo == nil || iv.editSvc == "" {
		return
	}
	iv.u.openImageVersionPicker(iv.editSvc, *iv.upInfo, iv.table, iv.reload)
}

// explainNoVersionPicker says why a version cannot be chosen for this image.
//
// Both causes are outside the operator's view, which is exactly why silence was
// the wrong answer: either the reference is not one that names a version we can
// resolve, or the registry would not list the repo's tags — commonly a private
// registry the client has no credentials for.
func (iv *inspectView) explainNoVersionPicker() {
	iv.u.info("No version can be set for this image.\n\n" +
		"Setting a version needs two things: an image reference that names a tag " +
		"(or a digest-pinned :latest), and a registry that will list the repo's " +
		"tags. One of them is missing here — most often the registry: a private " +
		"one the client has no credentials for returns nothing, and swarmshell " +
		"will not guess which versions exist.\n\n" +
		"The image can still be changed from the CLI:\n" +
		"  docker service update --image <repo>:<tag> " + iv.editSvc)
}

// serviceAction is one entry of the actions menu: what it is called and what it
// does. Separated from the widget so the menu's CONTENTS can be asserted — the
// bug this structure exists to prevent was an action that simply was not in the
// list, which no test of the list widget would have caught.
type serviceAction struct {
	key   rune // its letter in the actions menu; a direct inspect key only if in inspectDirectKeys
	label string
	run   func()
}

// inspectDirectKeys are the action letters a service inspect still runs
// straight from the table (review T-16): the lowercase ones that clash with
// nothing — u version, d diff, s scale, f force-update, e env — and X remove,
// which the footer advertises. Everything else (the Shift variants D S R P and
// p l n v r) is reached through the a menu only: with the footer naming just
// "a actions", a stray S opened the secrets editor unannounced and R (roll
// back) sat next to r (resources).
var inspectDirectKeys = map[rune]bool{'u': true, 'd': true, 's': true, 'f': true, 'e': true, 'X': true}

// serviceActions is everything the actions menu offers, in order.
func (iv *inspectView) serviceActions() []serviceAction {
	u, editSvc, table := iv.u, iv.editSvc, iv.table
	var out []serviceAction
	add := func(key rune, label string, fn func()) { out = append(out, serviceAction{key, label, fn}) }

	// Changing the image version is the most ordinary service change there is,
	// and until now it had no entry here — it was reachable only from the bare
	// "u" key, which is named in the inspect footer and nowhere else. Someone
	// looking for "how do I put this service on version X" opens this menu,
	// finds "Roll back to the previous version" (a different thing: the previous
	// SPEC, not a version you choose) and concludes it cannot be done.
	//
	// It sits first because it is the most-wanted, and its label distinguishes
	// the two cases the footer already distinguishes: a newer version exists, or
	// you are pinning/rolling back to one of your choosing.
	switch {
	case iv.upInfo != nil && iv.hasUpgrade:
		add('u', "update image version…", iv.openVersionPicker)
	case iv.upInfo != nil:
		add('u', "set image version…", iv.openVersionPicker)
	default:
		// Deliberately listed rather than hidden. An absent entry is what sent
		// the operator looking in the first place; this one answers the question
		// instead of leaving the menu silent about it.
		add('u', "set image version — unavailable for this image", iv.explainNoVersionPicker)
	}
	add('d', "diff spec (previous → current)", iv.openDiff)
	add('R', "roll back to the previous version", iv.openRollback)
	add('D', "placement diagnosis — why a task is missing", func() { u.showPlacementDiagnosis(editSvc, table) })
	add('s', "scale", func() { u.openScalePrompt(editSvc, table, iv.reload) })
	add('f', "force-update", func() { u.openForceUpdate(editSvc, table, iv.reload) })
	add('p', "edit ports", func() { u.openPortsEditor(editSvc, table, iv.reload) })
	add('l', "edit labels", func() { u.openLabelsEditor(editSvc, table, iv.reload) })
	add('e', "edit env", func() { u.openEnvEditor(editSvc, table, iv.reload) })
	add('n', "edit networks", func() { u.openNetworksEditor(editSvc, table, iv.reload) })
	add('S', "edit secrets", func() { u.openSecretsEditor(editSvc, table, iv.reload) })
	add('v', "edit mounts", func() { u.openMountsEditor(editSvc, table, iv.reload) })
	add('r', "edit resources", func() { u.openResourcesEditor(editSvc, table, iv.reload) })
	add('P', "edit placement", func() { u.openPlacementMenu(editSvc, table, iv.reload) })
	add('X', "[red]remove service[white]", func() {
		u.openRemoveService(editSvc, table, func() { iv.close(); u.treeTab().load() })
	})
	return out
}

// showActions groups every service editor/action behind one menu (opened with
// "a"), so the footer needn't spell out ~14 case-sensitive keys (d/D, s/S, p/P
// …). It is the one way to every action; a few (inspectDirectKeys) also run
// straight from the table. Inside the menu each action's letter selects it, so
// "a S" is the secrets editor. Service-only.
func (iv *inspectView) showActions() {
	u := iv.u
	table := iv.table
	list := tview.NewList().ShowSecondaryText(false)
	list.SetBorder(true).SetTitle(fmt.Sprintf(" actions — %s ", iv.editSvc))
	ov := u.overlayFor(pageInspectActions, table, footerKeys("j/k", "move", "Enter", "select", "Esc", "cancel"))
	closeActions := ov.Close
	actions := iv.serviceActions()
	for _, a := range actions {
		run := a.run
		// The key in front: the menu is where an operator learns the letter.
		list.AddItem(fmt.Sprintf("[yellow]%s[white]  %s", keyLabel(a.key), a.label), "", 0, func() { closeActions(); run() })
	}
	list.AddItem("cancel", "", 0, closeActions)
	list.SetInputCapture(func(ev *tcell.EventKey) *tcell.EventKey {
		if ev.Key() == tcell.KeyEscape {
			closeActions()
			return nil
		}
		ev = vimListKeys(ev)
		if ev.Key() == tcell.KeyRune {
			// The letters shown in front of each entry. Not tview's own item
			// shortcuts: those would print the letter a second time.
			for _, a := range actions {
				if a.key == ev.Rune() {
					closeActions()
					a.run()
					return nil
				}
			}
		}
		return ev
	})
	ov.show(centered(list, 54, 17), list)
}

// handleKey is the table's input capture — the input half of the overlay.
func (iv *inspectView) handleKey(ev *tcell.EventKey) *tcell.EventKey {
	switch ev.Key() {
	case tcell.KeyEscape:
		iv.close()
		return nil
	case tcell.KeyEnter:
		iv.enter()
		return nil
	case tcell.KeyRune:
		return iv.runeKey(ev)
	}
	return ev
}

// runeKey handles a typed key: the overlay's own keys first, then — on a
// service inspect — the editor keys.
func (iv *inspectView) runeKey(ev *tcell.EventKey) *tcell.EventKey {
	u := iv.u
	switch r := ev.Rune(); {
	case r == u.km.Quit || r == 'i':
		iv.close()
	case r == '?':
		u.showHelp() // overlays don't route through tabKeys, so wire "?" directly
	case r == 'a' && iv.editSvc != "":
		iv.showActions()
	case r == u.km.Copy:
		iv.copyLine()
	case r == 't':
		iv.setMode(iv.mode.next())
	case r >= '1' && r <= '3':
		// The digits the strip shows, selecting a view directly — the same
		// bargain the main window's tabs offer. No other key in this overlay
		// takes a digit.
		iv.setMode(inspModes[r-'1'])
	case r == 'j':
		return tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone)
	case r == 'k':
		return tcell.NewEventKey(tcell.KeyUp, 0, tcell.ModNone)
	default:
		if !iv.runAction(r) {
			return ev
		}
	}
	return nil
}

// setMode switches the view and redraws.
func (iv *inspectView) setMode(m inspMode) {
	iv.mode = m
	iv.populate()
}

// enter toggles a collapsible network row, triggers an upgrade row, and
// otherwise copies the line.
func (iv *inspectView) enter() {
	r, _ := iv.table.GetSelection()
	if net, ok := iv.rowNet[r]; ok {
		iv.expanded[net] = !iv.expanded[net]
		iv.populate()
	} else if _, ok := iv.rowUpgrade[r]; ok && iv.editSvc != "" && iv.upInfo != nil {
		iv.openVersionPicker()
	} else {
		iv.copyLine()
	}
}

// runAction runs the service action bound to r, if this is a service
// inspect, r is one of the inspectDirectKeys, and an action has it. The
// direct keys are looked up in the actions menu's own list, so a key and its
// menu entry cannot drift apart.
func (iv *inspectView) runAction(r rune) bool {
	if iv.editSvc == "" || !inspectDirectKeys[r] {
		return false
	}
	for _, a := range iv.serviceActions() {
		if a.key == r {
			a.run()
			return true
		}
	}
	return false
}

// open wires the widget to its input/footer and kicks off the initial fetch.
func (iv *inspectView) open() {
	u := iv.u
	pages := u.pages
	table := iv.table
	table.SetSelectionChangedFunc(func(int, int) { iv.setFooter("") })
	table.SetInputCapture(iv.handleKey)
	iv.ov = u.overlayFor(pageInspect, u.ctree, iv.keysText())
	u.onUsage, u.onUsageOwner = func() {
		if iv.mode == inspModeStats {
			iv.populate()
		}
	}, iv
	iv.ov.onClose = iv.releaseUsage
	iv.setHelp = iv.ov.setHelp
	iv.populate() // shows "loading…"
	iv.ov.show(centered(iv.frame, 110, 40), table)
	async(u, iv.op, iv.fetchCtx, func(d inspData, err error) {
		if !pages.HasPage(pageInspect) {
			return
		}
		if err != nil {
			table.Clear()
			table.SetCell(0, 0, errorCell(err))
			iv.setFooter("")
			return
		}
		iv.lines, iv.rawJSON, iv.loaded = d.lines, d.raw, true
		iv.populate()
	})
}

// inspData is one fetch's answer: the structured lines and the raw JSON.
type inspData struct {
	lines []swarmops.InspectLine
	raw   string
}

// fetchCtx adapts fetch to async's work shape. fetch closes over the context
// of the cluster the inspect was opened on, which is the cluster async would
// hand it too.
func (iv *inspectView) fetchCtx(context.Context) (inspData, error) {
	lines, raw, err := iv.fetch()
	return inspData{lines, raw}, err
}

// inspectCurrent shows service inspect on a service node, task inspect on a
// container leaf (both from the manager).
func (u *ui) inspectCurrent() {
	dcli, ctx, ctree := u.dcli, u.ctx, u.ctree
	n := ctree.GetCurrentNode()
	if n == nil {
		return
	}
	if c, ok := n.GetReference().(resolve.Candidate); ok {
		u.showInspect(fmt.Sprintf("task %s (%s)", dockerfmt.ShortID(c.ContainerID), dockerfmt.OrDash(c.Service)), "ui.inspect.task", "",
			statsSubject{containerID: c.ContainerID},
			func() ([]swarmops.InspectLine, string, error) { return swarmops.TaskInspectViews(ctx, dcli, c.TaskID) })
		return
	}
	if ref, ok := n.GetReference().(svcRef); ok {
		u.showInspect(fmt.Sprintf("service %s", ref.name), "ui.inspect.service", ref.name,
			statsSubject{service: ref.name},
			func() ([]swarmops.InspectLine, string, error) {
				return swarmops.ServiceInspectViews(ctx, dcli, ref.name, u.regCache)
			})
	}
}

// statsRow is one rendered line of the STATS view. It is deliberately not an
// swarmops.InspectLine: that type carries the tabular view's collapse/upgrade machinery,
// none of which applies here.
type statsRow struct {
	text  string
	color tcell.Color
	bold  bool
}

// statsLines renders the live resource usage of the inspected object as a
// TABLE rather than a block per container.
//
// The readings come from the same background fetch that badges the tree
// (ui.loadUsage), so opening this view costs nothing extra and the numbers
// refresh on their own while it is open.
//
// A table because a bare percentage is not readable on its own: "94%" says
// nothing about the scale it is measured against, and stacked blocks make two
// replicas hard to compare. Every cell here carries its own units — "1.80 /
// 2.00 cores" needs no legend — and the percentage sits next to the figure it
// is a percentage of.
func (iv *inspectView) statsLines() []statsRow {
	u := iv.u
	var rows []statsRow
	head := func(s string) { rows = append(rows, statsRow{text: s, color: tcell.ColorAqua, bold: true}) }
	dim := func(s string) { rows = append(rows, statsRow{text: s, color: tcell.ColorGray}) }
	blank := func() { rows = append(rows, statsRow{}) }

	cands := iv.subject.containers(u.treeTab().st().cands)
	head("RESOURCE USAGE")
	if len(cands) == 0 {
		dim("  (no running container to measure)")
		return rows
	}
	dim("  measured on each node, refreshed with the tree")
	blank()

	cells, measured := statsTableCells(cands, u.usage)
	widths := columnWidths(cells)
	for i, row := range cells {
		text := "  " + padRow(row, widths)
		switch {
		case i == 0:
			rows = append(rows, statsRow{text: text, color: tcell.ColorAqua, bold: true})
		default:
			rows = append(rows, statsRow{text: text, color: tcell.ColorWhite})
		}
	}

	if hist := historyRows(cands, u.usageHist); len(hist) > 0 {
		blank()
		head("LAST MINUTES")
		for _, h := range hist {
			rows = append(rows, statsRow{text: h, color: tcell.ColorWhite})
		}
		dim("  share of each container's limit (or its node), oldest left; a blank is no reading, not zero")
	}

	blank()
	// Without this the "of what" is invisible, which is the whole reason the
	// numbers get shown as "used / allowed" in the first place.
	dim("  limits are the container's own where it has one, otherwise the node's capacity")
	if measured < len(cands) {
		dim(fmt.Sprintf("  %d of %d containers reported no reading — an unreachable node,",
			len(cands)-measured, len(cands)))
		dim("  an agent older than this release, or a container started since the last sample")
	}

	if measured > 1 && iv.subject.service != "" {
		if agg, ok := serviceUsage(u.usage, u.treeTab().st().cands, iv.subject.service); ok {
			blank()
			head("ACROSS " + fmt.Sprint(measured) + " CONTAINERS")
			// The worst replica, not the average: an average hides the one that is
			// about to be OOM-killed, which is the container you opened this for.
			rows = append(rows, statsRow{
				text:  fmt.Sprintf("  %-10s %s of its limit (worst replica)", "cpu", clusterread.FormatRatio(agg.CPURatio)),
				color: tcell.ColorWhite,
			})
			rows = append(rows, statsRow{
				text: fmt.Sprintf("  %-10s %s of its limit (worst replica) · %s in total",
					"memory", clusterread.FormatRatio(agg.MemRatio), dockerfmt.Bytes(agg.MemBytes)),
				color: tcell.ColorWhite,
			})
		}
	}
	return rows
}

// statsTableCells builds the header row plus one row per container. Kept pure
// so the column contents can be tested without a screen.
func statsTableCells(cands []resolve.Candidate, usage map[string]containerUsage) (cells [][]string, measured int) {
	cells = [][]string{{"CONTAINER", "NODE", "HEALTH", "CPU", "MEMORY"}}
	for _, c := range cands {
		name := dockerfmt.ShortID(c.ContainerID)
		if c.Slot > 0 {
			name = fmt.Sprintf("%s.%d", dockerfmt.OrDash(c.Service), c.Slot)
		}
		u, ok := usage[c.ContainerID]
		if !ok {
			cells = append(cells, []string{name, dockerfmt.OrDash(c.NodeName), "-", "no reading", "no reading"})
			continue
		}
		measured++
		cells = append(cells, []string{
			name, dockerfmt.OrDash(c.NodeName), healthCell(u.Health),
			clusterread.FormatCPUUsage(u), clusterread.FormatMemUsage(u),
		})
	}
	return cells, measured
}

// healthCell words the verdict for the table. "no healthcheck" is not the same
// as healthy and must not render as a blank, which would read as a pass.
func healthCell(health string) string {
	switch health {
	case clusterread.HealthUnhealthy:
		return "unhealthy"
	case clusterread.HealthStarting:
		return "starting"
	case clusterread.HealthHealthy:
		return "healthy"
	default:
		return "none"
	}
}

// columnWidths measures each column across every row, so the table lines up.
func columnWidths(cells [][]string) []int {
	var w []int
	for _, row := range cells {
		for i, cell := range row {
			for len(w) <= i {
				w = append(w, 0)
			}
			if n := len(cell); n > w[i] {
				w[i] = n
			}
		}
	}
	return w
}

// padRow pads a row to the measured widths. The last column is not padded, so a
// selected row's highlight does not run past the text.
func padRow(row []string, widths []int) string {
	var b strings.Builder
	for i, cell := range row {
		if i > 0 {
			b.WriteString("  ")
		}
		if i == len(row)-1 {
			b.WriteString(cell)
			break
		}
		fmt.Fprintf(&b, "%-*s", widths[i], cell)
	}
	return strings.TrimRight(b.String(), " ")
}

// containers picks the candidates this subject covers: every replica of a
// service, or the single container of a task inspect.
func (s statsSubject) containers(all []resolve.Candidate) []resolve.Candidate {
	var out []resolve.Candidate
	for _, c := range all {
		switch {
		case s.containerID != "" && c.ContainerID == s.containerID:
			out = append(out, c)
		case s.containerID == "" && s.service != "" && c.Service == s.service:
			out = append(out, c)
		}
	}
	return out
}

// historyWidth is how many samples a sparkline shows: at the 10 s poll about
// five minutes, at the slow 30 s poll the whole window.
const historyWidth = 30

// historyRows renders one line per container that has history: its name, then
// a cpu and a memory sparkline over the same span.
func historyRows(cands []resolve.Candidate, hist map[string]*usageRing) []string {
	var out []string
	width := 0
	for _, c := range cands {
		width = max(width, len(candidateLabel(c)))
	}
	for _, c := range cands {
		r := hist[c.ContainerID]
		if r == nil || len(r.samples) < 2 {
			continue
		}
		mins := max(1, int(spanOf(r.samples, historyWidth).Round(time.Minute).Minutes()))
		out = append(out, fmt.Sprintf("  %-*s  cpu %-*s  mem %-*s  %s",
			width, candidateLabel(c),
			historyWidth, sparkline(r.samples, historyWidth, func(s usageSample) float64 { return s.cpu }),
			historyWidth, sparkline(r.samples, historyWidth, func(s usageSample) float64 { return s.mem }),
			fmt.Sprintf("last %d min", mins)))
	}
	return out
}

func candidateLabel(c resolve.Candidate) string {
	if c.Slot > 0 {
		return fmt.Sprintf("%s.%d", dockerfmt.OrDash(c.Service), c.Slot)
	}
	return dockerfmt.ShortID(c.ContainerID)
}
