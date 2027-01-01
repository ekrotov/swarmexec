// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

// Package server implements the Agent gRPC service defined in CONTRACT.md:
// container discovery, the interactive exec bridge, logs and container events,
// port forwarding, volumes, images, resource stats, prune and version.
//
// It holds the handlers and their wiring. The subsystems behind them live in
// sibling packages that know nothing of the Server — each takes the narrow
// Docker subset or callback it needs, and New wires them: the node caps
// (limits), the forward sidecar pool (muxpool), the volume-size cache
// (volsize), the stats sampler (statsampler), the reclaim measurement
// (reclaim), the prune schedule (scheduler) and the prune category table
// (prunecat).
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"swarmshell/agent/internal/safego"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"swarmshell/agent/internal/audit"
	"swarmshell/agent/internal/auth"
	"swarmshell/agent/internal/limits"
	"swarmshell/agent/internal/muxpool"
	"swarmshell/agent/internal/reclaim"
	"swarmshell/agent/internal/scheduler"
	"swarmshell/agent/internal/statsampler"
	"swarmshell/agent/internal/volsize"
	"swarmshell/internal/authmeta"
	"swarmshell/internal/pb"
)

// Options tunes per-session behavior.
type Options struct {
	// IdleTimeout aborts a session after this much inactivity in both
	// directions. Zero disables the check (interactive shells idle legitimately).
	IdleTimeout time.Duration
	// MaxSessionTime aborts a session after this total duration. Zero disables.
	MaxSessionTime time.Duration
	// SecretAuth selects lenient identity resolution: when no client certificate
	// is required (self-signed + shared-secret mode), the audit identity falls
	// back to a client-supplied operator header or "anonymous" instead of
	// failing. Leave false for CA-verified mTLS, where a cert CN is mandatory.
	SecretAuth bool
	// ForwardImage overrides the image port-forward sidecars run from. Empty
	// means "the agent's own image", discovered by self-inspection, which is
	// right on every normal deployment: it is already present on the node, so a
	// forward never blocks on a registry pull.
	ForwardImage string
	// VolumeSizeInterval sets the volume-size cache's periodic rescan interval.
	// Zero uses the default (volsize.DefaultInterval).
	VolumeSizeInterval time.Duration
	// SysfsPath is where the host's sysfs is mounted, read-only, so the agent
	// can report the node's own link MTUs (hostlink.DefaultSysfs). Empty, or a
	// path that is not there, means the agent reports no links and every
	// caller treats the underlay as unknown — which is the honest answer: the
	// agent's own namespace would say 1500, and 1500 is already what Docker
	// assumes.
	SysfsPath string
	// StatsInterval sets how often the container-stats sampler takes a reading —
	// also the resolution of every CPU percentage, which is a delta between two
	// of them. Zero uses the default (statsampler.DefaultInterval).
	StatsInterval time.Duration
	// MaxStreams caps concurrent streams on this node: Exec, Logs, PortForward and WatchContainerEvents.
	// Zero uses the default (limits.DefaultMaxStreams); negative disables the cap.
	MaxStreams int
	// MaxForwardSidecars caps live port-forward sidecar containers on this node.
	// Zero uses the default (limits.DefaultMaxForwardSidecars); negative disables it.
	MaxForwardSidecars int
}

// Server is the Agent gRPC service implementation.
type Server struct {
	pb.UnimplementedAgentServer

	docker     DockerClient
	authz      auth.Authorizer
	audit      *audit.Logger
	log        *slog.Logger
	metrics    Metrics
	opts       Options
	sizeCache  *volsize.Cache       // serves ListVolumes(with_size) from memory
	statsCache *statsampler.Sampler // serves Stats from memory (see internal/statsampler)
	reclaim    *reclaim.Cache       // serves ReclaimStats from memory (see internal/reclaim)
	scheduler  *scheduler.Scheduler // the node's prune schedule (see internal/scheduler)

	// pruneMu serializes prunes, manual and scheduled (see runPrune).
	pruneMu sync.Mutex

	// identityFn extracts the authenticated client identity from the RPC
	// context. Overridable in tests; defaults to the mTLS peer CN.
	identityFn func(context.Context) (string, error)

	// draining is set during graceful shutdown; the stream gate rejects new
	// streams (Exec, Logs, PortForward, WatchContainerEvents).
	draining atomic.Bool
	// wg tracks every in-flight stream — exec sessions, port-forwards, log
	// streams and event watches — so shutdown can wait for them to drain and,
	// after a forced stop, for each to write its end-of-stream audit record.
	wg sync.WaitGroup

	// active counts the streams wg tracks, for the shutdown log.
	active atomic.Int64

	// streams caps concurrent streaming RPCs; sidecars caps the containers a
	// port-forward creates. Two limits because they bound different things: a
	// stream costs a goroutine, a sidecar costs a container on the node.
	streams  *limits.Limiter
	sidecars *limits.Limiter

	// muxes holds one port-forward sidecar per (container, port), shared by
	// every connection of that forward.
	muxes *muxpool.Pool

	// The agent's own image, resolved once by self-inspection and reused by
	// every port-forward sidecar. See forwardImage.
	forwardImageMu  sync.Mutex
	forwardImageVal string
}

// New constructs a Server. metrics may be nil, in which case a no-op sink is used.
func New(docker DockerClient, authz auth.Authorizer, auditLog *audit.Logger, log *slog.Logger, metrics Metrics, opts Options) *Server {
	if metrics == nil {
		metrics = NopMetrics{}
	}
	s := &Server{
		docker:  docker,
		authz:   authz,
		audit:   auditLog,
		log:     log,
		metrics: metrics,
		opts:    opts,
	}
	s.sizeCache = volsize.New(docker, log, opts.VolumeSizeInterval)
	s.statsCache = statsampler.New(docker, log, opts.StatsInterval)
	// The scheduler and the reclaim cache need each other: a scheduled run
	// makes the reclaim figures stale, and the figures use the schedule's age
	// filter. The scheduler is built first and reaches the cache through a
	// closure, which runs only once the background work has started.
	s.scheduler = scheduler.New(docker, s.runScheduledPrune, func() { s.reclaim.Kick() }, log)
	s.reclaim = reclaim.New(s.measureReclaim, s.sizeCache, s.scheduler, log)
	s.muxes = muxpool.New(s.openSidecar)
	s.streams = limits.New(limits.OrDefault(opts.MaxStreams, limits.DefaultMaxStreams), "streams", "-max-streams",
		func() { s.metrics.LimitRefused("streams") })
	s.sidecars = limits.New(limits.OrDefault(opts.MaxForwardSidecars, limits.DefaultMaxForwardSidecars),
		"port-forward sidecars", "-max-forward-sidecars",
		func() { s.metrics.LimitRefused("forward_sidecars") })
	if opts.SecretAuth {
		s.identityFn = identityFromContextLenient
	} else {
		s.identityFn = identityFromPeer
	}
	return s
}

// StartVolumeSizeCache launches the background volume-size cache: an initial
// scan, then reactive (volume create/destroy) and periodic refreshes, until ctx
// is cancelled. Call it once after New.
func (s *Server) StartVolumeSizeCache(ctx context.Context) {
	safego.Go(s.log, "volume size cache", func() { s.sizeCache.Run(ctx) })
}

// StartStatsCache launches the background container-stats sampler. Unlike the
// volume cache it only does work while a client is actually asking for stats
// (see statsampler), so an agent nobody is watching stays idle. Call it once
// after New.
func (s *Server) StartStatsCache(ctx context.Context) {
	safego.Go(s.log, "stats sampler", func() { s.statsCache.Run(ctx) })
}

// StartReclaimCache launches the background reclaim measurement: once shortly
// after start, then hourly, and after every prune. Call it once after New.
func (s *Server) StartReclaimCache(ctx context.Context) {
	safego.Go(s.log, "reclaim cache", func() { s.reclaim.Run(ctx) })
}

// StartPruneScheduler reads the schedule from the agent's own container labels
// and runs it until ctx ends. Invalid labels are logged and disable the
// schedule; they never stop the agent. Call it once after New.
func (s *Server) StartPruneScheduler(ctx context.Context) {
	s.scheduler.Start(ctx)
}

// ListContainers lists running containers on the local node, optionally
// filtered by a service-name or container-name substring.
//
// Authorized and audited like every other RPC, which it once was not. It is
// gated by transport auth either way, but skipping the policy hook meant the
// pluggable Authorizer could never restrict discovery — and discovery is what
// an operator needs before they can target anything: this call returns the
// container ids and service names that exec, logs and port-forward take as
// input. It is also the cheapest possible reconnaissance, since it inspects
// nothing.
//
// It does not go through s.authorize: that helper resolves the swarm service by
// inspecting a container, and this RPC has no container to inspect.
// authorizeUnary is the same identity → authorize → audit sequence without
// that step.
func (s *Server) ListContainers(ctx context.Context, req *pb.ListRequest) (*pb.ListResponse, error) {
	identity, err := s.authorizeUnary(ctx, auth.Request{Action: "container.list"})
	if err != nil {
		return nil, err
	}

	list, err := s.docker.ContainerList(ctx, client.ContainerListOptions{All: false})
	if err != nil {
		s.log.Error("ContainerList failed", "err", err)
		return nil, dockerStatus(err, "list containers")
	}

	filter := strings.TrimSpace(req.GetServiceFilter())
	resp := &pb.ListResponse{}
	for _, c := range list.Items {
		name := containerName(c.Names)
		service := c.Labels[swarmServiceLabel]
		if filter != "" && !strings.Contains(service, filter) && !strings.Contains(name, filter) {
			continue
		}
		resp.Containers = append(resp.Containers, &pb.ContainerInfo{
			Id:      c.ID,
			Name:    name,
			Service: service,
			Volumes: namedVolumes(c.Mounts),
			Ports:   tcpPorts(c.Ports),
		})
	}
	s.audit.ContainerList(identity, filter, len(resp.Containers))
	return resp, nil
}

// containerName returns the primary container name without its leading slash.
func containerName(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return strings.TrimPrefix(names[0], "/")
}

// namedVolumes returns the names of the named volumes a container mounts,
// ignoring bind mounts and anonymous/tmpfs mounts (which have no volume name).
func namedVolumes(mounts []container.MountPoint) []string {
	var out []string
	for _, m := range mounts {
		if m.Type == mount.TypeVolume && m.Name != "" {
			out = append(out, m.Name)
		}
	}
	return out
}

// tcpPorts returns the container-side TCP ports of a container summary,
// deduplicated and ascending — the suggestion list a client offers for a port
// forward.
//
// The summary lists a port once per host binding (IPv4 and IPv6 separately for
// a published port) and also lists ports that are only EXPOSEd, with no binding
// at all; PrivatePort is the container side in both cases, which is the side a
// forward targets. UDP and SCTP are dropped because PortForward is TCP only.
func tcpPorts(ports []container.PortSummary) []uint32 {
	var out []uint32
	for _, p := range ports {
		if p.PrivatePort == 0 || (p.Type != "" && !strings.EqualFold(p.Type, "tcp")) {
			continue
		}
		out = append(out, uint32(p.PrivatePort))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// authed is what the per-container gate learned: who asked, and the one
// inspect of the container it took the service, the effective exec user and the
// TTY flag from. Handlers that need the document again (kill, inspect) reuse it
// instead of inspecting a second time.
type authed struct {
	Identity string
	Service  string // "" when the container is not a swarm task or could not be inspected
	TTY      bool
	User     string // the effective exec user; "" for anything but an exec
	Inspect  client.ContainerInspectResult
	// InspectErr is why Inspect is empty; the authorization went ahead without it.
	InspectErr error
}

// effectiveExecUser is who an exec will run as: the requested user, else the
// container's configured one, else root (the Engine's default). The policy
// matches "users" against it, so a root shell without -u is still a root shell.
func effectiveExecUser(requested string, cfg *container.Config) string {
	switch {
	case requested != "":
		return requested
	case cfg != nil && cfg.User != "":
		return cfg.User
	default:
		return "root"
	}
}

// authorize is the per-RPC security gate shared by the container handlers
// (Exec/Logs/PortForward/events/kill/inspect): resolve the mTLS identity,
// inspect the container once, authorize req — whose action-specific fields
// (Action, ContainerID, and any of Cmd/User/TTY/Port) the caller has already
// set — audit the decision, and count a denial. It fills req.Identity,
// req.Service and, for an exec, req.EffectiveUser. A failed inspect
// is still authorized and audited (so a denial stays a denial and an unknown
// container is no oracle), but an allow is then turned into the inspect error:
// the service is unknown, so the policy cannot be applied in full. On failure it returns a ready gRPC
// status error so callers just `return err`.
// Keeping the sequence in one place stops the authorize/audit/deny order —
// and the audit of denied requests — from drifting between handlers.
func (s *Server) authorize(ctx context.Context, req auth.Request) (authed, error) {
	identity, err := s.identity(ctx)
	if err != nil {
		return authed{}, err
	}
	a := authed{Identity: identity}
	a.Inspect, a.InspectErr = s.docker.ContainerInspect(ctx, req.ContainerID, client.ContainerInspectOptions{})
	var cfg *container.Config
	if a.InspectErr != nil {
		s.log.Warn("ContainerInspect failed; service name unresolved", "container_id", req.ContainerID, "err", a.InspectErr)
	} else if cfg = a.Inspect.Container.Config; cfg != nil {
		a.Service, a.TTY = cfg.Labels[swarmServiceLabel], cfg.Tty
	}
	req.Identity = identity
	req.Service = a.Service
	if req.Action == "exec" {
		req.EffectiveUser = effectiveExecUser(req.User, cfg)
		a.User = req.EffectiveUser
	}
	req.ClientAddr = peerAddr(ctx)
	if reason, ok := s.decide(ctx, req); !ok {
		return authed{}, status.Errorf(codes.PermissionDenied, "authorization denied: %s", reason)
	}
	// Fail closed: with the service unknown, a rule scoped to services could
	// not have matched, so "allowed" above only means the rules that need no
	// service allowed it. The container could not be inspected, so the action
	// cannot take place anyway — say so instead of going on on a guess. The
	// decision was audited first, so a denial still reads as a denial.
	if a.InspectErr != nil {
		return authed{}, dockerStatus(a.InspectErr, "inspect container")
	}
	return a, nil
}

// authorizeUnary is the gate of the unary RPCs that act on the node rather than
// on one container (listings, volumes, images, stats, reclaim): resolve the
// identity, authorize req — whose Action and any Volume the caller has set —
// audit the decision and count a denial. It fills req.Identity and returns the
// identity, or a ready gRPC status error.
//
// One helper rather than the same nine lines in every handler: "every RPC is
// authorized and audited" is then a property of the code's shape, not of
// nobody ever forgetting a copy.
func (s *Server) authorizeUnary(ctx context.Context, req auth.Request) (string, error) {
	identity, err := s.identity(ctx)
	if err != nil {
		return "", err
	}
	req.Identity = identity
	req.ClientAddr = peerAddr(ctx)
	if reason, ok := s.decide(ctx, req); !ok {
		return "", status.Errorf(codes.PermissionDenied, "authorization denied: %s", reason)
	}
	return identity, nil
}

// identity resolves the caller's identity, as an Unauthenticated status error
// when there is none.
func (s *Server) identity(ctx context.Context) (string, error) {
	identity, err := s.identityFn(ctx)
	if err != nil {
		return "", authmeta.Unauthenticated(authmeta.ReasonIdentityUnavailable,
			fmt.Sprintf("client identity unavailable: %v", err))
	}
	return identity, nil
}

// polledActions are the read-only unary actions a client repeats on a timer
// (the TUI's refresh); their allow-records are throttled in the audit log.
var polledActions = map[string]bool{
	"stats.read": true, "volume.list": true, "image.list": true,
	"reclaim.read": true, "network.inspect": true, "container.list": true,
}

// userOf is the user an audit record names: the effective one the agent
// computed for an exec, else whatever the request asked for.
func userOf(req auth.Request) string {
	if req.EffectiveUser != "" {
		return req.EffectiveUser
	}
	return req.User
}

// decide asks the Authorizer about req (Identity already set), audits the
// decision with req's container and service, and counts a denial. It returns
// the Authorizer's reason and whether req is allowed. Every authorization in
// the agent goes through here, including each category of a Prune.
func (s *Server) decide(ctx context.Context, req auth.Request) (reason string, allowed bool) {
	decision := s.authz.Authorize(ctx, req)
	s.audit.AuthDecision(audit.AuthRecord{
		Identity: req.Identity, Action: req.Action, ContainerID: req.ContainerID,
		Service: req.Service, Port: req.Port, User: userOf(req), Volume: req.Volume,
		ClientAddr: req.ClientAddr, Allow: decision.Allow, Reason: decision.Reason,
		Polled: polledActions[req.Action],
	})
	if !decision.Allow {
		s.metrics.AuthDenied()
	}
	return decision.Reason, decision.Allow
}

// trackStream counts a stream into the drain (wg and active) for its lifetime;
// call the returned func when it ends. The stream gate (streamgate.go) does
// this for every streaming RPC.
//
// Logs and WatchContainerEvents need it most: a follow or an open view never
// ends on its own, so a drain that did not count them reported "drained" at
// once and GracefulStop then waited on them without limit.
func (s *Server) trackStream() (done func()) {
	s.wg.Add(1)
	s.active.Add(1)
	return func() {
		s.active.Add(-1)
		s.wg.Done()
	}
}

// StartDrain marks the server as draining so new streams are refused with
// Unavailable. Existing ones continue until they end or are forcibly stopped.
func (s *Server) StartDrain() {
	s.draining.Store(true)
}

// WaitForSessions blocks until every in-flight stream (exec, port-forward,
// logs, event watch) has ended or ctx is cancelled. It returns true if all
// drained, false on ctx timeout. After a forced stop it is called again, so
// streams whose context was just cancelled get to write their end records.
//
// Forward sidecars are torn down either way: they are containers on the node,
// and a shutdown that left them running would leak one per forward the agent
// ever served. They linger after their last connection by design (see internal/muxpool), so "no connections" is
// not the same as "nothing to clean up".
func (s *Server) WaitForSessions(ctx context.Context) bool {
	defer s.muxes.CloseAll()
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

// ActiveSessions reports the current number of live streams the drain waits
// for (exec, port-forward, logs, event watches).
func (s *Server) ActiveSessions() int64 { return s.active.Load() }

// identityFromPeer extracts the verified client-certificate Common Name from
// the gRPC peer. It only succeeds when mTLS has produced a verified chain.
func identityFromPeer(ctx context.Context) (string, error) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return "", errors.New("no peer information in context")
	}
	tlsInfo, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok {
		return "", errors.New("connection is not mutually authenticated TLS")
	}
	chains := tlsInfo.State.VerifiedChains
	if len(chains) == 0 || len(chains[0]) == 0 {
		return "", errors.New("no verified client certificate chain")
	}
	cn := chains[0][0].Subject.CommonName
	if cn == "" {
		return "", errors.New("client certificate has empty common name")
	}
	return cn, nil
}

// peerAddr returns the client's network address for audit logging, or "" if
// unavailable.
func peerAddr(ctx context.Context) string {
	if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
		return p.Addr.String()
	}
	return ""
}

// compile-time assertion that *Server implements the generated service.
var _ pb.AgentServer = (*Server)(nil)
