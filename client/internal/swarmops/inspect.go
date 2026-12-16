// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package swarmops

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"time"

	"swarmshell/client/internal/swarmapi"
	"swarmshell/internal/dockerfmt"

	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"
)

// The inspect overlay shows a tabular, operator-first view by default (networks,
// labels, volumes, secrets on top; the rest ordered by relevance) plus a raw
// JSON view. The tabular view is emitted as structured lines so the overlay can
// colour them, make data lines individually selectable, and copy one. Both views
// come from one manager inspect call.

// InspectKind classifies a formatted inspect line for display and selectability.
type InspectKind int

const (
	InspectTitle   InspectKind = iota // the header line (service/task identity)
	InspectHeader                     // a section header
	InspectField                      // a data line — selectable/copyable
	InspectDim                        // a placeholder ("-") — not selectable
	InspectBlank                      // spacer
	InspectNet                        // a collapsible network row: "+ name (N dns names)"
	InspectUpgrade                    // an actionable "newer version available" row
	InspectUpdate                     // a rolling-update-in-progress status line
	InspectImage                      // the image ref; carries the version-picker data
)

// InspectTaskRow is one container row in a network's drill-down: the column-aligned
// text, and the value copying that row should yield (the bare address — what an
// operator actually wants to paste).
type InspectTaskRow struct{ Text, Copy string }

// InspectLine is one line of the tabular inspect view. For InspectNet rows, Net is the
// network name (collapse key), Count the number of DNS names, and Children the
// Lines revealed when expanded (DNS names, then any extra like addresses).
type InspectLine struct {
	Text      string
	Kind      InspectKind
	Net       string
	Count     int
	Children  []string
	Encrypted bool   // InspectNet: network has overlay data-plane encryption on
	Upgrade   string // InspectUpgrade: the image ref to update the service to (default target)

	// InspectNet: the address that identifies this attachment — a service's virtual
	// IP or a task's own address — with the label to show it under ("vip" /
	// "addr"). Shown in the collapsed row, because "what is its IP on this
	// network" is the question the section is most often opened for.
	Addr      string
	AddrLabel string

	// InspectNet: the service's running containers on this network, revealed by a
	// second expand level below the DNS names. Empty for a task inspect (a task
	// is one container — its own address is in Addr).
	Tasks []InspectTaskRow

	// InspectNet: replaces the "(N dns names)" suffix where that count says nothing
	// — the ingress network carries no service DNS names, so it reads
	// "(routing mesh)" instead of "(0 dns names)".
	Note string

	// InspectUpgrade picker data (version-pinned services): the repo, the running
	// tag, the newer same-family tags (suggestions) and every known repo tag (to
	// validate a typed-in override). Empty for a :latest digest update.
	UpRepo    string
	UpCurrent string
	UpNewer   []string
	UpAll     []string

	// InspectUpdate: the raw swarm update state ("updating", "paused", …), so the
	// view can tint the line by severity.
	UpdateState string
}

type inspBuilder struct{ lines []InspectLine }

func (b *inspBuilder) push(k InspectKind, s string) {
	b.lines = append(b.lines, InspectLine{Text: s, Kind: k})
}
func (b *inspBuilder) title(s string)   { b.push(InspectTitle, s) }
func (b *inspBuilder) section(s string) { b.push(InspectBlank, ""); b.push(InspectHeader, s) }

// net adds a collapsible network row from a resolved attachment: the header
// carries the DNS-name count, the lock icon and the address; the first expand
// level shows the DNS names, the second the container addresses.
func (b *inspBuilder) net(n netDNS) {
	b.lines = append(b.lines, InspectLine{
		Kind:      InspectNet,
		Text:      n.Name,
		Net:       n.Name,
		Count:     len(n.DNS),
		Children:  append(append([]string{}, n.DNS...), n.Extra...),
		Encrypted: n.Encrypted,
		Addr:      n.Addr,
		AddrLabel: n.AddrLabel,
		Tasks:     n.Tasks,
		Note:      n.Note,
	})
}

// upgrade adds an actionable row offering to update the service's image. It
// carries st's picker data (repo, running tag, newer tags, all tags) so the
// overlay can open the version picker; target is the default (highest) ref.
func (b *inspBuilder) upgrade(text, target string, st ImageStatus) {
	b.lines = append(b.lines, InspectLine{
		Kind: InspectUpgrade, Text: text, Upgrade: target,
		UpRepo: st.repo, UpCurrent: st.currentTag, UpNewer: st.newerVersions, UpAll: st.knownTags,
	})
}

// updateStatus adds a rolling-update-in-progress line (tinted by severity in the
// view). detail is an optional message from the manager (e.g. a failure reason).
func (b *inspBuilder) updateStatus(state, detail string) {
	label, _, _ := UpdateStatusLabel(state)
	text := label
	if detail != "" {
		text += " — " + detail
	}
	b.lines = append(b.lines, InspectLine{Kind: InspectUpdate, Text: text, UpdateState: state})
}

// image adds the image reference lines. The first carries the version-picker
// data (repo, running tag, newer tags, every known tag) so "u" can set a version
// whether or not a newer one exists — pinning or rolling back to a specific tag
// is just as valid as taking the newest.
func (b *inspBuilder) image(lines []string, st ImageStatus) {
	if len(lines) == 0 {
		b.list(nil)
		return
	}
	b.lines = append(b.lines, InspectLine{
		Kind: InspectImage, Text: "  " + lines[0],
		UpRepo: st.repo, UpCurrent: st.currentTag, UpNewer: st.newerVersions, UpAll: st.knownTags,
	})
	for _, l := range lines[1:] {
		b.push(InspectField, "  "+l)
	}
}

func (b *inspBuilder) kv(k, v string) {
	if v == "" {
		return
	}
	b.push(InspectField, fmt.Sprintf("  %-14s %s", k, v))
}

func (b *inspBuilder) list(items []string) {
	if len(items) == 0 {
		b.push(InspectDim, "  -")
		return
	}
	for _, it := range items {
		b.push(InspectField, "  "+it)
	}
}

// ServiceInspectViews returns the formatted (tabular) lines and raw-JSON view of
// a service inspect. ref is a service name or ID.
func ServiceInspectViews(ctx context.Context, dcli swarmapi.Client, ref string, reg *RegistryCache) ([]InspectLine, string, error) {
	svcRes, err := dcli.ServiceInspect(ctx, ref, client.ServiceInspectOptions{})
	svc, rawb := svcRes.Service, []byte(svcRes.Raw)
	if err != nil {
		return nil, "", err
	}
	info := networkInfo(ctx, dcli)
	// The service's own tasks carry the container addresses shown under each
	// network, and their node names. Both are best effort: an API error just
	// leaves the drill-down empty rather than failing the whole inspect.
	info.nodeNames = nodeHostnames(ctx, dcli)
	if tasks, err := dcli.TaskList(ctx, client.TaskListOptions{
		Filters: make(client.Filters).Add("service", svc.ID),
	}); err == nil {
		info.tasks = tasks.Items
	}
	var img ImageStatus
	if reg != nil && svc.Spec.TaskTemplate.ContainerSpec != nil {
		img = reg.statusNow(ctx, svc.Spec.TaskTemplate.ContainerSpec.Image, 5*time.Second)
	}
	return formatServiceInspect(svc, info, img), prettyJSON(rawb), nil
}

// TaskInspectViews returns the formatted lines and raw-JSON view of a task
// inspect — the manager's view of a container instance.
func TaskInspectViews(ctx context.Context, dcli swarmapi.Client, taskID string) ([]InspectLine, string, error) {
	taskRes, err := dcli.TaskInspect(ctx, taskID, client.TaskInspectOptions{})
	task, rawb := taskRes.Task, []byte(taskRes.Raw)
	if err != nil {
		return nil, "", err
	}
	// The owning service carries the DNS name and per-network aliases the task
	// inherits; fetch it best-effort so the task's NETWORKS can show them too.
	var owning *swarm.Service
	if task.ServiceID != "" {
		if sRes, e := dcli.ServiceInspect(ctx, task.ServiceID, client.ServiceInspectOptions{}); e == nil {
			s := sRes.Service
			owning = &s
		}
	}
	info := networkInfo(ctx, dcli)
	info.nodeNames = nodeHostnames(ctx, dcli)
	return formatTaskInspect(task, owning, info), prettyJSON(rawb), nil
}

// SpecDiff is serviceDiffLines' answer as one value (for the TUI's async).
type SpecDiff struct {
	Lines   []string
	HasPrev bool
}

func LoadSpecDiff(ctx context.Context, dcli swarmapi.Client, svc string) (SpecDiff, error) {
	lines, hasPrev, err := serviceDiffLines(ctx, dcli, svc)
	return SpecDiff{lines, hasPrev}, err
}

// serviceDiffLines inspects a service and returns a unified diff of its current
// spec against its PreviousSpec (what the last update changed). HasPrev is false
// when the service has never been updated (no PreviousSpec to compare against).
func serviceDiffLines(ctx context.Context, dcli swarmapi.Client, ref string) (lines []string, hasPrev bool, err error) {
	svcRes, err := dcli.ServiceInspect(ctx, ref, client.ServiceInspectOptions{})
	svc := svcRes.Service
	if err != nil {
		return nil, false, err
	}
	l, ok := serviceSpecDiff(svc, networkInfo(ctx, dcli).names)
	return l, ok, nil
}

// serviceSpecDiff compares a service's current spec to its PreviousSpec and
// returns the changed lines ("- " removed, "+ " added), grouped by field (the
// canonical line prefix). Unchanged fields are omitted.
func serviceSpecDiff(svc swarm.Service, netNames map[string]string) (lines []string, hasPrev bool) {
	if svc.PreviousSpec == nil {
		return nil, false
	}
	prev := specLines(*svc.PreviousSpec, netNames)
	cur := specLines(svc.Spec, netNames)
	prevSet := map[string]bool{}
	for _, l := range prev {
		prevSet[l] = true
	}
	curSet := map[string]bool{}
	for _, l := range cur {
		curSet[l] = true
	}
	seen := map[string]bool{}
	var all []string
	for _, l := range append(append([]string{}, prev...), cur...) {
		if !seen[l] {
			seen[l] = true
			all = append(all, l)
		}
	}
	sort.Strings(all) // groups by "field:" prefix, so an edited value's -/+ sit together
	for _, l := range all {
		switch {
		case prevSet[l] && curSet[l]:
			// unchanged — omit
		case curSet[l]:
			lines = append(lines, "+ "+l)
		default:
			lines = append(lines, "- "+l)
		}
	}
	return lines, true
}

// specLines renders the operator-relevant fields of a service spec as canonical,
// comparable "field: value" lines (sorted-friendly prefixes) for diffing.
func specLines(spec swarm.ServiceSpec, netNames map[string]string) []string {
	var out []string
	out = append(out, containerSpecLines(spec.TaskTemplate.ContainerSpec)...)
	if m := modeLine(spec.Mode); m != "" {
		out = append(out, m)
	}
	for k, v := range spec.Labels {
		out = append(out, "label: "+k+"="+v)
	}
	out = append(out, networkSpecLines(spec.TaskTemplate.Networks, netNames)...)
	out = append(out, placementSpecLines(spec.TaskTemplate.Placement)...)
	if spec.EndpointSpec != nil {
		for _, port := range spec.EndpointSpec.Ports {
			out = append(out, "port: "+FormatServicePort(port))
		}
	}
	return append(out, resourceSpecLines(spec.TaskTemplate.Resources)...)
}

// containerSpecLines: image, command, args, env, secrets, mounts.
func containerSpecLines(cs *swarm.ContainerSpec) []string {
	if cs == nil {
		return nil
	}
	out := []string{"image: " + cs.Image}
	if len(cs.Command) > 0 {
		out = append(out, "command: "+strings.Join(cs.Command, " "))
	}
	if len(cs.Args) > 0 {
		out = append(out, "args: "+strings.Join(cs.Args, " "))
	}
	for _, e := range cs.Env {
		out = append(out, "env: "+e)
	}
	for _, s := range cs.Secrets {
		out = append(out, "secret: "+s.SecretName)
	}
	for _, m := range cs.Mounts {
		out = append(out, "mount: "+FormatServiceMount(m))
	}
	return out
}

// modeLine is the "mode: …" line, "" when the mode is not set.
func modeLine(m swarm.ServiceMode) string {
	switch {
	case m.Replicated != nil && m.Replicated.Replicas != nil:
		return fmt.Sprintf("mode: replicated %d", *m.Replicated.Replicas)
	case m.Global != nil:
		return "mode: global"
	case m.ReplicatedJob != nil:
		return fmt.Sprintf("mode: replicated-job %d", jobCompletions(m.ReplicatedJob))
	case m.GlobalJob != nil:
		return "mode: global-job"
	}
	return ""
}

// networkSpecLines: each attached network (by name when known) and its aliases.
func networkSpecLines(nets []swarm.NetworkAttachmentConfig, netNames map[string]string) []string {
	var out []string
	for _, n := range nets {
		name := netNames[n.Target]
		if name == "" {
			name = n.Target
		}
		out = append(out, "network: "+name)
		for _, a := range n.Aliases {
			out = append(out, "alias: "+name+"/"+a)
		}
	}
	return out
}

// placementSpecLines: constraints, then spread preferences.
func placementSpecLines(p *swarm.Placement) []string {
	if p == nil {
		return nil
	}
	var out []string
	for _, c := range p.Constraints {
		out = append(out, "constraint: "+c)
	}
	for _, pr := range p.Preferences {
		if pr.Spread != nil {
			out = append(out, "spread: "+pr.Spread.SpreadDescriptor)
		}
	}
	return out
}

// resourceSpecLines: the non-zero CPU/memory limits, then reservations.
func resourceSpecLines(r *swarm.ResourceRequirements) []string {
	if r == nil {
		return nil
	}
	var out []string
	if l := r.Limits; l != nil {
		out = append(out, cpuMemLines("limit", l.NanoCPUs, l.MemoryBytes)...)
	}
	if rv := r.Reservations; rv != nil {
		out = append(out, cpuMemLines("reservation", rv.NanoCPUs, rv.MemoryBytes)...)
	}
	return out
}

// cpuMemLines is "cpu-<kind>: cores" and "mem-<kind>: bytes", each only when set.
func cpuMemLines(kind string, nanoCPUs, memBytes int64) []string {
	var out []string
	if nanoCPUs > 0 {
		out = append(out, fmt.Sprintf("cpu-%s: %.2f", kind, float64(nanoCPUs)/1e9))
	}
	if memBytes > 0 {
		out = append(out, fmt.Sprintf("mem-%s: %d", kind, memBytes))
	}
	return out
}

// netInfo is the cluster context the NETWORKS section needs beyond the object
// being inspected. Attachments reference a network by either id or name, so the
// maps are keyed by both. tasks are the inspected service's own tasks — the
// source of the per-container addresses; empty for a task inspect.
type netInfo struct {
	names     map[string]string // network id/name → name
	encrypted map[string]bool   // network id/name → overlay data-plane encryption
	ingress   map[string]bool   // network id/name → is the swarm routing mesh
	nodeNames map[string]string // node id → hostname
	tasks     []swarm.Task
}

// networkInfo fills the network half of a netInfo from one NetworkList. Best
// effort; empty maps on error (the inspect still renders, just less readably).
func networkInfo(ctx context.Context, dcli swarmapi.Client) netInfo {
	info := netInfo{names: map[string]string{}, encrypted: map[string]bool{}, ingress: map[string]bool{}}
	netsRes, err := dcli.NetworkList(ctx, client.NetworkListOptions{})
	nets := netsRes.Items
	if err != nil {
		return info
	}
	for _, n := range nets {
		info.ingress[n.ID] = n.Ingress
		info.ingress[n.Name] = n.Ingress
		info.names[n.ID] = n.Name
		info.names[n.Name] = n.Name
		enc := networkEncrypted(n.Options)
		info.encrypted[n.ID] = enc
		info.encrypted[n.Name] = enc
	}
	return info
}

func prettyJSON(raw []byte) string {
	var buf bytes.Buffer
	if json.Indent(&buf, raw, "", "  ") == nil {
		return buf.String()
	}
	return string(raw)
}

// --- tabular formatting -----------------------------------------------------

func formatServiceInspect(svc swarm.Service, info netInfo, img ImageStatus) []InspectLine {
	var b inspBuilder
	cs := svc.Spec.TaskTemplate.ContainerSpec
	b.title("SERVICE  " + svc.Spec.Name)

	b.serviceAlerts(svc, cs, img)

	b.section("NETWORKS")
	nets := serviceNetDNS(svc, info)
	if len(nets) == 0 {
		b.list(nil)
	}
	for _, n := range nets {
		b.net(n)
	}
	b.section("LABELS")
	b.list(KVPairs(svc.Spec.Labels))
	b.section("VOLUMES / MOUNTS")
	b.list(SpecMounts(cs))
	b.section("SECRETS")
	b.list(SpecSecrets(cs))
	if cfgs := SpecConfigs(cs); len(cfgs) > 0 {
		b.section("CONFIGS")
		b.list(cfgs)
	}
	b.section("PORTS")
	b.list(ServicePortLines(svc))
	b.section("IMAGE")
	b.image(imageLines(cs, img), img)
	b.section("MODE")
	b.list([]string{ServiceModeStr(svc)})
	b.serviceSpecSections(svc, cs)
	b.section("META")
	b.kv("id", svc.ID)
	b.kv("created", FormatTime(svc.Meta.CreatedAt))
	b.kv("updated", FormatTime(svc.Meta.UpdatedAt))
	return b.lines
}

// serviceAlerts writes what sits directly under the service title.
//
// The upgrade hint is there so it is the first thing the operator sees and can
// act on ("u") without scrolling down to the IMAGE section. Only shown when a
// newer image is actually available.
func (b *inspBuilder) serviceAlerts(svc swarm.Service, cs *swarm.ContainerSpec, img ImageStatus) {
	if img.newer && img.updateTarget != "" && cs != nil {
		// Prefer the concrete newer version (the :latest image's label, or the
		// newer tag); fall back to a short digest only for a :latest image with no
		// version label.
		label := img.latestVersion
		if label == "" {
			label = shortDigest(img.latestDigest)
		}
		b.upgrade("⚠ a newer version is available: "+label+" — press u to update", img.updateTarget, img)
	}

	// A rolling update in flight is surfaced right under the title too, so it is
	// obvious the service is mid-update without reading task states.
	if us := svc.UpdateStatus; us != nil {
		if _, _, active := UpdateStatusLabel(string(us.State)); active {
			b.updateStatus(string(us.State), strings.TrimSpace(us.Message))
		}
	}
}

// serviceSpecSections writes the service's optional sections — ENV,
// RESOURCES, PLACEMENT, UPDATE POLICY — each only when it has something.
func (b *inspBuilder) serviceSpecSections(svc swarm.Service, cs *swarm.ContainerSpec) {
	if cs != nil && len(cs.Env) > 0 {
		b.section("ENV")
		b.list(cs.Env)
	}
	if lines := ResourceLines(svc.Spec.TaskTemplate.Resources); len(lines) > 0 {
		b.section("RESOURCES")
		b.list(lines)
	}
	if p := svc.Spec.TaskTemplate.Placement; p != nil && len(p.Constraints) > 0 {
		b.section("PLACEMENT")
		b.list(p.Constraints)
	}
	if uc := svc.Spec.UpdateConfig; uc != nil {
		b.section("UPDATE POLICY")
		b.list([]string{
			fmt.Sprintf("parallelism %d", uc.Parallelism),
			fmt.Sprintf("delay %s", uc.Delay),
			fmt.Sprintf("order %s", uc.Order),
			fmt.Sprintf("on-failure %s", uc.FailureAction),
		})
	}
}

func formatTaskInspect(task swarm.Task, owning *swarm.Service, info netInfo) []InspectLine {
	var b inspBuilder
	cs := task.Spec.ContainerSpec
	b.title(fmt.Sprintf("TASK  %s  (slot %d)", dockerfmt.ShortID(task.ID), task.Slot))

	b.section("NETWORKS")
	nets := taskNetDNS(task, owning, info)
	if len(nets) == 0 {
		b.list(nil)
	}
	for _, n := range nets {
		b.net(n)
	}
	b.section("LABELS")
	if cs != nil {
		b.list(KVPairs(cs.Labels))
	} else {
		b.list(nil)
	}
	b.section("VOLUMES / MOUNTS")
	b.list(SpecMounts(cs))
	b.section("SECRETS")
	b.list(SpecSecrets(cs))
	if cfgs := SpecConfigs(cs); len(cfgs) > 0 {
		b.section("CONFIGS")
		b.list(cfgs)
	}
	b.section("STATE")
	b.kv("state", string(task.Status.State))
	b.kv("desired", string(task.DesiredState))
	b.kv("message", task.Status.Message)
	b.kv("error", task.Status.Err)
	if st := task.Status.ContainerStatus; st != nil && st.ExitCode != 0 {
		b.kv("exit code", fmt.Sprintf("%d", st.ExitCode))
	}
	b.kv("since", FormatTime(task.Status.Timestamp))

	b.section("PLACEMENT")
	node := info.nodeNames[task.NodeID]
	if node == "" {
		node = dockerfmt.ShortID(task.NodeID)
	}
	b.kv("node", node)
	b.kv("slot", fmt.Sprintf("%d", task.Slot))

	b.section("CONTAINER")
	if st := task.Status.ContainerStatus; st != nil {
		b.kv("id", st.ContainerID)
		if st.PID != 0 {
			b.kv("pid", fmt.Sprintf("%d", st.PID))
		}
	}
	b.section("IMAGE")
	b.list(imageLine(cs))
	if cs != nil && len(cs.Env) > 0 {
		b.section("ENV")
		b.list(cs.Env)
	}
	if lines := ResourceLines(task.Spec.Resources); len(lines) > 0 {
		b.section("RESOURCES")
		b.list(lines)
	}
	b.section("META")
	b.kv("task id", task.ID)
	b.kv("service id", task.ServiceID)
	b.kv("created", FormatTime(task.Meta.CreatedAt))
	return b.lines
}

// --- field helpers ----------------------------------------------------------

func KVPairs(m map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+m[k])
	}
	return out
}

// netDNS is a network a service/task is attached to, with the DNS names that
// resolve to it there (the default service name, tasks.<name>, and any custom
// aliases), the address it answers on, its containers, and optional extra lines
// shown when expanded.
type netDNS struct {
	Name string
	DNS  []string

	// Addr is the address this attachment is reached at — a service's virtual IP
	// or a task's own address — and AddrLabel says which ("vip" / "addr"). Both
	// Empty when there is none (e.g. a dnsrr service, which has no VIP).
	Addr      string
	AddrLabel string

	Tasks     []InspectTaskRow // the service's containers on this network
	Extra     []string
	Encrypted bool
	Note      string // shown instead of the DNS-name count when that says nothing
}

// dnsNames builds the DNS names resolvable for a service on a network: the
// service name, tasks.<name>, plus the attachment's aliases.
func dnsNames(svcName string, aliases []string) []string {
	if svcName == "" {
		return append([]string{}, aliases...)
	}
	out := []string{svcName, "tasks." + svcName}
	return append(out, aliases...)
}

// serviceNetDNS returns the service's networks with their DNS names/aliases,
// the service's virtual IP there, the containers behind that VIP, and whether
// the network is encrypted.
func serviceNetDNS(svc swarm.Service, info netInfo) []netDNS {
	vips := serviceVIPs(svc, info)
	addrs := serviceTaskAddrs(svc.Spec.Name, info)
	dnsrr := svc.Spec.EndpointSpec != nil && svc.Spec.EndpointSpec.Mode == swarm.ResolutionModeDNSRR

	var out []netDNS
	seen := map[string]bool{}
	add := func(a swarm.NetworkAttachmentConfig) {
		if a.Target == "" {
			return
		}
		name := info.names[a.Target]
		if name == "" {
			name = a.Target
		}
		// Deduplicate on the resolved name, not on Target: the same network can
		// appear once by id and once by name across the two attachment lists.
		if seen[name] {
			return
		}
		seen[name] = true
		nd := netDNS{
			Name:      name,
			DNS:       dnsNames(svc.Spec.Name, a.Aliases),
			Tasks:     taskAddrRows(pickAddrs(addrs, a.Target, name)),
			Encrypted: info.encrypted[a.Target],
		}
		if vip := pickAddr(vips, a.Target, name); vip != "" {
			nd.Addr, nd.AddrLabel = vip, "vip"
		} else if dnsrr {
			// Not a gap in the data: a dnsrr service deliberately has no VIP —
			// its DNS name resolves straight to the container addresses below.
			nd.Extra = []string{"no vip — dnsrr endpoint mode, the DNS name resolves to the containers"}
		}
		out = append(out, nd)
	}
	for _, a := range svc.Spec.TaskTemplate.Networks {
		add(a)
	}
	return append(out, implicitNets(svc, info, vips, addrs, seen)...)
}

// taskNetDNS returns a task's networks with the DNS names/aliases it inherits
// from its owning service (may be nil), plus the task's own address on each.
func taskNetDNS(task swarm.Task, owning *swarm.Service, info netInfo) []netDNS {
	svcName, aliasByNet := "", map[string][]string{}
	if owning != nil {
		svcName = owning.Spec.Name
		for _, a := range owning.Spec.TaskTemplate.Networks {
			n := info.names[a.Target]
			if n == "" {
				n = a.Target
			}
			aliasByNet[n] = a.Aliases
		}
	}
	var out []netDNS
	for _, a := range task.NetworksAttachments {
		name := a.Network.Spec.Name
		if name == "" {
			if n := info.names[a.Network.ID]; n != "" {
				name = n
			} else {
				name = dockerfmt.ShortID(a.Network.ID)
			}
		}
		nd := netDNS{
			Name:      name,
			DNS:       dnsNames(svcName, aliasByNet[name]),
			Encrypted: info.encrypted[a.Network.ID] || info.encrypted[name],
		}
		if ip := firstIPv4(a.Addresses); ip != "" {
			nd.Addr, nd.AddrLabel = ip, "addr"
		}
		// Any further addresses (IPv6, secondaries) still belong in the detail.
		if len(a.Addresses) > 1 {
			nd.Extra = []string{"addresses: " + strings.Join(prefixStrings(a.Addresses), ", ")}
		}
		out = append(out, nd)
	}
	return out
}

// implicitNets returns rows for networks the service holds a VIP on but never
// attached in its spec. In practice that is exactly one: ingress, which swarm
// joins a service to on its own as soon as it publishes a port in ingress mode.
// Leaving it out hid the address the routing mesh actually answers on, which is
// the first thing you want when a published port misbehaves.
//
// It gets a row of its own shape: no service DNS names resolve there, so the
// header says "routing mesh" instead of counting them, and the published ports
// that put it there are listed as the reason it exists.
func implicitNets(svc swarm.Service, info netInfo, vips map[string]string, addrs map[string][]netTaskAddr, seen map[string]bool) []netDNS {
	var out []netDNS
	for _, v := range svc.Endpoint.VirtualIPs {
		name := info.names[v.NetworkID]
		if name == "" {
			name = dockerfmt.ShortID(v.NetworkID)
		}
		if !v.Addr.IsValid() || seen[name] {
			continue
		}
		seen[name] = true
		nd := netDNS{
			Name:      name,
			Addr:      v.Addr.String(),
			AddrLabel: "vip",
			Tasks:     taskAddrRows(pickAddrs(addrs, v.NetworkID, name)),
			Encrypted: info.encrypted[v.NetworkID],
			Note:      "not attached in the spec",
		}
		if info.ingress[v.NetworkID] {
			nd.Note = "routing mesh"
			nd.Extra = ingressPortLines(svc)
		}
		out = append(out, nd)
	}
	return out
}

// ingressPortLines describes why a service sits on the routing mesh: the ports
// it publishes through it. Host-mode ports bypass ingress and are left out.
func ingressPortLines(svc swarm.Service) []string {
	ports := svc.Endpoint.Ports
	if len(ports) == 0 && svc.Spec.EndpointSpec != nil {
		ports = svc.Spec.EndpointSpec.Ports
	}
	var out []string
	for _, p := range ports {
		if p.PublishMode != swarm.PortConfigPublishModeIngress {
			continue
		}
		out = append(out, fmt.Sprintf("published %d -> %d/%s", p.PublishedPort, p.TargetPort, p.Protocol))
	}
	return out
}

// serviceVIPs maps a service's networks to the virtual IP the manager assigned
// it there. The manager reports VIPs by network id while a spec attachment may
// name the network instead, so the map is keyed by both. A service in dnsrr
// endpoint mode has no VIPs at all.
func serviceVIPs(svc swarm.Service, info netInfo) map[string]string {
	m := map[string]string{}
	for _, v := range svc.Endpoint.VirtualIPs {
		if !v.Addr.IsValid() {
			continue
		}
		m[v.NetworkID] = v.Addr.String()
		if n := info.names[v.NetworkID]; n != "" {
			m[n] = v.Addr.String()
		}
	}
	return m
}

// netTaskAddr is one running container of a service on one network — the
// deepest level of the NETWORKS drill-down.
type netTaskAddr struct {
	Name  string // "<service>.<slot>", or "<service>.<node>" for a global service
	Addr  string // its address on this network, as the manager reports it (CIDR)
	Node  string
	State string // current task state, shown only when it is not yet "running"
	Slot  int
}

// serviceTaskAddrs groups a service's current containers by the network they are
// attached to, keyed by network id AND name — a spec attachment may name either.
//
// The filter is the task's DESIRED state, not its current one. A task the
// manager has given up on (desired state shutdown) has had its address released
// — it may already belong to a different container, so listing it would be
// actively wrong. But a task that is only `preparing` or `starting` already
// holds its address, and during a rolling update that is most of them: filtering
// on the current state would empty the drill-down exactly when it is interesting.
// Such a task is listed with its state, so a row that is not serving traffic yet
// says so.
func serviceTaskAddrs(svcName string, info netInfo) map[string][]netTaskAddr {
	out := map[string][]netTaskAddr{}
	for _, t := range info.tasks {
		if t.DesiredState != swarm.TaskStateRunning {
			continue
		}
		for _, a := range t.NetworksAttachments {
			addr := firstIPv4(a.Addresses)
			if addr == "" {
				continue
			}
			ta := netTaskAddr{
				Name: taskDisplayName(svcName, t),
				Addr: addr,
				Node: info.nodeNames[t.NodeID],
				Slot: t.Slot,
			}
			if t.Status.State != swarm.TaskStateRunning {
				ta.State = string(t.Status.State)
			}
			id := a.Network.ID
			name := a.Network.Spec.Name
			if name == "" {
				name = info.names[id]
			}
			if id != "" {
				out[id] = append(out[id], ta)
			}
			if name != "" && name != id {
				out[name] = append(out[name], ta)
			}
		}
	}
	for k := range out {
		rows := out[k]
		sort.Slice(rows, func(i, j int) bool {
			if rows[i].Slot != rows[j].Slot {
				return rows[i].Slot < rows[j].Slot
			}
			return rows[i].Name < rows[j].Name
		})
	}
	return out
}

// pickAddr / pickAddrs resolve a spec attachment's Target — which may be a
// network id or a name — against a map keyed by both.
func pickAddr(m map[string]string, target, name string) string {
	if v := m[target]; v != "" {
		return v
	}
	return m[name]
}

func pickAddrs(m map[string][]netTaskAddr, target, name string) []netTaskAddr {
	if v := m[target]; len(v) > 0 {
		return v
	}
	return m[name]
}

// taskDisplayName names a task the way Swarm does: <service>.<slot> for a
// replicated service, <service>.<node> for a global one (which has no slot).
func taskDisplayName(svcName string, t swarm.Task) string {
	base := svcName
	if base == "" {
		base = dockerfmt.ShortID(t.ServiceID)
	}
	switch {
	case t.Slot > 0:
		return fmt.Sprintf("%s.%d", base, t.Slot)
	case t.NodeID != "":
		return base + "." + dockerfmt.ShortID(t.NodeID)
	default:
		return base + "." + dockerfmt.ShortID(t.ID)
	}
}

// taskAddrRows renders the container rows of one network: column-aligned for
// reading, each carrying the bare address as its copy value.
func taskAddrRows(ts []netTaskAddr) []InspectTaskRow {
	nameW, addrW := 0, 0
	for _, t := range ts {
		if w := len(t.Name); w > nameW {
			nameW = w
		}
		if w := len(t.Addr); w > addrW {
			addrW = w
		}
	}
	nodeW := 0
	for _, t := range ts {
		if t.State != "" && len(t.Node) > nodeW { // only padded when a state follows
			nodeW = len(t.Node)
		}
	}
	out := make([]InspectTaskRow, 0, len(ts))
	for _, t := range ts {
		row := fmt.Sprintf("%-*s  %-*s", nameW, t.Name, addrW, t.Addr)
		if t.Node != "" {
			row += fmt.Sprintf("  %-*s", nodeW, t.Node)
		}
		if t.State != "" {
			row += "  (" + t.State + ")"
		}
		out = append(out, InspectTaskRow{Text: strings.TrimRight(row, " "), Copy: StripMask(t.Addr)})
	}
	return out
}

// firstIPv4 returns an attachment's first IPv4 address in the CIDR form the
// manager reports ("10.0.1.5/24"); "" when it has only IPv6 or no address yet.
func firstIPv4(addrs []netip.Prefix) string {
	for _, a := range addrs {
		if a.Addr().Is4() {
			return a.String()
		}
	}
	return ""
}

// prefixStrings spells addresses the way the API used to send them, 10.0.1.5/24.
func prefixStrings(ps []netip.Prefix) []string {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, p.String())
	}
	return out
}

// StripMask turns "10.0.1.5/24" into "10.0.1.5" — the form that is useful to
// paste into a curl or a ping.
func StripMask(addr string) string {
	if i := strings.IndexByte(addr, '/'); i >= 0 {
		return addr[:i]
	}
	return addr
}

func SpecMounts(cs *swarm.ContainerSpec) []string {
	if cs == nil {
		return nil
	}
	var out []string
	for _, m := range cs.Mounts {
		line := fmt.Sprintf("%s -> %s", dockerfmt.OrDash(m.Source), m.Target)
		if m.Type != mount.TypeVolume {
			line += fmt.Sprintf(" (%s)", m.Type)
		}
		if m.ReadOnly {
			line += " [ro]"
		}
		out = append(out, line)
	}
	return out
}

func SpecSecrets(cs *swarm.ContainerSpec) []string {
	if cs == nil {
		return nil
	}
	var out []string
	for _, s := range cs.Secrets {
		out = append(out, s.SecretName)
	}
	return out
}

func SpecConfigs(cs *swarm.ContainerSpec) []string {
	if cs == nil {
		return nil
	}
	var out []string
	for _, c := range cs.Configs {
		out = append(out, c.ConfigName)
	}
	return out
}

func imageLine(cs *swarm.ContainerSpec) []string {
	if cs == nil || cs.Image == "" {
		return nil
	}
	return []string{cs.Image}
}

// imageLines is imageLine plus, for a :latest image, the real version behind the
// pinned digest. The "newer available" notice is a separate actionable row.
func imageLines(cs *swarm.ContainerSpec, st ImageStatus) []string {
	out := imageLine(cs)
	if out == nil {
		return nil
	}
	// Only meaningful for a :latest image (the digest hides the real version); a
	// version-pinned tag is already shown verbatim in the image ref.
	if st.currentTag == "latest" && st.version != "" {
		out = append(out, "version behind :latest: "+st.version)
	}
	return out
}

// shortDigest trims a "sha256:<hex>" digest to a readable prefix.
func shortDigest(d string) string {
	d = strings.TrimPrefix(d, "sha256:")
	if len(d) > 12 {
		return d[:12]
	}
	return d
}

func ServicePortLines(svc swarm.Service) []string {
	ports := svc.Endpoint.Ports
	if len(ports) == 0 && svc.Spec.EndpointSpec != nil {
		ports = svc.Spec.EndpointSpec.Ports
	}
	var out []string
	for _, p := range ports {
		out = append(out, fmt.Sprintf("%d -> %d/%s (%s)", p.PublishedPort, p.TargetPort, p.Protocol, p.PublishMode))
	}
	return out
}

// ServiceModeStr describes a service's mode for the inspect overlay. Jobs are
// spelled out too: they used to fall through to "-", which read as "swarmshell
// does not know what this is" for a perfectly ordinary service.
func ServiceModeStr(svc swarm.Service) string {
	m := svc.Spec.Mode
	switch {
	case m.Replicated != nil && m.Replicated.Replicas != nil:
		return fmt.Sprintf("replicated (%d replicas)", *m.Replicated.Replicas)
	case m.Global != nil:
		return "global"
	case m.ReplicatedJob != nil:
		return fmt.Sprintf("replicated-job (%d completions, %d at a time)",
			jobCompletions(m.ReplicatedJob), jobConcurrency(m.ReplicatedJob))
	case m.GlobalJob != nil:
		return "global-job (one task per node)"
	}
	return "-"
}

// jobCompletions and jobConcurrency apply the API's documented defaults: an
// unset TotalCompletions means MaxConcurrent, and an unset MaxConcurrent means
// one.
func jobCompletions(j *swarm.ReplicatedJob) uint64 {
	if j.TotalCompletions != nil {
		return *j.TotalCompletions
	}
	return jobConcurrency(j)
}

func jobConcurrency(j *swarm.ReplicatedJob) uint64 {
	if j.MaxConcurrent != nil {
		return *j.MaxConcurrent
	}
	return 1
}

func ResourceLines(rr *swarm.ResourceRequirements) []string {
	if rr == nil {
		return nil
	}
	var out []string
	if rr.Limits != nil {
		if s := resStr(rr.Limits.NanoCPUs, rr.Limits.MemoryBytes); s != "" {
			out = append(out, "limits: "+s)
		}
	}
	if rr.Reservations != nil {
		if s := resStr(rr.Reservations.NanoCPUs, rr.Reservations.MemoryBytes); s != "" {
			out = append(out, "reservations: "+s)
		}
	}
	return out
}

func resStr(nanoCPU, memBytes int64) string {
	var parts []string
	if nanoCPU > 0 {
		parts = append(parts, fmt.Sprintf("%.2f CPU", float64(nanoCPU)/1e9))
	}
	if memBytes > 0 {
		parts = append(parts, dockerfmt.Bytes(memBytes))
	}
	return strings.Join(parts, ", ")
}

func FormatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Local().Format("2006-01-02 15:04:05")
}

// UpdateStatusLabel maps a swarm rolling-update state to a short glyph+label and
// whether an update is actually in flight. Finished ("completed" /
// "rollback_completed") and absent states report active=false. The colour name
// is the accompanying severity tint (yellow = normal, orange/red = attention).
// Shared by the tree badge and the inspect UPDATE line so both stay in sync.
func UpdateStatusLabel(state string) (label, color string, active bool) {
	switch state {
	case "updating":
		return "⟳ updating", "yellow", true
	case "rollback_started":
		return "↺ rolling back", "orange", true
	default:
		// Only the actively-converging states above are badged. Swarm keeps
		// UpdateStatus.State indefinitely, and the default failure_action is
		// "pause", so a single failed task in some past deploy pins a service at
		// "paused" for weeks — a stale, misleading signal, not an ongoing update.
		// "paused"/"rollback_paused" (and completed/none) therefore get no badge.
		return "", "", false
	}
}
