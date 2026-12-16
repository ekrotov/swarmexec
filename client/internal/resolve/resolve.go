// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

// Package resolve turns an operator-supplied target (service, service.slot,
// task ID, or container ID) into a concrete dial endpoint: the node address to
// connect the agent on, plus the full container ID to exec into. It talks to
// the Swarm manager via the Docker SDK, behind the DockerClient interface so the
// logic is unit-testable with a fake. See REQUIREMENTS §4.
package resolve

import (
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/client"

	"github.com/moby/moby/api/types/swarm"

	"swarmshell/client/internal/imageref"
	"swarmshell/client/internal/secscan"
	"swarmshell/client/internal/swarmlabel"
)

// DockerClient is the subset of the Docker SDK the resolver needs. The real
// *client.Client satisfies it; tests supply a fake.
type DockerClient interface {
	ServiceList(ctx context.Context, options client.ServiceListOptions) (client.ServiceListResult, error)
	TaskList(ctx context.Context, options client.TaskListOptions) (client.TaskListResult, error)
	NodeInspect(ctx context.Context, nodeID string, options client.NodeInspectOptions) (client.NodeInspectResult, error)
	NodeList(ctx context.Context, options client.NodeListOptions) (client.NodeListResult, error)
	Info(ctx context.Context, options client.InfoOptions) (client.SystemInfoResult, error)
}

// Node is a swarm node the cli can dial an agent on.
type Node struct {
	ID       string
	Name     string // hostname
	DialHost string // host/IP to reach the agent on
}

// Nodes lists the ready swarm nodes with the address to dial each agent on.
func (r *Resolver) Nodes(ctx context.Context) ([]Node, error) {
	nodesRes, err := r.cli.NodeList(ctx, client.NodeListOptions{})
	nodes := nodesRes.Items
	if err != nil {
		return nil, err
	}
	var out []Node
	for _, n := range nodes {
		if n.Status.State != swarm.NodeStateReady {
			continue // a down node's agent is unreachable anyway
		}
		out = append(out, Node{
			ID:       n.ID,
			Name:     n.Description.Hostname,
			DialHost: r.dialHost(ctx, n),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// AddrMode selects how a node's dial address is derived.
type AddrMode int

const (
	// AddrHostname dials the node's reported hostname.
	AddrHostname AddrMode = iota
	// AddrIP dials the node's advertised IP address.
	AddrIP
)

// Endpoint is the resolved dial target.
type Endpoint struct {
	DialHost    string // host (or IP) to connect the agent on
	ContainerID string // full container ID to exec into
	NodeID      string
	NodeName    string
}

// Candidate describes one running task that could satisfy a target. Used both
// for multi-replica disambiguation and for `ps`.
type Candidate struct {
	Service     string
	Slot        int
	TaskID      string
	NodeID      string
	NodeName    string // node hostname
	NodeAddr    string // node advertised IP address
	DialHost    string
	ContainerID string
	Uptime      time.Duration

	// State and Err are the task's state and error. Only LastExited fills
	// them: a running candidate has nothing to explain.
	State string
	Err   string
}

// Service is a swarm service with its running/desired task counts, for the
// containers overview — which lists every service, including those with zero
// running tasks (which Candidates omits).
type Service struct {
	Name     string
	Running  int
	Desired  int
	Global   bool
	Mode     string // one of the Mode* constants
	Image    string // container image, digest stripped for display
	ImageRef string // full container image as pinned in the spec (digest kept)
	Ports    string // published ports, e.g. "*:80->80/tcp"; "" if none

	// Stack is the stack this service belongs to, from the
	// com.docker.stack.namespace label `docker stack deploy` sets. Empty for a
	// standalone service (one created with `docker service create`).
	Stack string

	// UpdateState is the swarm rolling-update state, e.g. "updating", "paused",
	// "rollback_started". Empty when no update is in flight; "completed" /
	// "rollback_completed" once one finished. Lets the UI flag a service that is
	// mid-update.
	UpdateState string

	// Risks holds the static security-scan findings for this service, and only
	// ServicesWithRisks fills it. Plain Services leaves it empty: most callers
	// — wait, the log picker, every lookup — never read a finding, and the scan
	// used to run for all of them on every refresh.
	Risks []secscan.Finding

	// Completed and JobTotal track a job's progress: how many tasks of its
	// current execution have run to completion, and how many completions it was
	// asked for. Both are zero for a service that is meant to stay up.
	//
	// A job needs its own pair because Running/Desired describe it wrongly once
	// it is done. Swarm reports a replicated job's desired count as its
	// MaxConcurrent — how many tasks may run at once, not how many are wanted —
	// so a job that finished perfectly reads 0/1: the shape of an outage.
	Completed int
	JobTotal  int
}

// Service modes, spelled as `docker service ls` spells them.
const (
	ModeReplicated    = "replicated"
	ModeGlobal        = "global"
	ModeReplicatedJob = "replicated-job"
	ModeGlobalJob     = "global-job"
)

// IsJob reports whether the service is a one-off job rather than something
// meant to stay up. The distinction decides what its counters mean: a job with
// nothing running is not down, it is finished.
func (s Service) IsJob() bool {
	return s.Mode == ModeReplicatedJob || s.Mode == ModeGlobalJob
}

// Progress returns the pair that says how much of the service is there:
// running/desired for a long-running service, completed/total for a job. It is
// what every count the UI shows — row, colour, stack roll-up — is derived from,
// so a job is never read as an outage in one place and a success in another.
func (s Service) Progress() (have, want int) {
	if s.IsJob() {
		return s.Completed, s.JobTotal
	}
	return s.Running, s.Desired
}

// AmbiguousError is returned when a bare service name has more than one running
// task and the caller must disambiguate (slot or interactive pick).
type AmbiguousError struct {
	Service    string
	Candidates []Candidate
}

func (e *AmbiguousError) Error() string {
	slots := make([]string, 0, len(e.Candidates))
	for _, c := range e.Candidates {
		slots = append(slots, fmt.Sprintf("%s.%d", e.Service, c.Slot))
	}
	return fmt.Sprintf("service %q has %d running tasks, specify a slot (%s) or pick interactively",
		e.Service, len(e.Candidates), strings.Join(slots, ", "))
}

// MinIDPrefix is the shortest task or container ID prefix a target may be.
// Below it a target is a name, never an ID: a mistyped service name that
// happens to be hex ("db", "fe", "cafe") would otherwise land in whichever
// container's ID starts with it. docker prints 12 characters; 6 is a prefix
// nobody types by accident.
const MinIDPrefix = 6

// AmbiguousIDError is returned when a task or container ID prefix matches
// more than one. Unlike a service name it cannot be resolved by a slot or an
// interactive pick; the operator types more of the ID.
type AmbiguousIDError struct {
	Kind    string   // "task" or "container"
	Prefix  string   // what was typed
	Matches []string // what it matched, as "<id> (<service>.<slot>)", sorted
}

func (e *AmbiguousIDError) Error() string {
	return fmt.Sprintf("%s ID prefix %q is ambiguous: it matches %d %ss (%s) — type more of the ID",
		e.Kind, e.Prefix, len(e.Matches), e.Kind, strings.Join(e.Matches, ", "))
}

// NoRunningTaskError is returned when a service exists but has no running
// container (Slot 0: the whole service; else that slot). A crash-looping or
// failing service lands here, and its last exited containers still hold the
// logs that explain why — see LastExited.
type NoRunningTaskError struct {
	Service string
	Slot    int
}

func (e *NoRunningTaskError) Error() string {
	if e.Slot > 0 {
		return fmt.Sprintf("no running task for %s.%d", e.Service, e.Slot)
	}
	return fmt.Sprintf("no running task for service %q", e.Service)
}

// Resolver resolves targets against a Swarm manager.
type Resolver struct {
	cli      DockerClient
	addrMode AddrMode

	// Raft peer addresses by node ID, used to recover the address of a node
	// whose Status.Addr is unusable. See peerAddr.
	peersMu     sync.Mutex
	peers       map[string]string
	peersAt     time.Time // when peers was fetched
	peersFailAt time.Time // last failed fetch; zero after a success
	peersRetry  time.Duration
}

// How long a fetched raft peer list is trusted, and how long a failed fetch
// is left alone before the next attempt.
const (
	peersTTL   = 5 * time.Minute
	peersRetry = 5 * time.Second
)

// New builds a Resolver.
func New(cli DockerClient, mode AddrMode) *Resolver {
	return &Resolver{cli: cli, addrMode: mode, peersRetry: peersRetry}
}

var slotRe = regexp.MustCompile(`^(.+)\.(\d+)$`)

// Request describes what to resolve.
type Request struct {
	Target   string // raw target argument
	NodeHint string // --node override, for container-id targets
}

// Resolve maps a Request to an Endpoint. For a bare service name with multiple
// running tasks it returns *AmbiguousError so the caller can prompt or error.
func (r *Resolver) Resolve(ctx context.Context, req Request) (*Endpoint, error) {
	target := strings.TrimSpace(req.Target)
	if target == "" {
		return nil, fmt.Errorf("empty target")
	}

	// service.slot — only when the base name actually names a service. A
	// manager error is returned as is, not taken for "no such service".
	if m := slotRe.FindStringSubmatch(target); m != nil {
		svc, err := r.findService(ctx, m[1])
		if err != nil {
			return nil, err
		}
		if svc != nil {
			slot, _ := strconv.Atoi(m[2])
			return r.resolveServiceSlot(ctx, svc, slot)
		}
	}

	// bare service name
	svc, err := r.findService(ctx, target)
	if err != nil {
		return nil, err
	}
	if svc != nil {
		return r.resolveService(ctx, svc)
	}

	// task ID
	if ep, ok, err := r.resolveTaskID(ctx, target); err != nil {
		return nil, err
	} else if ok {
		return ep, nil
	}

	// container ID — needs a node hint (manager can't always map id→node).
	return r.resolveContainerID(ctx, target, req.NodeHint)
}

func (r *Resolver) findService(ctx context.Context, name string) (*swarm.Service, error) {
	f := make(client.Filters).Add("name", name)
	svcsRes, err := r.cli.ServiceList(ctx, client.ServiceListOptions{Filters: f})
	svcs := svcsRes.Items
	if err != nil {
		return nil, err
	}
	// The name filter is a substring match; require an exact ServiceName.
	for i := range svcs {
		if svcs[i].Spec.Name == name {
			return &svcs[i], nil
		}
	}
	return nil, nil
}

// serviceNames returns a map of service ID -> service name for all services.
func (r *Resolver) serviceNames(ctx context.Context) (map[string]string, error) {
	svcsRes, err := r.cli.ServiceList(ctx, client.ServiceListOptions{})
	svcs := svcsRes.Items
	if err != nil {
		return nil, err
	}
	m := make(map[string]string, len(svcs))
	for _, s := range svcs {
		m[s.ID] = s.Spec.Name
	}
	return m, nil
}

// runningTasks lists the tasks that are running: desired to run AND reported
// running by their node. The desired-state filter only narrows the request —
// it is what the orchestrator wants, so a task still starting, or one that has
// failed and awaits its replacement, passes it. Treating those as running made
// a service with one dead and one live task "ambiguous" and let exec / logs
// aim at a container that is not there.
func (r *Resolver) runningTasks(ctx context.Context, serviceID string) ([]swarm.Task, error) {
	f := make(client.Filters)
	if serviceID != "" {
		f.Add("service", serviceID)
	}
	f.Add("desired-state", "running")
	res, err := r.cli.TaskList(ctx, client.TaskListOptions{Filters: f})
	if err != nil {
		return nil, err
	}
	var out []swarm.Task
	for _, t := range res.Items {
		if t.Status.State == swarm.TaskStateRunning {
			out = append(out, t)
		}
	}
	return out, nil
}

func (r *Resolver) resolveService(ctx context.Context, svc *swarm.Service) (*Endpoint, error) {
	cands, err := r.candidatesForService(ctx, svc)
	if err != nil {
		return nil, err
	}
	switch len(cands) {
	case 0:
		return nil, &NoRunningTaskError{Service: svc.Spec.Name}
	case 1:
		return r.endpointFromCandidate(cands[0]), nil
	default:
		return nil, &AmbiguousError{Service: svc.Spec.Name, Candidates: cands}
	}
}

func (r *Resolver) resolveServiceSlot(ctx context.Context, svc *swarm.Service, slot int) (*Endpoint, error) {
	cands, err := r.candidatesForService(ctx, svc)
	if err != nil {
		return nil, err
	}
	var match []Candidate
	for _, c := range cands {
		if c.Slot == slot {
			match = append(match, c)
		}
	}
	switch len(match) {
	case 0:
		return nil, &NoRunningTaskError{Service: svc.Spec.Name, Slot: slot}
	case 1:
		return r.endpointFromCandidate(match[0]), nil
	default:
		// Multiple running tasks in one slot (e.g. mid rolling-update); newest wins.
		sort.Slice(match, func(i, j int) bool { return match[i].Uptime < match[j].Uptime })
		return r.endpointFromCandidate(match[0]), nil
	}
}

func (r *Resolver) resolveTaskID(ctx context.Context, id string) (*Endpoint, bool, error) {
	if len(id) < MinIDPrefix {
		return nil, false, nil
	}
	f := make(client.Filters).Add("id", id)
	tasksRes, err := r.cli.TaskList(ctx, client.TaskListOptions{Filters: f})
	tasks := tasksRes.Items
	if err != nil {
		return nil, false, err
	}
	if len(tasks) == 0 {
		return nil, false, nil
	}
	task, err := r.uniqueTask(ctx, id, tasks)
	if err != nil {
		return nil, false, err
	}
	c, err := r.taskToCandidate(ctx, task, nil)
	if err != nil {
		return nil, false, err
	}
	if c.ContainerID == "" {
		return nil, false, fmt.Errorf("task %s has no container yet", id)
	}
	return r.endpointFromCandidate(*c), true, nil
}

// uniqueTask picks the one task an ID prefix names: the exact ID if there is
// one, else the only match; several are an *AmbiguousIDError.
func (r *Resolver) uniqueTask(ctx context.Context, id string, tasks []swarm.Task) (swarm.Task, error) {
	for _, t := range tasks {
		if t.ID == id {
			return t, nil
		}
	}
	if len(tasks) == 1 {
		return tasks[0], nil
	}
	return swarm.Task{}, r.ambiguousID("task", id, tasks)
}

// ambiguousID builds the error for a prefix that matched several tasks, naming
// each by ID and service slot (best effort: a failing service lookup only
// costs the names).
func (r *Resolver) ambiguousID(kind, prefix string, tasks []swarm.Task) error {
	names, _ := r.serviceNames(context.Background())
	var matches []string
	for _, t := range tasks {
		id := t.ID
		if kind == "container" {
			id = containerID(t)
		}
		if len(id) > 12 {
			id = id[:12]
		}
		desc := id
		if n := names[t.ServiceID]; n != "" {
			desc = fmt.Sprintf("%s (%s.%d)", id, n, t.Slot)
		}
		matches = append(matches, desc)
	}
	sort.Strings(matches)
	return &AmbiguousIDError{Kind: kind, Prefix: prefix, Matches: matches}
}

func (r *Resolver) resolveContainerID(ctx context.Context, id, nodeHint string) (*Endpoint, error) {
	if nodeHint == "" {
		// Best effort: scan running tasks for a matching container id.
		tasks, err := r.runningTasks(ctx, "")
		if err == nil && len(id) >= MinIDPrefix {
			var match []swarm.Task
			for _, t := range tasks {
				cid := containerID(t)
				if cid == id {
					match = []swarm.Task{t}
					break
				}
				if cid != "" && strings.HasPrefix(cid, id) {
					match = append(match, t)
				}
			}
			switch len(match) {
			case 0:
			case 1:
				c, err := r.taskToCandidate(ctx, match[0], nil)
				if err != nil {
					return nil, err
				}
				ep := r.endpointFromCandidate(*c)
				ep.ContainerID = containerID(match[0])
				return ep, nil
			default:
				return nil, r.ambiguousID("container", id, match)
			}
		}
		return nil, unknownTarget(id)
	}

	// With a hint, derive the dial host from the node if it resolves, else dial
	// the hint directly.
	host := nodeHint
	if res, err := r.cli.NodeInspect(ctx, nodeHint, client.NodeInspectOptions{}); err == nil {
		host = r.dialHost(ctx, res.Node)
	}
	return &Endpoint{DialHost: host, ContainerID: id}, nil
}

// unknownTarget is the error for a target that names no service, task or
// running container the manager knows. Only a hex string can be a container
// the manager has no task for (a plain docker run), so only then is --node
// the way out; for anything else, a typo is far likelier.
func unknownTarget(id string) error {
	if isHexID(id) && len(id) < MinIDPrefix {
		return fmt.Errorf("no such service %q — a task or container ID prefix needs at least %d characters; `swarmshell ps` lists what is running", id, MinIDPrefix)
	}
	if isHexID(id) {
		return fmt.Errorf("no service, task or swarm container %q — for a container started outside swarm, pass --node <hostname|ip|nodeID>", id)
	}
	return fmt.Errorf("no such service, task or container %q — `swarmshell ps` lists what is running", id)
}

// isHexID says whether s could be a (prefix of a) container ID.
func isHexID(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return true
}

func (r *Resolver) candidatesForService(ctx context.Context, svc *swarm.Service) ([]Candidate, error) {
	return r.candidatesWhere(ctx, svc, nil)
}

// candidatesWhere is candidatesForService limited to the tasks keep accepts
// (nil keeps all).
func (r *Resolver) candidatesWhere(ctx context.Context, svc *swarm.Service, keep func(swarm.Task) bool) ([]Candidate, error) {
	tasks, err := r.runningTasks(ctx, svc.ID)
	if err != nil {
		return nil, err
	}
	nodes, err := r.nodeIndex(ctx)
	if err != nil {
		return nil, err
	}
	var cands []Candidate
	for _, t := range tasks {
		if containerID(t) == "" || (keep != nil && !keep(t)) {
			continue // task scheduled but container not up yet
		}
		c, err := r.taskToCandidate(ctx, t, nodes)
		if err != nil {
			return nil, err
		}
		c.Service = svc.Spec.Name
		cands = append(cands, *c)
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].Slot < cands[j].Slot })
	return cands, nil
}

// LastExited returns, per slot (per node for a global service), the newest
// task of a service that got as far as a container — the container a failing
// service last ran, whose logs hold its last words. Slot > 0 narrows to that
// slot. Candidates carry the task's State and Err.
//
// reason is the newest task's state and error, for when there is no container
// to read at all (image pull failure, no suitable node): then the task error
// is the only explanation there is.
func (r *Resolver) LastExited(ctx context.Context, service string, slot int) (cands []Candidate, reason string, err error) {
	svc, err := r.findService(ctx, service)
	if err != nil {
		return nil, "", err
	}
	if svc == nil {
		return nil, "", fmt.Errorf("no such service %q", service)
	}
	f := make(client.Filters).Add("service", svc.ID)
	res, err := r.cli.TaskList(ctx, client.TaskListOptions{Filters: f})
	if err != nil {
		return nil, "", err
	}
	tasks := res.Items
	// Newest first, so the first task seen per slot is the one to keep.
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].Status.Timestamp.After(tasks[j].Status.Timestamp) })
	if len(tasks) > 0 {
		reason = taskReason(tasks[0])
	}
	nodes, err := r.nodeIndex(ctx)
	if err != nil {
		return nil, "", err
	}
	seen := map[string]bool{}
	for _, t := range tasks {
		if slot > 0 && t.Slot != slot {
			continue
		}
		key := strconv.Itoa(t.Slot)
		if t.Slot == 0 {
			key = t.NodeID // global: one per node
		}
		if seen[key] || containerID(t) == "" {
			continue
		}
		seen[key] = true
		c, err := r.taskToCandidate(ctx, t, nodes)
		if err != nil {
			return nil, "", err
		}
		c.Service = svc.Spec.Name
		c.State = string(t.Status.State)
		c.Err = t.Status.Err
		cands = append(cands, *c)
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].Slot != cands[j].Slot {
			return cands[i].Slot < cands[j].Slot
		}
		return cands[i].NodeName < cands[j].NodeName
	})
	return cands, reason, nil
}

// taskReason is a task's state with its error, as docker service ps shows it.
func taskReason(t swarm.Task) string {
	if t.Status.Err != "" {
		return string(t.Status.State) + ": " + t.Status.Err
	}
	return string(t.Status.State)
}

// ErrTargetGone reports that the service a FollowTarget names no longer exists,
// so there is nothing left to follow (as opposed to a replacement that is still
// being scheduled). Callers use it to stop following instead of waiting.
var ErrTargetGone = errors.New("service no longer exists")

// FollowTarget identifies a logical replica to keep following across container
// replacements (rolling update, restart, reschedule). Slot pins a replicated
// service's slot; for a global service (Slot 0) NodeID pins the node. With
// neither, the newest running task of the service wins.
type FollowTarget struct {
	Service string
	Slot    int
	NodeID  string
}

// Successor returns the running container that currently satisfies a
// FollowTarget — the replacement after a swap, or the same container while it is
// still up. found is false with a nil error when the service exists but has no
// matching running task yet (the replacement is still scheduling); it returns
// ErrTargetGone when the service itself is gone.
func (r *Resolver) Successor(ctx context.Context, t FollowTarget) (Candidate, bool, error) {
	svc, err := r.findService(ctx, t.Service)
	if err != nil {
		return Candidate{}, false, err
	}
	if svc == nil {
		return Candidate{}, false, ErrTargetGone
	}
	// Only tasks the node reports as running: the manager keeps listing a
	// just-died container as desired-state=running until the orchestrator
	// reacts, and following it again would re-read a dead log.
	cands, err := r.candidatesWhere(ctx, svc, func(t swarm.Task) bool { return t.Status.State == swarm.TaskStateRunning })
	if err != nil {
		return Candidate{}, false, err
	}
	var best *Candidate
	for i := range cands {
		c := &cands[i]
		switch {
		case t.Slot > 0:
			if c.Slot != t.Slot {
				continue
			}
		case t.NodeID != "":
			if c.NodeID != t.NodeID {
				continue
			}
		}
		// Newest wins — during a rolling update a slot can briefly hold both the
		// old and the new task; the smaller uptime is the replacement.
		if best == nil || c.Uptime < best.Uptime {
			best = c
		}
	}
	if best == nil {
		return Candidate{}, false, nil
	}
	return *best, true, nil
}

// Candidates lists running tasks for `ps`. An empty service lists all services.
func (r *Resolver) Candidates(ctx context.Context, service string) ([]Candidate, error) {
	if service != "" {
		svc, err := r.findService(ctx, service)
		if err != nil {
			return nil, err
		}
		if svc == nil {
			return nil, fmt.Errorf("no such service %q", service)
		}
		return r.candidatesForService(ctx, svc)
	}
	tasks, err := r.runningTasks(ctx, "")
	if err != nil {
		return nil, err
	}
	// Map service IDs to names so each task shows its service (tasks only carry
	// the service ID, not the name).
	nameByID, err := r.serviceNames(ctx)
	if err != nil {
		return nil, err
	}
	nodes, err := r.nodeIndex(ctx)
	if err != nil {
		return nil, err
	}
	var cands []Candidate
	for _, t := range tasks {
		if containerID(t) == "" {
			continue
		}
		c, err := r.taskToCandidate(ctx, t, nodes)
		if err != nil {
			return nil, err
		}
		c.Service = nameByID[t.ServiceID]
		cands = append(cands, *c)
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].Service != cands[j].Service {
			return cands[i].Service < cands[j].Service
		}
		return cands[i].Slot < cands[j].Slot
	})
	return cands, nil
}

// Services lists every swarm service with its running/desired task counts.
// It asks the manager for the ServiceStatus shortcut (Status: true) so it does
// not have to list tasks per service; if the manager does not populate it, it
// falls back to counting tasks. Results are sorted by name. Risks is empty.
func (r *Resolver) Services(ctx context.Context) ([]Service, error) {
	return r.services(ctx, false)
}

// ServicesWithRisks is Services plus the static security scan of each spec.
//
// It is a second entry point rather than a flag inside Services because the
// scan is a rule library's verdict, not part of a service: only the tree, the
// Security tab and the MCP report read it, and every other caller was paying
// for it on every refresh. The scan cannot move to the caller outright — the
// raw spec exists only inside this listing, and fetching it again would be the
// extra manager round trip the tree refresh was just rid of — so the choice is
// made at the call site instead.
func (r *Resolver) ServicesWithRisks(ctx context.Context) ([]Service, error) {
	return r.services(ctx, true)
}

func (r *Resolver) services(ctx context.Context, withRisks bool) ([]Service, error) {
	svcsRes, err := r.cli.ServiceList(ctx, client.ServiceListOptions{Status: true})
	svcs := svcsRes.Items
	if err != nil {
		return nil, err
	}
	out := make([]Service, 0, len(svcs))
	for _, s := range svcs {
		svc := Service{
			Name:     s.Spec.Name,
			Global:   s.Spec.Mode.Global != nil,
			Mode:     serviceMode(s.Spec.Mode),
			Image:    serviceImage(s.Spec.TaskTemplate.ContainerSpec),
			ImageRef: serviceImageRef(s.Spec.TaskTemplate.ContainerSpec),
			Ports:    servicePorts(servicePortConfigs(s)),
			Stack:    s.Spec.Labels[swarmlabel.StackNamespace],
		}
		if st := s.ServiceStatus; st != nil {
			svc.Running = int(st.RunningTasks)
			svc.Desired = int(st.DesiredTasks)
			svc.Completed = int(st.CompletedTasks)
		} else {
			svc.Running, svc.Desired, svc.Completed = r.serviceCounts(ctx, s)
		}
		svc.JobTotal = jobTotal(s, svc.Desired, svc.Completed)
		if us := s.UpdateStatus; us != nil {
			svc.UpdateState = string(us.State)
		}
		if withRisks {
			svc.Risks = secscan.Scan(s)
		}
		out = append(out, svc)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// serviceCounts computes the task counts when the manager did not return a
// ServiceStatus. Desired is the replica count for a replicated service, the
// number of not-shutdown tasks for a global one, and what is still outstanding
// for a job; running counts tasks actually in the running state with a
// container; completed counts finished job tasks.
func (r *Resolver) serviceCounts(ctx context.Context, s swarm.Service) (running, desired, completed int) {
	if rep := s.Spec.Mode.Replicated; rep != nil && rep.Replicas != nil {
		desired = int(*rep.Replicas)
	}
	tasksRes, err := r.cli.TaskList(ctx, client.TaskListOptions{
		Filters: make(client.Filters).Add("service", s.ID),
	})
	tasks := tasksRes.Items
	if err != nil {
		return running, desired, completed
	}
	global := s.Spec.Mode.Global != nil
	// A job's counters belong to its current execution. Swarm keeps the tasks of
	// every earlier run, so counting them all would report a nightly backup as
	// having completed sixty times.
	iter := jobIteration(s)
	for _, t := range tasks {
		run, des, comp := taskCounts(t, global, iter)
		running += run
		desired += des
		completed += comp
	}
	return running, desired, completed
}

// taskCounts is what one task adds to serviceCounts' running, desired and
// completed tallies. iter is the job's current execution (nil when not a job);
// a task of an earlier one adds nothing.
func taskCounts(t swarm.Task, global bool, iter *swarm.Version) (running, desired, completed int) {
	if iter != nil && (t.JobIteration == nil || t.JobIteration.Index != iter.Index) {
		return 0, 0, 0
	}
	switch {
	case global && t.DesiredState != swarm.TaskStateShutdown:
		desired = 1
	case iter != nil && t.Status.State != swarm.TaskStateComplete:
		// For a job, "desired" is what is still outstanding — the same thing
		// swarm reports for a global job.
		desired = 1
	}
	if t.Status.State == swarm.TaskStateRunning && containerID(t) != "" {
		running = 1
	}
	if iter != nil && t.Status.State == swarm.TaskStateComplete {
		completed = 1
	}
	return running, desired, completed
}

// jobIteration returns the execution a job service is currently on, or nil when
// the service is not a job.
func jobIteration(s swarm.Service) *swarm.Version {
	if s.JobStatus == nil {
		return nil
	}
	return &s.JobStatus.JobIteration
}

// jobTotal returns how many task completions a job is asking for, or 0 for a
// service that is not a job.
//
// The two job modes need different arithmetic, because swarm reports their
// desired count differently (swarmkit, ListServiceStatuses): for a replicated
// job it is MaxConcurrent, so the total only exists in the spec; for a global
// job it is how many tasks are still to finish, so the total is what is left
// plus what is already done.
func jobTotal(s swarm.Service, desired, completed int) int {
	switch {
	case s.Spec.Mode.ReplicatedJob != nil:
		j := s.Spec.Mode.ReplicatedJob
		switch {
		case j.TotalCompletions != nil:
			return int(*j.TotalCompletions)
		case j.MaxConcurrent != nil:
			return int(*j.MaxConcurrent) // the API's documented default
		default:
			return 1
		}
	case s.Spec.Mode.GlobalJob != nil:
		return desired + completed
	}
	return 0
}

// serviceMode maps a swarm service mode to the docker service ls MODE string.
func serviceMode(m swarm.ServiceMode) string {
	switch {
	case m.Global != nil:
		return ModeGlobal
	case m.GlobalJob != nil:
		return ModeGlobalJob
	case m.ReplicatedJob != nil:
		return ModeReplicatedJob
	default:
		return ModeReplicated
	}
}

// serviceImage returns the service's container image with any @sha256 digest
// stripped, matching how docker service ls renders the IMAGE column.
func serviceImage(cs *swarm.ContainerSpec) string {
	if cs == nil {
		return ""
	}
	return imageref.Name(cs.Image)
}

// serviceImageRef returns the service's container image exactly as pinned in the
// spec — keeping any @sha256 digest (what the tasks actually run), so callers can
// resolve a :latest tag back to its real version.
func serviceImageRef(cs *swarm.ContainerSpec) string {
	if cs == nil {
		return ""
	}
	return cs.Image
}

// servicePortConfigs returns the service's published ports, preferring the
// realized endpoint and falling back to the spec.
func servicePortConfigs(s swarm.Service) []swarm.PortConfig {
	if len(s.Endpoint.Ports) > 0 {
		return s.Endpoint.Ports
	}
	if s.Spec.EndpointSpec != nil {
		return s.Spec.EndpointSpec.Ports
	}
	return nil
}

// servicePorts formats published ports like docker service ls, e.g.
// "*:8080->80/tcp" for ingress and "8080->80/tcp" for host mode.
func servicePorts(ports []swarm.PortConfig) string {
	var out []string
	for _, p := range ports {
		if p.PublishedPort == 0 {
			continue
		}
		proto := string(p.Protocol)
		if proto == "" {
			proto = "tcp"
		}
		prefix := ""
		if p.PublishMode == swarm.PortConfigPublishModeIngress || p.PublishMode == "" {
			prefix = "*:"
		}
		out = append(out, fmt.Sprintf("%s%d->%d/%s", prefix, p.PublishedPort, p.TargetPort, proto))
	}
	return strings.Join(out, ", ")
}

// nodeIndex lists every node once, by ID. A read that turns many tasks into
// candidates takes this single request instead of inspecting each task's node:
// 300 containers on 5 nodes were 300 requests per topology refresh.
func (r *Resolver) nodeIndex(ctx context.Context) (map[string]swarm.Node, error) {
	res, err := r.cli.NodeList(ctx, client.NodeListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	idx := make(map[string]swarm.Node, len(res.Items))
	for _, n := range res.Items {
		idx[n.ID] = n
	}
	return idx, nil
}

// taskToCandidate describes a task's container and node. nodes is the
// nodeIndex of a caller converting several tasks; nil (a single task) inspects
// just that node. A node the index lacks falls back to an inspect, which
// reports it as the manager does.
func (r *Resolver) taskToCandidate(ctx context.Context, t swarm.Task, nodes map[string]swarm.Node) (*Candidate, error) {
	node, ok := nodes[t.NodeID]
	if !ok {
		nodeRes, err := r.cli.NodeInspect(ctx, t.NodeID, client.NodeInspectOptions{})
		if err != nil {
			return nil, fmt.Errorf("inspect node %s: %w", t.NodeID, err)
		}
		node = nodeRes.Node
	}
	c := &Candidate{
		Slot:        t.Slot,
		TaskID:      t.ID,
		NodeID:      t.NodeID,
		NodeName:    node.Description.Hostname,
		NodeAddr:    node.Status.Addr,
		DialHost:    r.dialHost(ctx, node),
		ContainerID: containerID(t),
	}
	if !t.Status.Timestamp.IsZero() {
		c.Uptime = time.Since(t.Status.Timestamp)
	}
	return c, nil
}

func (r *Resolver) endpointFromCandidate(c Candidate) *Endpoint {
	return &Endpoint{
		DialHost:    c.DialHost,
		ContainerID: c.ContainerID,
		NodeID:      c.NodeID,
		NodeName:    c.NodeName,
	}
}

func (r *Resolver) dialHost(ctx context.Context, node swarm.Node) string {
	addr := node.Status.Addr
	host := node.Description.Hostname
	switch r.addrMode {
	case AddrIP:
		if usableAddr(addr) {
			return addr
		}
		// The leader reports Status.Addr "0.0.0.0". Swarm fills that field from
		// the remote address it observes for a node's agent session, and the
		// leader has no such remote connection to itself — so this is normal
		// reporting, not a misconfigured --advertise-addr, and it moves to
		// whichever node wins the next election. The node's real address is
		// still in the raft peer list, so prefer that over degrading to the
		// hostname: a hostname the operator cannot resolve is exactly what
		// -addr-mode ip was chosen to avoid.
		if p := r.peerAddr(ctx, node.ID); p != "" {
			return p
		}
		return host
	default:
		if host != "" {
			return host
		}
		if usableAddr(addr) {
			return addr
		}
		if p := r.peerAddr(ctx, node.ID); p != "" {
			return p
		}
		return addr
	}
}

// peerAddr returns the node's host address as reported by the swarm raft peer
// list, or "" when it is not listed or the lookup failed. Only managers appear
// there — which covers every node that can report "0.0.0.0", since that is a
// property of the leader and leaders are always managers.
//
// The list costs one Info call, so it is cached — but only a success is: a
// failed lookup (the caller's context was cancelled by a view switch, the
// manager hiccuped) is retried after peersRetry rather than blanking the
// addresses for the whole session, which the TUI and MCP keep one Resolver
// for. A cached list is refreshed after peersTTL so a long session notices
// changed manager addresses. The call runs on its own bounded context so it
// does not die with the request that happened to trigger it.
func (r *Resolver) peerAddr(ctx context.Context, nodeID string) string {
	r.peersMu.Lock()
	defer r.peersMu.Unlock()
	now := time.Now()
	switch {
	case r.peers != nil && now.Sub(r.peersAt) < peersTTL:
	case !r.peersFailAt.IsZero() && now.Sub(r.peersFailAt) < r.peersRetry:
	default:
		ictx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		res, err := r.cli.Info(ictx, client.InfoOptions{})
		cancel()
		if err != nil {
			r.peersFailAt = now // keep any older list; lookups below use it
			break
		}
		peers := make(map[string]string, len(res.Info.Swarm.RemoteManagers))
		for _, p := range res.Info.Swarm.RemoteManagers {
			if h := hostOnly(p.Addr); usableAddr(h) {
				peers[p.NodeID] = h
			}
		}
		r.peers, r.peersAt, r.peersFailAt = peers, now, time.Time{}
	}
	return r.peers[nodeID]
}

// hostOnly strips the port from a peer address ("10.0.1.5:2377" -> "10.0.1.5",
// "[fd00::5]:2377" -> "fd00::5"), tolerating an address that carries no port.
func hostOnly(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(addr); err == nil {
		return h
	}
	return addr
}

// usableAddr reports whether addr is a routable dial target. The Swarm
// wildcard/empty advertise addresses route to the local host, not the node.
func usableAddr(addr string) bool {
	switch strings.TrimSpace(addr) {
	case "", "0.0.0.0", "::", "[::]":
		return false
	}
	return true
}

// containerID extracts the full container ID from a task, tolerating the nil
// ContainerStatus of a task whose container is not up yet.
func containerID(t swarm.Task) string {
	if t.Status.ContainerStatus == nil {
		return ""
	}
	return t.Status.ContainerStatus.ContainerID
}
