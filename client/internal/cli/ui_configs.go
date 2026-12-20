// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"fmt"
	"strings"

	"swarmshell/client/internal/swarmops"
	"swarmshell/internal/dockerfmt"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"
)

// configsTab is the Configs tab: the Secrets tab's twin for the other object
// swarm distributes to containers — with the difference that a config's
// content is readable, so the detail overlay can show what a service actually
// receives.
type configsTab struct {
	*listTab[swarmops.Config]
}

func newConfigsTab(u *ui) *configsTab {
	t := &configsTab{newListTab(u, cfHeaders, func(c swarmops.Config) string { return c.Name })}
	t.row = t.renderRow
	// n creates one, as on the Secrets tab (review T-14).
	t.empty = func() string { return emptyText("configs", keyHint(u.km.CfgNew, "to create one")) }
	t.table.SetSelectedFunc(func(int, int) {
		if c, ok := t.selected(); ok {
			t.showDetail(c)
		}
	})
	t.table.SetInputCapture(t.keys)
	return t
}

// cfgTab is the session's Configs tab.
func (u *ui) cfgTab() *configsTab { return u.tab("configs").(*configsTab) }

func (t *configsTab) enter() { t.reload() }

// refresh reloads the configs. Before the tab registry the refresh key's
// switch had no configs case, and on this tab it repainted the forwards table.
func (t *configsTab) refresh() { t.reload() }

// reload fetches the config list.
func (t *configsTab) reload() {
	dcli := t.u.dcli
	t.load("ui.loadConfigs", func(ctx context.Context) ([]swarmops.Config, error) { return swarmops.ListConfigs(ctx, dcli) })
}

func (t *configsTab) footer() string {
	return fmt.Sprintf("[yellow]j/k[white] up/down  [yellow]Enter/i[white] details (with content)  [yellow]%s[white] new", keyLabel(t.u.km.CfgNew))
}

func (t *configsTab) helpSection(h *helpWriter) {
	h.sec("Configs")
	h.line("Enter / i", "details, including the config's content")
	h.line(keyLabel(t.u.km.CfgNew), "new config: name, labels and the content in a vim editor (:r reads a file)")
}

// showCreate opens the create-config dialog: the Secrets tab's dialog, for a
// config. Configs are immutable like secrets, so there is no edit — a new
// content is a new config.
func (t *configsTab) showCreate() {
	u := t.u
	dcli, ctx, gen := u.dcli, u.ctx, u.generation()
	u.openPayloadEditor(configKind, t.table,
		func(name string, data []byte, labels map[string]string) error {
			return swarmops.CreateConfig(ctx, dcli, name, data, labels)
		},
		// The dialog belongs to the cluster it was opened on (see async).
		func(fn func()) { u.onCluster(gen, fn) },
		func(name string) {
			t.reload()
			u.flash(" [green]created[white] config " + name)
		})
}

// yank copies the config list. Before the registry the Configs tab fell into
// yankCurrent's default branch and copied the VOLUME list.
func (t *configsTab) yank(b *strings.Builder) {
	fmt.Fprintln(b, "CONFIG\tUSED BY\tSIZE\tAGE\tUPDATED\tLABELS")
	for _, c := range t.rows() {
		fmt.Fprintf(b, "%s\t%d\t%s\t%s\t%s\t%d\n", c.Name, len(c.Services), dockerfmt.Bytes(int64(c.Size)),
			volumeAge(c.Created), volumeAge(c.Updated), len(c.Labels))
	}
}

func (t *configsTab) renderRow(r int, c swarmops.Config) {
	used := tview.NewTableCell("-").SetTextColor(tcell.ColorGray).SetExpansion(1)
	if n := len(c.Services); n > 0 {
		used = tview.NewTableCell(fmt.Sprintf("%d", n)).SetTextColor(tcell.ColorGreen).SetExpansion(1)
	}
	labels := tview.NewTableCell("-").SetTextColor(tcell.ColorGray).SetExpansion(1)
	if n := len(c.Labels); n > 0 {
		labels = tview.NewTableCell(fmt.Sprintf("%d", n)).SetExpansion(1)
	}
	t.table.SetCell(r, 0, tview.NewTableCell(c.Name).SetExpansion(1))
	t.table.SetCell(r, 1, used)
	t.table.SetCell(r, 2, tview.NewTableCell(dockerfmt.Bytes(int64(c.Size))).SetExpansion(1))
	t.table.SetCell(r, 3, tview.NewTableCell(volumeAge(c.Created)).SetExpansion(1))
	t.table.SetCell(r, 4, tview.NewTableCell(volumeAge(c.Updated)).SetExpansion(1))
	t.table.SetCell(r, 5, labels)
}

// showDetail shows a config's metadata, the services that mount it, and —
// unlike a secret — its actual content. That is the point of this tab: the API
// returns a config's payload, so the operator can see what a service really
// receives without dropping to `docker config inspect`. The content is fetched
// on demand, since a config can be a whole nginx.conf.
func (t *configsTab) showDetail(c swarmops.Config) {
	u := t.u
	pages, dcli := u.pages, u.dcli
	tv := tview.NewTextView().SetDynamicColors(true).SetScrollable(true).SetWrap(false)
	tv.SetBorder(true).SetTitle(fmt.Sprintf(" config %s ", c.Name))

	var b strings.Builder
	kv := func(k, v string) { fmt.Fprintf(&b, "  [gray]%-10s[-] %s\n", k, tview.Escape(v)) }
	kv("name", c.Name)
	kv("id", c.ID)
	kv("size", dockerfmt.Bytes(int64(c.Size)))
	kv("created", volumeAge(c.Created))
	kv("updated", volumeAge(c.Updated))

	b.WriteString("\n  [gray]used by[-]\n")
	if len(c.Services) == 0 {
		b.WriteString("    [gray](no service mounts this config)[-]\n")
	} else {
		for _, s := range c.Services {
			fmt.Fprintf(&b, "    %s\n", tview.Escape(s))
		}
	}
	if lbls := swarmops.KVPairs(c.Labels); len(lbls) > 0 {
		b.WriteString("\n  [gray]labels[-]\n")
		for _, l := range lbls {
			fmt.Fprintf(&b, "    %s\n", tview.Escape(l))
		}
	}
	b.WriteString("\n  [gray]content[-]\n    [gray]" + loadingText + "[-]\n")
	head := b.String()
	tv.SetText(head)

	prev := u.app.GetFocus()
	ov := u.overlayFor(pageConfigDetail, prev, footerKeys("j/k", "scroll", "g/G", "top/bottom", "Esc", "back"))
	closeIt := ov.Close
	tv.SetInputCapture(func(ev *tcell.EventKey) *tcell.EventKey {
		switch {
		case ev.Key() == tcell.KeyEscape || (ev.Key() == tcell.KeyRune && ev.Rune() == u.km.Quit):
			closeIt()
			return nil
		case ev.Key() == tcell.KeyRune && ev.Rune() == 'j':
			return tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone)
		case ev.Key() == tcell.KeyRune && ev.Rune() == 'k':
			return tcell.NewEventKey(tcell.KeyUp, 0, tcell.ModNone)
		}
		return ev
	})
	ov.show(centered(tv, 96, 28), tv)

	async(u, "ui.configs.content", func(ctx context.Context) ([]byte, error) {
		return swarmops.ConfigContent(ctx, dcli, c.ID)
	}, func(data []byte, err error) {
		if !pages.HasPage(pageConfigDetail) {
			return
		}
		body := head[:strings.LastIndex(head, "    [gray]"+loadingText+"[-]\n")]
		switch {
		case err != nil:
			tv.SetText(body + "    [red]could not read: " + tview.Escape(err.Error()) + "[-]\n")
		case len(data) == 0:
			tv.SetText(body + "    [gray](empty)[-]\n")
		default:
			tv.SetText(body + indentConfigContent(data))
		}
		tv.ScrollToBeginning()
	})
}

// Caps on what the detail view renders. Both are needed: bounding only the
// bytes still lets a file of very short lines become tens of thousands of
// rendered rows (each gains indentation), which is what actually makes a
// TextView crawl. This is a preview — the whole config is one
// `docker config inspect` away.
const (
	configContentLimit    = 64 << 10
	configContentMaxLines = 500
)

// indentConfigContent renders a config payload for the detail view: indented,
// escaped so its own braces cannot be read as colour tags, and truncated with a
// note rather than silently cut. Binary content is reported, not dumped.
func indentConfigContent(data []byte) string {
	if !isProbablyText(data) {
		return fmt.Sprintf("    [gray](binary content, %s — not shown)[-]\n", dockerfmt.Bytes(int64(len(data))))
	}
	truncated := ""
	if len(data) > configContentLimit {
		data = data[:configContentLimit]
		truncated = "… truncated at " + dockerfmt.Bytes(configContentLimit)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) > configContentMaxLines {
		lines = lines[:configContentMaxLines]
		truncated = fmt.Sprintf("… truncated at %d lines", configContentMaxLines)
	}
	var b strings.Builder
	for _, line := range lines {
		b.WriteString("    " + tview.Escape(line) + "\n")
	}
	if truncated != "" {
		fmt.Fprintf(&b, "    [gray]%s[-]\n", truncated)
	}
	return b.String()
}

// isProbablyText reports whether a payload looks like text: no NUL bytes in the
// portion we would render. A config is normally a config file, but it can hold
// anything.
func isProbablyText(data []byte) bool {
	n := len(data)
	if n > 8<<10 {
		n = 8 << 10 // sampling the head is enough to spot binary
	}
	for _, b := range data[:n] {
		if b == 0 {
			return false
		}
	}
	return true
}

// keys is the key handler of the Configs table.
func (t *configsTab) keys(ev *tcell.EventKey) *tcell.EventKey {
	if ev.Key() == tcell.KeyRune && ev.Rune() == 'i' {
		if c, ok := t.selected(); ok {
			t.showDetail(c)
		}
		return nil
	}
	if ev.Key() == tcell.KeyRune && ev.Rune() == t.u.km.CfgNew {
		t.showCreate()
		return nil
	}
	return t.u.tabKeys(ev)
}
