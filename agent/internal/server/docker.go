// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"

	"github.com/moby/moby/client"
)

// DockerClient is the narrow subset of github.com/moby/moby/client.Client
// the agent relies on. Defining it as an interface keeps the exec bridge
// testable with an in-memory fake. *client.Client satisfies it directly
// (asserted below).
type DockerClient interface {
	ContainerList(ctx context.Context, options client.ContainerListOptions) (client.ContainerListResult, error)
	ContainerInspect(ctx context.Context, containerID string, options client.ContainerInspectOptions) (client.ContainerInspectResult, error)
	ExecCreate(ctx context.Context, containerID string, options client.ExecCreateOptions) (client.ExecCreateResult, error)
	ExecAttach(ctx context.Context, execID string, options client.ExecAttachOptions) (client.ExecAttachResult, error)
	ExecResize(ctx context.Context, execID string, options client.ExecResizeOptions) (client.ExecResizeResult, error)
	ExecInspect(ctx context.Context, execID string, options client.ExecInspectOptions) (client.ExecInspectResult, error)
	ContainerLogs(ctx context.Context, containerID string, options client.ContainerLogsOptions) (client.ContainerLogsResult, error)
	// The four below exist for port-forward sidecars: a container joined to the
	// target's network namespace, through whose stdio the agent bridges bytes.
	// See DESIGN-port-forward.md §5.
	ContainerCreate(ctx context.Context, options client.ContainerCreateOptions) (client.ContainerCreateResult, error)
	ContainerStart(ctx context.Context, containerID string, options client.ContainerStartOptions) (client.ContainerStartResult, error)
	ContainerAttach(ctx context.Context, containerID string, options client.ContainerAttachOptions) (client.ContainerAttachResult, error)
	ContainerRemove(ctx context.Context, containerID string, options client.ContainerRemoveOptions) (client.ContainerRemoveResult, error)
	// ContainerKill backs KillContainer: SIGKILL to one swarm task container,
	// after which swarm replaces the task. Never used on anything else.
	ContainerKill(ctx context.Context, containerID string, options client.ContainerKillOptions) (client.ContainerKillResult, error)
	VolumeList(ctx context.Context, options client.VolumeListOptions) (client.VolumeListResult, error)
	VolumeCreate(ctx context.Context, options client.VolumeCreateOptions) (client.VolumeCreateResult, error)
	VolumeRemove(ctx context.Context, volumeID string, options client.VolumeRemoveOptions) (client.VolumeRemoveResult, error)
	DiskUsage(ctx context.Context, options client.DiskUsageOptions) (client.DiskUsageResult, error)
	// ContainerStats takes a resource reading of one container. Callers must
	// ask for a single one-shot sample (Stream: false, IncludePreviousSample:
	// false), not the streaming form, on purpose: the stats cache keeps the
	// previous reading itself, which is what a CPU percentage needs, and a
	// stream per container would cost far more than it buys at our resolution.
	ContainerStats(ctx context.Context, containerID string, options client.ContainerStatsOptions) (client.ContainerStatsResult, error)
	// Images are node-local and invisible to the manager; this backs the
	// per-node image cleanup. The view itself reads DiskUsage, not ImageList
	// (see images.go), so no listing call belongs in this interface — every
	// method here has to be implemented by every fake.
	ImagePrune(ctx context.Context, options client.ImagePruneOptions) (client.ImagePruneResult, error)
	// The prune categories beyond images (see prune.go). There is deliberately
	// no NetworksPrune here: on a manager the Engine's networks/prune also
	// removes unused swarm-scope overlay networks, cluster-wide, and cannot be
	// filtered by scope — so networks are listed, vetted and removed one by one.
	NetworkList(ctx context.Context, options client.NetworkListOptions) (client.NetworkListResult, error)
	NetworkInspect(ctx context.Context, networkID string, options client.NetworkInspectOptions) (client.NetworkInspectResult, error)
	NetworkRemove(ctx context.Context, networkID string, options client.NetworkRemoveOptions) (client.NetworkRemoveResult, error)
	VolumePrune(ctx context.Context, options client.VolumePruneOptions) (client.VolumePruneResult, error)
	BuildCachePrune(ctx context.Context, options client.BuildCachePruneOptions) (client.BuildCachePruneResult, error)
	// Info reports the node's own capacity (CPU count, total memory) — the
	// denominator for "how loaded is this node".
	Info(ctx context.Context, options client.InfoOptions) (client.SystemInfoResult, error)
	// Events streams docker daemon events; the volume-size cache watches
	// volume create/destroy to refresh reactively.
	Events(ctx context.Context, options client.EventsListOptions) client.EventsResult
	// The three below back CopyFrom/CopyTo (copy.go). They are the Engine's own
	// archive endpoint, which is why `swarmshell cp` needs nothing inside the
	// container — not even tar, which distroless and scratch images do not have.
	// ContainerStatPath is what tells a file from a directory, and names a
	// symlink's target, before a byte moves.
	ContainerStatPath(ctx context.Context, containerID string, options client.ContainerStatPathOptions) (client.ContainerStatPathResult, error)
	CopyFromContainer(ctx context.Context, containerID string, options client.CopyFromContainerOptions) (client.CopyFromContainerResult, error)
	CopyToContainer(ctx context.Context, containerID string, options client.CopyToContainerOptions) (client.CopyToContainerResult, error)
}

// The real Docker client must keep satisfying the interface; this breaks the
// build (rather than main.go at wiring time) if an upstream signature drifts.
var _ DockerClient = (*client.Client)(nil)

// swarmServiceLabel is the container label Docker sets on swarm task containers
// carrying the owning service's name.
const swarmServiceLabel = "com.docker.swarm.service.name"

// swarmTaskLabel is the label Docker sets on every swarm task container, with
// the task's id. Its presence is what makes a container a swarm task.
const swarmTaskLabel = "com.docker.swarm.task.id"
