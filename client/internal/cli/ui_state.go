// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"
	"github.com/spf13/cobra"

	"swarmshell/client/internal/dockerctx"
	"swarmshell/client/internal/portfwd"
)

// uiTabList drives the tab bar, the digit keys and Tab cycling: one list entry
// per tab, in display order. The 1-based shortcut digit is derived from
// position, not baked into the label. What a tab DOES is its tabView in the
// registry (newTabViews, ui_tabs.go).
// uiTab is one tab: the internal key, the full label, and a short label the tab
// bar falls back to when the terminal is too narrow for the full set. The short
// forms are written out rather than derived, because initials collide
// (Secrets/Stacks, Networks/Nodes).
type uiTab struct{ key, label, short string }

var uiTabList = []uiTab{
	// The label names what the tree shows (stacks → services → containers); the
	// key stays "containers" because it addresses the tab internally — keymap
	// scopes, the search mode and the content page all key off it.
	{"containers", "Stacks/Services", "Stacks"},
	{"volumes", "Volumes", "Vol"},
	{"forwards", "Forwards", "Fwd"},
	{"networks", "Networks", "Net"},
	{"secrets", "Secrets", "Sec"},
	// Contexts is deliberately NOT a tab. Switching cluster is something you do
	// from wherever you are, not a place you travel to — and since the switch
	// stopped rebuilding the session (F14) it became frequent enough that making
	// it a destination read as a detour. It lives in the sidebar instead.
	{"nodes", "Nodes", "Node"},
	{"configs", "Configs", "Cfg"},
}

// Column headers for the per-tab tables — constant data shared by each tab's
// render/load methods, so they live at package scope rather than as run() locals.
var (
	// SIZE and NODES come before DRIVER and AGE: SIZE is why the tab is
	// opened, and at 80 columns the right end of the row is what falls off.
	vHeaders  = []string{"VOLUME", "SIZE", "NODES", "USED BY", "DRIVER", "AGE"}
	fHeaders  = []string{"LOCAL", "REMOTE", "CONTAINER", "SERVICE", "NODE", "CLUSTER", "AGE", "STATE"}
	nHeaders  = []string{"NETWORK", "DRIVER", "SCOPE", "TYPE", "SUBNET", "ENC", "SERVICES", "CONTAINERS", "AGE"}
	sHeaders  = []string{"SECRET", "USED BY", "AGE", "UPDATED", "LABELS"}
	cfHeaders = []string{"CONFIG", "USED BY", "SIZE", "AGE", "UPDATED", "LABELS"}
	// The context sidebar is narrow and its rows are self-explanatory, so it
	// carries no header at all; the endpoint each name resolves to is one
	// keystroke away in the detail overlay.
	// CPU% and MEM% are what the node's containers use, measured by its agent
	// (the same pass that badges the tree), as a share of the node's capacity.
	noHeaders = []string{"NODE", "ROLE", "AVAIL", "STATE", "CPU%", "MEM%", "TASKS", "VOLS", "ENGINE", "LABELS"}
)

// Volume sort fields and the header column each annotates with ▲/▼.
const (
	volSortName = iota
	volSortNodes
	volSortUsed
	volSortAge
	volSortSize
)

// volSortCol maps a sort field to the header column it annotates with ▲/▼.
var volSortCol = map[int]int{volSortName: 0, volSortSize: 1, volSortNodes: 2, volSortUsed: 3, volSortAge: 5}

// The widest the VOLUME and NODES cells get, so the size stays on screen at
// 80 columns; a longer name or node list ends in "…" (the full one is in the
// Enter / used-by overlays and in y).
const (
	volNameMaxWidth  = 28
	volNodesMaxWidth = 18
)

// ui holds one UI session's ambient state: the run-wide infrastructure, the
// shared widgets and the visited clusters. runUI builds it and hands off to
// (*ui).run; the tabs (one type each, holding a *ui) and the overlays reach it
// through these fields, and the infrastructure is methods on *ui.
type ui struct {
	// The visible cluster. Embedded by pointer so `u.dcli`, `u.ctx`
	// and friends keep resolving; switching cluster assigns this one field.
	*clusterState

	// clusters is every cluster this session has visited, by docker context
	// name. A switch away keeps the entry — that is what makes the switch back
	// instant and land where the operator was.
	clusters map[string]*clusterState

	// gen rises on every switch; background loads capture it and drop their
	// result if it has moved. See (*ui).onCluster.
	gen atomic.Uint64

	// muts is every write still running, whatever cluster it runs on: the
	// session's, not a cluster's, because a switch does not stop a write and
	// quitting must be able to say that some are still going. See mutate.
	muts mutations

	// eventsLive says whether the manager's topology event stream is currently
	// subscribed. It picks the poll rate, so it lives on the session rather than
	// on a cluster: the ticker is one, and it always follows the visible one.
	eventsLive atomic.Bool

	// run-wide infrastructure (created in runUI, before the event loop)
	app      *tview.Application
	pages    *tview.Pages // overlays: menus, terminal, logs, dialogs
	content  *tview.Pages // the per-tab pages
	km       keybinds
	f        *uiFlags
	g        *globalFlags
	cmd      *cobra.Command // kept: a later cluster's config is resolved from the same flags
	service  string
	selStyle tcell.Style

	// runCtx outlives a cluster switch and ends only when the UI does. Port
	// forwards take it, so switching cluster no longer kills them.
	runCtx    context.Context
	cancelRun context.CancelFunc

	// forwards is shared across clusters on purpose: a forward is a local
	// listener the operator started and expects to keep, and tearing it down
	// because they looked at another cluster is the behaviour this feature
	// exists to remove. Each entry records which cluster it belongs to.
	forwards *portfwd.Registry

	// shared widgets (built in run(), once the tree/tables exist)
	//
	// ctree is the Stacks/Services tab's tree (treeTab builds and owns it).
	// It is kept here because it is the session's home widget: the dialogs
	// opened from it, in a dozen files, hand the keyboard back to it.
	ctree        *tview.TreeView
	cxtable      *tview.Table
	tabBar       *tabStrip
	help, status *tview.TextView
	footer, root *tview.Flex
	// statusRow holds the status line (left) and statusRight: the context-list
	// hint while that list is hidden, and the client version at the far right.
	statusRow   *tview.Flex
	statusRight *tview.TextView
	search      *tview.InputField

	// The context sidebar: `body` is the horizontal split holding the tab
	// content and `sidebar` (the framed context list) side by side.
	body, sidebar *tview.Flex
	// sidebarReturn is the footer text to put back when the sidebar gives the
	// keyboard up again; sidebarHasFocus mirrors where the keyboard is (see
	// sidebarFocused — the draw path cannot ask the application).
	sidebarReturn   string
	sidebarHasFocus bool
	// sidebarHidden is true while the terminal is too narrow to show the
	// context list unasked; the footer then says which key brings it up.
	sidebarHidden bool
	// screenWidth is the terminal width the root last drew at (0 before the
	// first frame), and statusRightWidth the columns the right end of the
	// status line takes: the status line fits its parts into what is left.
	screenWidth      int
	statusRightWidth int
	// newerRelease is a swarmshell release newer than this client, once the
	// background check (updatenotice.go) found one; "" until then or never.
	newerRelease string

	// tabs is the tab registry, by uiTabList key (see newTabViews). A tab
	// with a type of its own keeps its widget, its preferences and its
	// per-cluster state there, not on *ui.
	tabs map[string]tabView

	// shared tab state
	active       string       // the selected tab
	activeCtx    string       // active docker-context name
	curHelp      string       // current tab's footer help
	footerBase   string       // what the footer's owner wants shown; a flash returns to THIS
	savedHelp    string       // footer help saved while search is open
	searchMode   string       // the tab the "/" bar filters (a tabSearcher)
	mouseEnabled bool         // mirrors app.EnableMouse; toggled by the toggle_mouse key
	screen       tcell.Screen // owned screen, for OSC52 clipboard on yank

	// overlays names every overlay currently open — by its page name, which is
	// also how the overlay type addresses it — so the background refreshers can
	// pause while one is up.
	//
	// A SET, not a counter, and that is the whole point. Two notices racing from
	// two background goroutines both call info(): the second AddPage REPLACES
	// the first page, so only one modal is ever dismissed and only one release
	// ever runs. A counter would be incremented twice and decremented once, and
	// would never reach zero again — the tree would stop refreshing for the rest
	// of the session, silently. Keyed by page name, the second open is simply
	// the same entry.
	overlayMu sync.Mutex
	overlays  map[string]bool

	// shown is every overlay on screen, oldest first, so a cluster switch can
	// close the ones that belong to the cluster being left (see
	// closeClusterOverlays). UI goroutine only — unlike overlays above, nothing
	// off the loop reads it.
	shown []*overlay

	// onUsage, when set, is told after every usage pass, on the main loop.
	// The inspect view sets it while open so its STATS view follows the
	// readings instead of freezing on the ones it opened with.
	onUsage func()
	// onUsageOwner is who set onUsage, so a close only clears its own hook and
	// not one a newer owner installed since.
	onUsageOwner any

	// switching guards the window between asking for a cluster and having it:
	// the connect runs off the UI goroutine, and a second switch started in the
	// meantime would race the first into the swap.
	switching bool

	// The docker context list is the same whichever cluster is visible, so it
	// stays here rather than being fetched again per cluster.
	ctxs []dockerctx.Context

	// toggleable client-log overlay
	logViewStop    chan struct{}
	logViewPrev    tview.Primitive
	logViewOverlay *overlay
}
