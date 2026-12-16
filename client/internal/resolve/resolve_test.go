// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package resolve

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/api/types/system"
)

// fakeDocker is an in-memory DockerClient honoring the filters the resolver uses
// (name, service, id, desired-state).
type fakeDocker struct {
	services []swarm.Service
	tasks    []swarm.Task
	nodes    map[string]swarm.Node
	peers    []swarm.Peer // raft peer list returned by Info
	infoErr  error
	infoCals int   // how many times Info was called
	svcErr   error // returned by ServiceList when set
}

func (f *fakeDocker) Info(_ context.Context, _ client.InfoOptions) (client.SystemInfoResult, error) {
	f.infoCals++
	if f.infoErr != nil {
		return client.SystemInfoResult{}, f.infoErr
	}
	return client.SystemInfoResult{Info: system.Info{Swarm: swarm.Info{RemoteManagers: f.peers}}}, nil
}

func (f *fakeDocker) ServiceList(_ context.Context, opts client.ServiceListOptions) (client.ServiceListResult, error) {
	if f.svcErr != nil {
		return client.ServiceListResult{}, f.svcErr
	}
	name := first(filterValues(opts.Filters, "name"))
	var out []swarm.Service
	for _, s := range f.services {
		if name == "" || contains(s.Spec.Name, name) {
			out = append(out, s)
		}
	}
	return client.ServiceListResult{Items: out}, nil
}

func (f *fakeDocker) TaskList(_ context.Context, opts client.TaskListOptions) (client.TaskListResult, error) {
	id := first(filterValues(opts.Filters, "id"))
	service := first(filterValues(opts.Filters, "service"))
	desired := first(filterValues(opts.Filters, "desired-state"))
	var out []swarm.Task
	for _, t := range f.tasks {
		if id != "" && !strings.HasPrefix(t.ID, id) { // the engine's id filter is a prefix match
			continue
		}
		if service != "" && t.ServiceID != service {
			continue
		}
		if desired != "" && string(t.DesiredState) != desired {
			continue
		}
		out = append(out, t)
	}
	return client.TaskListResult{Items: out}, nil
}

func (f *fakeDocker) NodeInspect(_ context.Context, id string, _ client.NodeInspectOptions) (client.NodeInspectResult, error) {
	n, ok := f.nodes[id]
	if !ok {
		return client.NodeInspectResult{}, errors.New("node not found")
	}
	return client.NodeInspectResult{Node: n}, nil
}

func (f *fakeDocker) NodeList(_ context.Context, _ client.NodeListOptions) (client.NodeListResult, error) {
	var out []swarm.Node
	for _, n := range f.nodes {
		out = append(out, n)
	}
	return client.NodeListResult{Items: out}, nil
}

// filterValues lists the values set for one filter term, sorted.
func filterValues(f client.Filters, term string) []string {
	var out []string
	for v := range f[term] {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

func first(s []string) string {
	if len(s) == 0 {
		return ""
	}
	return s[0]
}
func contains(hay, needle string) bool {
	return len(needle) == 0 || (len(hay) >= len(needle) && indexOf(hay, needle) >= 0)
}
func indexOf(hay, needle string) int {
	for i := 0; i+len(needle) <= len(hay); i++ {
		if hay[i:i+len(needle)] == needle {
			return i
		}
	}
	return -1
}

func node(id, host, addr string) swarm.Node {
	n := swarm.Node{ID: id}
	n.Description.Hostname = host
	n.Status.Addr = addr
	n.Status.State = swarm.NodeStateReady
	return n
}

func task(id, serviceID, nodeID string, slot int, containerID string) swarm.Task {
	t := swarm.Task{ID: id, ServiceID: serviceID, NodeID: nodeID, Slot: slot}
	t.DesiredState = swarm.TaskStateRunning
	t.Status.State = swarm.TaskStateRunning
	t.Status.Timestamp = time.Now().Add(-5 * time.Minute)
	if containerID != "" {
		t.Status.ContainerStatus = &swarm.ContainerStatus{ContainerID: containerID}
	}
	return t
}

func svc(id, name string) swarm.Service {
	s := swarm.Service{ID: id}
	s.Spec.Name = name
	return s
}

func newFake() *fakeDocker {
	return &fakeDocker{
		services: []swarm.Service{svc("svc-web", "web"), svc("svc-db", "db")},
		nodes: map[string]swarm.Node{
			"node-a": node("node-a", "host-a", "10.0.0.1"),
			"node-b": node("node-b", "host-b", "10.0.0.2"),
		},
	}
}

func TestCandidatesPopulatesServiceAndNodeAddr(t *testing.T) {
	f := newFake()
	f.tasks = []swarm.Task{
		task("t1", "svc-web", "node-a", 1, "cWEB"),
		task("t2", "svc-db", "node-b", 1, "cDB"),
	}
	r := New(f, AddrHostname)

	cands, err := r.Candidates(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) != 2 {
		t.Fatalf("want 2 candidates, got %d", len(cands))
	}
	by := map[string]Candidate{}
	for _, c := range cands {
		by[c.ContainerID] = c
	}
	if web := by["cWEB"]; web.Service != "web" || web.NodeName != "host-a" || web.NodeAddr != "10.0.0.1" {
		t.Errorf("web candidate wrong: service=%q node=%q addr=%q", web.Service, web.NodeName, web.NodeAddr)
	}
	if db := by["cDB"]; db.Service != "db" || db.NodeAddr != "10.0.0.2" {
		t.Errorf("db candidate wrong: service=%q addr=%q", db.Service, db.NodeAddr)
	}
}

// A node reporting "0.0.0.0" that is not in the raft peer list (or whose peer
// lookup failed) still degrades to the hostname — the last resort.
func TestDialHost_IPModeFallsBackWhenAddrUnusable(t *testing.T) {
	f := newFake()
	f.nodes["node-z"] = node("node-z", "host-z", "0.0.0.0") // leader: no observed remote addr
	f.tasks = []swarm.Task{task("t1", "svc-db", "node-z", 1, "cZ")}
	r := New(f, AddrIP)

	ep, err := r.Resolve(context.Background(), Request{Target: "db"})
	if err != nil {
		t.Fatal(err)
	}
	if ep.DialHost != "host-z" {
		t.Errorf("dial host = %q, want host-z (fallback from 0.0.0.0)", ep.DialHost)
	}
}

// The leader reports Status.Addr "0.0.0.0" because swarm has no remote agent
// session to observe for itself. Its real address is in the raft peer list, and
// -addr-mode ip must use it rather than degrade to a hostname the operator may
// not be able to resolve.
func TestDialHost_IPModeRecoversLeaderAddrFromRaftPeers(t *testing.T) {
	f := newFake()
	f.nodes["node-z"] = node("node-z", "host-z", "0.0.0.0")
	f.peers = []swarm.Peer{
		{NodeID: "node-a", Addr: "10.0.1.2:2377"},
		{NodeID: "node-z", Addr: "10.0.1.5:2377"},
	}
	f.tasks = []swarm.Task{task("t1", "svc-db", "node-z", 1, "cZ")}
	r := New(f, AddrIP)

	ep, err := r.Resolve(context.Background(), Request{Target: "db"})
	if err != nil {
		t.Fatal(err)
	}
	if ep.DialHost != "10.0.1.5" {
		t.Errorf("dial host = %q, want 10.0.1.5 (recovered from raft peers)", ep.DialHost)
	}
}

// A peer entry that is itself unusable must not win over the hostname.
func TestDialHost_IPModeIgnoresUnusablePeerAddr(t *testing.T) {
	f := newFake()
	f.nodes["node-z"] = node("node-z", "host-z", "0.0.0.0")
	f.peers = []swarm.Peer{{NodeID: "node-z", Addr: "0.0.0.0:2377"}}
	f.tasks = []swarm.Task{task("t1", "svc-db", "node-z", 1, "cZ")}
	r := New(f, AddrIP)

	ep, err := r.Resolve(context.Background(), Request{Target: "db"})
	if err != nil {
		t.Fatal(err)
	}
	if ep.DialHost != "host-z" {
		t.Errorf("dial host = %q, want host-z", ep.DialHost)
	}
}

// A failing Info must not break resolution — it just costs the recovery.
func TestDialHost_IPModeToleratesInfoError(t *testing.T) {
	f := newFake()
	f.nodes["node-z"] = node("node-z", "host-z", "0.0.0.0")
	f.infoErr = errors.New("manager unreachable")
	f.tasks = []swarm.Task{task("t1", "svc-db", "node-z", 1, "cZ")}
	r := New(f, AddrIP)

	ep, err := r.Resolve(context.Background(), Request{Target: "db"})
	if err != nil {
		t.Fatal(err)
	}
	if ep.DialHost != "host-z" {
		t.Errorf("dial host = %q, want host-z", ep.DialHost)
	}
}

// The peer list costs one Info call per Resolver, however many nodes need it.
func TestDialHost_PeerListFetchedOnce(t *testing.T) {
	f := newFake()
	f.nodes["node-y"] = node("node-y", "host-y", "0.0.0.0")
	f.nodes["node-z"] = node("node-z", "host-z", "0.0.0.0")
	f.peers = []swarm.Peer{
		{NodeID: "node-y", Addr: "10.0.1.4:2377"},
		{NodeID: "node-z", Addr: "10.0.1.5:2377"},
	}
	r := New(f, AddrIP)

	nodes, err := r.Nodes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) == 0 {
		t.Fatal("no nodes returned")
	}
	if f.infoCals != 1 {
		t.Errorf("Info called %d times, want 1", f.infoCals)
	}
}

func TestHostOnly(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"10.0.1.5:2377", "10.0.1.5"},
		{"10.0.1.5", "10.0.1.5"},
		{"[fd00::5]:2377", "fd00::5"},
		{"  10.0.1.5:2377  ", "10.0.1.5"},
		{"", ""},
	} {
		if got := hostOnly(tc.in); got != tc.want {
			t.Errorf("hostOnly(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestDialHost_IPModeUsesRealAddr(t *testing.T) {
	f := newFake()
	f.tasks = []swarm.Task{task("t1", "svc-db", "node-a", 1, "cA")}
	r := New(f, AddrIP)

	ep, err := r.Resolve(context.Background(), Request{Target: "db"})
	if err != nil {
		t.Fatal(err)
	}
	if ep.DialHost != "10.0.0.1" {
		t.Errorf("dial host = %q, want 10.0.0.1", ep.DialHost)
	}
}

func TestResolveSingleTask(t *testing.T) {
	f := newFake()
	f.tasks = []swarm.Task{task("t1", "svc-db", "node-a", 1, "containerDB")}
	r := New(f, AddrHostname)

	ep, err := r.Resolve(context.Background(), Request{Target: "db"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ep.ContainerID != "containerDB" {
		t.Errorf("container = %q, want containerDB", ep.ContainerID)
	}
	if ep.DialHost != "host-a" {
		t.Errorf("dial host = %q, want host-a", ep.DialHost)
	}
}

func TestResolveMultipleIsAmbiguous(t *testing.T) {
	f := newFake()
	f.tasks = []swarm.Task{
		task("t1", "svc-web", "node-a", 1, "c1"),
		task("t2", "svc-web", "node-b", 2, "c2"),
	}
	r := New(f, AddrHostname)

	_, err := r.Resolve(context.Background(), Request{Target: "web"})
	var amb *AmbiguousError
	if !errors.As(err, &amb) {
		t.Fatalf("want AmbiguousError, got %v", err)
	}
	if len(amb.Candidates) != 2 {
		t.Fatalf("want 2 candidates, got %d", len(amb.Candidates))
	}
}

func TestResolveNoRunningTask(t *testing.T) {
	f := newFake()
	r := New(f, AddrHostname)
	_, err := r.Resolve(context.Background(), Request{Target: "web"})
	if err == nil {
		t.Fatal("want error for no running task")
	}
	if _, ok := err.(*AmbiguousError); ok {
		t.Fatal("should not be ambiguous when there are zero tasks")
	}
}

func TestResolveServiceSlot(t *testing.T) {
	f := newFake()
	f.tasks = []swarm.Task{
		task("t1", "svc-web", "node-a", 1, "c1"),
		task("t2", "svc-web", "node-b", 2, "c2"),
	}
	r := New(f, AddrHostname)

	ep, err := r.Resolve(context.Background(), Request{Target: "web.2"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ep.ContainerID != "c2" || ep.DialHost != "host-b" {
		t.Errorf("got container=%q host=%q, want c2/host-b", ep.ContainerID, ep.DialHost)
	}
}

func TestResolveTaskID(t *testing.T) {
	f := newFake()
	f.tasks = []swarm.Task{task("task-xyz", "svc-web", "node-b", 3, "cxyz")}
	r := New(f, AddrHostname)

	ep, err := r.Resolve(context.Background(), Request{Target: "task-xyz"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ep.ContainerID != "cxyz" {
		t.Errorf("container = %q, want cxyz", ep.ContainerID)
	}
}

func TestResolveAddrModeIP(t *testing.T) {
	f := newFake()
	f.tasks = []swarm.Task{task("t1", "svc-db", "node-a", 1, "cdb")}
	r := New(f, AddrIP)

	ep, err := r.Resolve(context.Background(), Request{Target: "db"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ep.DialHost != "10.0.0.1" {
		t.Errorf("dial host = %q, want 10.0.0.1", ep.DialHost)
	}
}

func TestResolveContainerIDNeedsNode(t *testing.T) {
	f := newFake()
	r := New(f, AddrHostname)
	_, err := r.Resolve(context.Background(), Request{Target: "deadbeefcafe"})
	if err == nil || !strings.Contains(err.Error(), "pass --node") {
		t.Fatalf("err = %v, want one asking for --node", err)
	}
}

// A name that can't be a container ID is reported as unknown, with ps as the
// way on — not as a container whose node is missing.
func TestResolveUnknownNameNoNodeHint(t *testing.T) {
	r := New(newFake(), AddrHostname)
	for _, target := range []string{"wbe", "wbe.2", "Deadbeef"} {
		_, err := r.Resolve(context.Background(), Request{Target: target})
		if err == nil {
			t.Fatalf("%s: want error", target)
		}
		msg := err.Error()
		if !strings.Contains(msg, "no such service, task or container") || !strings.Contains(msg, "swarmshell ps") || strings.Contains(msg, "--node") {
			t.Errorf("%s: err = %q", target, msg)
		}
	}
}

// A manager error while looking up the service is returned, not taken for "no
// such service" and passed on to the container lookup.
func TestResolveServiceListErrorReturned(t *testing.T) {
	f := newFake()
	f.svcErr = errors.New("manager unavailable")
	r := New(f, AddrHostname)
	for _, target := range []string{"web", "web.1"} {
		if _, err := r.Resolve(context.Background(), Request{Target: target}); err == nil || !strings.Contains(err.Error(), "manager unavailable") {
			t.Errorf("%s: err = %v, want the manager error", target, err)
		}
	}
}

func TestResolveContainerIDWithNodeHint(t *testing.T) {
	f := newFake()
	r := New(f, AddrHostname)
	ep, err := r.Resolve(context.Background(), Request{Target: "deadbeefcafe", NodeHint: "node-b"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ep.DialHost != "host-b" || ep.ContainerID != "deadbeefcafe" {
		t.Errorf("got host=%q container=%q, want host-b/deadbeefcafe", ep.DialHost, ep.ContainerID)
	}
}

// svcStatus builds a service carrying the manager's ServiceStatus shortcut.
func svcStatus(id, name string, running, desired uint64, global bool) swarm.Service {
	s := svc(id, name)
	s.ServiceStatus = &swarm.ServiceStatus{RunningTasks: running, DesiredTasks: desired}
	if global {
		s.Spec.Mode.Global = &swarm.GlobalService{}
	}
	return s
}

func TestServicesUsesServiceStatus(t *testing.T) {
	f := newFake()
	f.services = []swarm.Service{
		svcStatus("s-web", "web", 3, 3, false),     // healthy
		svcStatus("s-api", "api", 1, 3, false),     // partial
		svcStatus("s-db", "db", 0, 3, false),       // down
		svcStatus("s-cache", "cache", 0, 0, false), // scaled to zero
		svcStatus("s-agent", "agent", 2, 2, true),  // global
	}
	r := New(f, AddrHostname)
	got, err := r.Services(context.Background())
	if err != nil {
		t.Fatalf("Services: %v", err)
	}
	// Sorted by name.
	want := []Service{
		{Name: "agent", Running: 2, Desired: 2, Global: true, Mode: "global"},
		{Name: "api", Running: 1, Desired: 3, Mode: "replicated"},
		{Name: "cache", Running: 0, Desired: 0, Mode: "replicated"},
		{Name: "db", Running: 0, Desired: 3, Mode: "replicated"},
		{Name: "web", Running: 3, Desired: 3, Mode: "replicated"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d services, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		if !reflect.DeepEqual(got[i], w) {
			t.Errorf("service[%d] = %+v, want %+v", i, got[i], w)
		}
	}
}

func TestServiceMode(t *testing.T) {
	cases := []struct {
		m    swarm.ServiceMode
		want string
	}{
		{swarm.ServiceMode{Global: &swarm.GlobalService{}}, "global"},
		{swarm.ServiceMode{GlobalJob: &swarm.GlobalJob{}}, "global-job"},
		{swarm.ServiceMode{ReplicatedJob: &swarm.ReplicatedJob{}}, "replicated-job"},
		{swarm.ServiceMode{}, "replicated"},
	}
	for _, c := range cases {
		if got := serviceMode(c.m); got != c.want {
			t.Errorf("serviceMode(%+v) = %q, want %q", c.m, got, c.want)
		}
	}
}

func TestServiceImage(t *testing.T) {
	if got := serviceImage(nil); got != "" {
		t.Errorf("serviceImage(nil) = %q, want empty", got)
	}
	// The @sha256 digest is stripped for display.
	if got, want := serviceImage(&swarm.ContainerSpec{Image: "nginx:1.27@sha256:deadbeef"}), "nginx:1.27"; got != want {
		t.Errorf("serviceImage = %q, want %q", got, want)
	}
	if got, want := serviceImage(&swarm.ContainerSpec{Image: "postgres:15"}), "postgres:15"; got != want {
		t.Errorf("serviceImage = %q, want %q", got, want)
	}
}

func TestServicePorts(t *testing.T) {
	ports := []swarm.PortConfig{
		{PublishedPort: 8080, TargetPort: 80, Protocol: "tcp", PublishMode: swarm.PortConfigPublishModeIngress},
		{PublishedPort: 5353, TargetPort: 53, Protocol: "udp", PublishMode: swarm.PortConfigPublishModeHost},
		{PublishedPort: 0, TargetPort: 9000}, // unpublished → skipped
	}
	if got, want := servicePorts(ports), "*:8080->80/tcp, 5353->53/udp"; got != want {
		t.Errorf("servicePorts = %q, want %q", got, want)
	}
	if got := servicePorts(nil); got != "" {
		t.Errorf("servicePorts(nil) = %q, want empty", got)
	}
}

func TestServicesFallbackWithoutStatus(t *testing.T) {
	f := newFake()
	// No ServiceStatus: a replicated service with replicas=2, one task running.
	rep := svc("s-web", "web")
	two := uint64(2)
	rep.Spec.Mode.Replicated = &swarm.ReplicatedService{Replicas: &two}
	f.services = []swarm.Service{rep}
	f.tasks = []swarm.Task{
		task("t1", "s-web", "node-a", 1, "cWEB"), // running with a container
		task("t2", "s-web", "node-b", 2, ""),     // scheduled, no container yet
	}
	// task() sets state Running via helper? ensure Status.State is running.
	for i := range f.tasks {
		f.tasks[i].Status.State = swarm.TaskStateRunning
	}
	r := New(f, AddrHostname)
	got, err := r.Services(context.Background())
	if err != nil {
		t.Fatalf("Services: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("want 1 service, got %+v", got)
	}
	if got[0].Desired != 2 || got[0].Running != 1 {
		t.Errorf("fallback counts = %d/%d, want 1/2", got[0].Running, got[0].Desired)
	}
}

// Services must carry the stack label so the UI can group by stack; a service
// without the label reports an empty stack, not a made-up one.
func TestServicesCarriesStackLabel(t *testing.T) {
	f := newFake()
	stacked := svcStatus("s-web", "web", 1, 1, false)
	stacked.Spec.Labels = map[string]string{"com.docker.stack.namespace": "shop"}
	f.services = []swarm.Service{stacked, svcStatus("s-lone", "lone", 1, 1, false)}

	got, err := New(f, AddrHostname).Services(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]string{}
	for _, s := range got {
		by[s.Name] = s.Stack
	}
	if by["web"] != "shop" {
		t.Errorf("web stack = %q, want shop", by["web"])
	}
	if by["lone"] != "" {
		t.Errorf("lone stack = %q, want empty", by["lone"])
	}
}

// A finished job is the case that broke: swarm reports a replicated job's
// desired count as its MaxConcurrent, so a job that ran to completion has zero
// tasks running against a desired count of one — the counters of an outage, for
// a success. The completions are the only pair that says what happened.
func TestServicesReportsJobCompletions(t *testing.T) {
	f := newFake()
	total, concurrent := uint64(5), uint64(2)
	job := svcStatus("s-backup", "backup", 0, 2, false)
	job.Spec.Mode = swarm.ServiceMode{ReplicatedJob: &swarm.ReplicatedJob{
		MaxConcurrent: &concurrent, TotalCompletions: &total,
	}}
	job.ServiceStatus.CompletedTasks = 5
	f.services = []swarm.Service{job}

	got, err := New(f, AddrHostname).Services(context.Background())
	if err != nil {
		t.Fatalf("Services: %v", err)
	}
	if got[0].Mode != ModeReplicatedJob || !got[0].IsJob() {
		t.Fatalf("mode = %q, want a job", got[0].Mode)
	}
	if got[0].Completed != 5 || got[0].JobTotal != 5 {
		t.Errorf("completions = %d/%d, want 5/5", got[0].Completed, got[0].JobTotal)
	}
	if have, want := got[0].Progress(); have != 5 || want != 5 {
		t.Errorf("Progress() = %d/%d, want 5/5 — a finished job must not read as 0/2", have, want)
	}
}

// Without TotalCompletions the API's documented default is MaxConcurrent, and
// without either it is one completion.
func TestServicesJobTotalDefaults(t *testing.T) {
	concurrent := uint64(3)
	cases := map[string]struct {
		mode *swarm.ReplicatedJob
		want int
	}{
		"max concurrent": {&swarm.ReplicatedJob{MaxConcurrent: &concurrent}, 3},
		"neither set":    {&swarm.ReplicatedJob{}, 1},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFake()
			job := svcStatus("s-j", "j", 0, 0, false)
			job.Spec.Mode = swarm.ServiceMode{ReplicatedJob: c.mode}
			f.services = []swarm.Service{job}
			got, err := New(f, AddrHostname).Services(context.Background())
			if err != nil {
				t.Fatalf("Services: %v", err)
			}
			if got[0].JobTotal != c.want {
				t.Errorf("JobTotal = %d, want %d", got[0].JobTotal, c.want)
			}
		})
	}
}

// A global job has no total in its spec — swarm reports what is still to finish
// — so the total is what is left plus what is already done.
func TestServicesGlobalJobTotalIsOutstandingPlusDone(t *testing.T) {
	f := newFake()
	job := svcStatus("s-scan", "scan", 1, 2, false) // 2 tasks still to finish
	job.Spec.Mode = swarm.ServiceMode{GlobalJob: &swarm.GlobalJob{}}
	job.ServiceStatus.CompletedTasks = 1
	f.services = []swarm.Service{job}

	got, err := New(f, AddrHostname).Services(context.Background())
	if err != nil {
		t.Fatalf("Services: %v", err)
	}
	if got[0].Mode != ModeGlobalJob || got[0].JobTotal != 3 || got[0].Completed != 1 {
		t.Errorf("global job = %s %d/%d, want global-job 1/3",
			got[0].Mode, got[0].Completed, got[0].JobTotal)
	}
}

// The fallback path (no ServiceStatus from the manager) has to scope a job's
// tasks to its current execution: swarm keeps the tasks of every earlier run,
// and counting them would report a nightly backup as having completed sixty
// times.
func TestServicesFallbackCountsOnlyTheCurrentJobIteration(t *testing.T) {
	f := newFake()
	total := uint64(2)
	job := svc("s-backup", "backup")
	job.Spec.Mode = swarm.ServiceMode{ReplicatedJob: &swarm.ReplicatedJob{TotalCompletions: &total}}
	job.JobStatus = &swarm.JobStatus{JobIteration: swarm.Version{Index: 7}}
	f.services = []swarm.Service{job}

	old, now := swarm.Version{Index: 6}, swarm.Version{Index: 7}
	mk := func(id string, iter swarm.Version, state swarm.TaskState) swarm.Task {
		t := task(id, "s-backup", "node-a", 1, "c"+id)
		t.JobIteration = &iter
		t.Status.State = state
		return t
	}
	f.tasks = []swarm.Task{
		mk("t1", old, swarm.TaskStateComplete), // yesterday's run
		mk("t2", old, swarm.TaskStateComplete),
		mk("t3", now, swarm.TaskStateComplete),
		mk("t4", now, swarm.TaskStateRunning),
	}

	got, err := New(f, AddrHostname).Services(context.Background())
	if err != nil {
		t.Fatalf("Services: %v", err)
	}
	if got[0].Completed != 1 || got[0].JobTotal != 2 {
		t.Errorf("completions = %d/%d, want 1/2 (this run only)", got[0].Completed, got[0].JobTotal)
	}
	if got[0].Running != 1 {
		t.Errorf("Running = %d, want 1", got[0].Running)
	}
}

// The fallback for a global service: desired is every task not told to shut
// down, running only those running with a container.
func TestServicesFallbackCountsGlobalTasks(t *testing.T) {
	f := newFake()
	g := svc("s-agent", "agent")
	g.Spec.Mode = swarm.ServiceMode{Global: &swarm.GlobalService{}}
	f.services = []swarm.Service{g}
	running := task("t1", "s-agent", "node-a", 0, "c1")
	running.Status.State = swarm.TaskStateRunning
	starting := task("t2", "s-agent", "node-b", 0, "")
	starting.Status.State = swarm.TaskStateStarting
	gone := task("t3", "s-agent", "node-c", 0, "c3")
	gone.DesiredState = swarm.TaskStateShutdown
	gone.Status.State = swarm.TaskStateShutdown
	f.tasks = []swarm.Task{running, starting, gone}

	got, err := New(f, AddrHostname).Services(context.Background())
	if err != nil {
		t.Fatalf("Services: %v", err)
	}
	if got[0].Running != 1 || got[0].Desired != 2 {
		t.Errorf("global = %d/%d, want 1/2", got[0].Running, got[0].Desired)
	}
}

// A long-running service keeps the counters it always had.
func TestProgressIsRunningDesiredForAService(t *testing.T) {
	s := Service{Mode: ModeReplicated, Running: 1, Desired: 3}
	if have, want := s.Progress(); have != 1 || want != 3 {
		t.Errorf("Progress() = %d/%d, want 1/3", have, want)
	}
	if s.IsJob() {
		t.Error("a replicated service is not a job")
	}
}

func TestResolveNoRunningTaskIsTyped(t *testing.T) {
	r := New(newFake(), AddrHostname)
	_, err := r.Resolve(context.Background(), Request{Target: "web.2"})
	var nr *NoRunningTaskError
	if !errors.As(err, &nr) || nr.Service != "web" || nr.Slot != 2 {
		t.Fatalf("want NoRunningTaskError for web.2, got %v", err)
	}
}

// failedTask is a task that ran a container and exited, age ago.
func failedTask(id, nodeID string, slot int, containerID string, age time.Duration) swarm.Task {
	t := task(id, "svc-web", nodeID, slot, containerID)
	t.DesiredState = swarm.TaskStateShutdown
	t.Status.State = swarm.TaskStateFailed
	t.Status.Err = "task: non-zero exit (1)"
	t.Status.Timestamp = time.Now().Add(-age)
	return t
}

// A crash-looping service: the newest task is still preparing and has no
// container; per slot the newest task that has one is the one to read.
func TestLastExitedNewestContainerPerSlot(t *testing.T) {
	f := newFake()
	pending := task("t-new", "svc-web", "node-a", 1, "")
	pending.Status.State = swarm.TaskStatePreparing
	pending.Status.Timestamp = time.Now()
	f.tasks = []swarm.Task{
		failedTask("t1-old", "node-a", 1, "cOLD", 30*time.Second),
		pending,
		failedTask("t1-new", "node-a", 1, "cNEW", 5*time.Second),
		failedTask("t2", "node-b", 2, "cTWO", 10*time.Second),
	}
	r := New(f, AddrHostname)

	cands, reason, err := r.LastExited(context.Background(), "web", 0)
	if err != nil {
		t.Fatal(err)
	}
	if reason != "preparing" {
		t.Errorf("reason = %q, want the newest task's state", reason)
	}
	if len(cands) != 2 || cands[0].ContainerID != "cNEW" || cands[1].ContainerID != "cTWO" {
		t.Fatalf("want cNEW (slot 1) and cTWO (slot 2), got %+v", cands)
	}
	if c := cands[0]; c.Service != "web" || c.State != "failed" || c.Err != "task: non-zero exit (1)" || c.NodeName != "host-a" {
		t.Errorf("candidate fields wrong: %+v", c)
	}

	cands, _, _ = r.LastExited(context.Background(), "web", 2)
	if len(cands) != 1 || cands[0].ContainerID != "cTWO" {
		t.Fatalf("slot 2 only: got %+v", cands)
	}
}

// No task ever got a container (image pull failure): no candidates, and the
// task error is the explanation.
func TestLastExitedNoContainerGivesReason(t *testing.T) {
	f := newFake()
	rej := task("t1", "svc-web", "node-a", 1, "")
	rej.Status.State = swarm.TaskStateRejected
	rej.Status.Err = "No such image: nope:1"
	f.tasks = []swarm.Task{rej}
	cands, reason, err := New(f, AddrHostname).LastExited(context.Background(), "web", 0)
	if err != nil || len(cands) != 0 {
		t.Fatalf("want no candidates, got %+v, %v", cands, err)
	}
	if reason != "rejected: No such image: nope:1" {
		t.Errorf("reason = %q", reason)
	}
}

// Services must not run the security scanner. Most of its callers never read a
// finding, and the scan used to be computed for all of them on every refresh;
// the choice now belongs to the call site.
func TestOnlyServicesWithRisksScans(t *testing.T) {
	var svc swarm.Service
	svc.ID = "s1"
	svc.Spec.Name = "web"
	// Something every analyzer set flags: no user, no resource limits, a
	// floating tag.
	svc.Spec.TaskTemplate.ContainerSpec = &swarm.ContainerSpec{Image: "nginx:latest"}
	svc.Spec.Mode.Global = &swarm.GlobalService{}
	f := newFake()
	f.services = []swarm.Service{svc}
	r := New(f, AddrHostname)

	plain, err := r.Services(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(plain) != 1 || len(plain[0].Risks) != 0 {
		t.Errorf("Services filled Risks: %+v", plain)
	}

	scanned, err := r.ServicesWithRisks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(scanned) != 1 || len(scanned[0].Risks) == 0 {
		t.Errorf("ServicesWithRisks returned no findings for %+v", scanned)
	}
}
