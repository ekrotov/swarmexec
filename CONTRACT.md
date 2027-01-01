# Shared Contract — swarmshell

This file defines the wire protocol between the CLI client and the Swarm agent
together with [`proto/swarmexec.proto`](proto/swarmexec.proto), and each owns
one half: the `.proto` defines the messages, fields and RPCs; this file defines
what they mean — transport, authentication, framing, lifecycles, limits — and
that half is normative. Neither repeats the other. Both components are built
against both files; if either changes, both components must be updated.

## 1. Overview

`swarmshell` lets an operator run an interactive `exec` (like `docker exec -it`)
against any container running in a Docker Swarm, from a single host, without
manually SSHing to the node that hosts the task.

Two binaries:

- **agent** — runs as a `global` Swarm service (one task per node). Has the
  local Docker socket mounted. Exposes a gRPC endpoint that creates and proxies
  an exec session into a container on *its own node*.
- **cli** — runs on the operator's machine. Resolves which node a task runs on
  via the Swarm manager API, connects directly to the agent on that node over
  mTLS gRPC, and bridges the operator's terminal to the exec session.

Routing model is **direct**: the CLI talks to the manager API to find the node,
then connects straight to that node's agent. There is no agent-to-agent mesh.

```
operator terminal ──gRPC/mTLS──> agent(nodeN) ──docker.sock──> container
        │
        └──Docker manager API (TaskList/NodeInspect) to resolve node + container id
```

## 2. Transport & Security

- Transport: **gRPC** over TLS — **mutual TLS** (both sides present certs), or a
  self-signed server certificate plus shared secret (§2.1).
- The agent authenticates the client by its client certificate (the Common
  Name, CN, is the operator identity used for authorization and audit) or, on
  a self-signed agent, by the connection-bound shared secret (§2.1); a CA-less
  agent has no verified identity.
- The agent authorizes each request (exec, logs, port-forward, volume, image,
  stats and prune actions) before starting it. Without a policy file the
  default is to allow any authenticated client; with `-policy-file` (§8) the
  rule file defined in `internal/policy` decides per action, identity,
  service, port, exec user and volume name. A condition an action never
  carries (`services` on `volume.remove`) is a parse error, not a dead rule;
  `policy.Carries` is the table, and the server tests check it per handler.
  `users` is matched against the *effective* exec user: requested, else the
  image's `Config.User`, else `root`.
- Default agent port: **9443** (gRPC, TLS).

### 2.1 Shared-secret authentication (self-signed agents)

When the agent runs with a shared secret instead of a client CA, every RPC
carries credentials in gRPC metadata:

| Key | Meaning |
|---|---|
| `x-swarmexec-binding` | **Current.** `base64url(HMAC-SHA256(secret, "swarmexec-channel-binding-v1" ‖ SHA-256(server leaf certificate DER)))`. |
| `x-swarmexec-secret` | **Legacy.** The raw secret. Accepted only while the agent runs with `-allow-legacy-secret`. |
| `x-swarmexec-operator` | Optional operator identity for audit when no client certificate is presented. Unauthenticated: it is believed as sent, and the audit log marks it `identity_verified=false`. Per-operator attribution needs client certificates. |
| `x-swarmexec-nonce` | Optional per-connection challenge to the agent. See below. |

Clients send the binding, never the raw secret. The binding is per-connection:
the agent recomputes it over its own certificate, so a proof collected from any
other connection — including one an on-path attacker terminated — does not
authenticate. The secret itself never travels.

The domain separator inside the binding is the literal string
`swarmexec-channel-binding-v1`. It did not change in v2.0.0 and MUST NOT: every
deployed agent computes it, and a client that spelled it the new way would be
rejected by all of them. The same holds for the metadata keys above.

#### The other direction: the agent proving itself (normative)

The binding authenticates the client to the agent. It does not authenticate the
agent, and in the mode `swarmshell init` sets up by default there is nothing
else that does: the agent generates a self-signed certificate on every start, on
every node, so the client has nothing stable to verify against. A client that
stopped there would hand its commands to whoever answered the connection.

A client MAY therefore send `x-swarmexec-nonce` on a request. An agent that
receives one, **and only on a request that has already authenticated**, MUST
answer in the RESPONSE metadata:

| Key | Value |
|---|---|
| `x-swarmexec-agent-proof` | `base64url(HMAC-SHA256(secret, "swarmexec-agent-binding-v1" ‖ SHA-256(own leaf certificate DER) ‖ nonce))` |

The ordering is the security property, not a detail: an agent that answered
before checking the caller's credentials would be an HMAC oracle for anyone who
can open a connection to it.

The separator `swarmexec-agent-binding-v1` MUST differ from the client's
`swarmexec-channel-binding-v1`. Both are computed from the same secret over the
same certificate; if they coincided, either side's proof could be presented as
the other's.

The answer is about the connection it arrived on, and a client MUST NOT carry
it over to another. A client that obtains the proof once per connection (as the
reference client does, to keep it off the per-RPC path) MUST therefore ensure
the connection cannot change peers underneath it — transports get rebuilt, and
a rebuilt one is not the one that was challenged. With no CA to verify the
agent, pinning the leaf certificate for the life of the connection is the
cheapest way; with a CA the chain is re-verified on every handshake and does
the same work.

A client that sent a nonce and received **no** answer is talking to an agent
that predates this (they are indistinguishable from a silent impostor, which is
the point). That is a policy decision, not a protocol one: the reference client
warns by default and refuses under `require_agent_proof`. A client that
received a **wrong** answer MUST refuse the connection whatever its policy says
— silence is an old agent, a wrong answer is not.

What this does NOT provide: confidentiality. An attacker who terminated a TLS
connection the client chose not to verify is detected before the client sends
anything, and gains nothing reusable — but the channel itself is only as
trustworthy as the certificate behind it. On a network you do not trust,
configure a CA (§2).

## 3. Protocol Definition

The messages, fields and RPCs are defined in
[`proto/swarmexec.proto`](proto/swarmexec.proto). That file is their single
source: `internal/pb` is generated from it (`make generate`), and CI fails when
the checked-in generated code does not match it. This document used to carry a
copy of the `.proto`; two copies of a contract are two contracts, and the copy's
comments had already drifted, so it was removed.

What a `.proto` cannot say lives here instead — the semantics below, which are
normative.

### 3.1 Logs framing (normative)

Like Exec, the stdout/stderr split depends on the container's TTY setting: for a
TTY container the Docker log stream is raw and the agent forwards everything as
`stdout`; for a non-TTY container the stream is `stdcopy`-multiplexed and the
agent demultiplexes it into `stdout`/`stderr`. The same buffer-safety rule (§6)
applies. The agent authorizes a Logs request before streaming, exactly as for
Exec.

### 3.2 Port-forward lifecycle (normative)

1. Client opens the `PortForward` stream, one per accepted local TCP connection.
2. Client sends exactly one `StartForward` as the **first** message. Anything
   else first → `INVALID_ARGUMENT`. `port` outside 1–65535 → `INVALID_ARGUMENT`.
3. Agent authorizes with action `"portforward"`; on failure returns
   `PERMISSION_DENIED` and closes the stream.
4. Agent establishes a connection to the target port and sends exactly one
   `ready` **before any `data`**. A client MUST NOT treat the forward as usable
   until it has seen `ready`; this is what distinguishes "the target accepted"
   from "connected but silent", so a forward aimed at a closed port fails loudly
   instead of hanging.
5. Steady state: `data` in both directions, opaque bytes, no framing of any kind
   imposed by this protocol.
6. Client half-close (`CloseSend`) is close-write toward the target; the agent
   keeps forwarding the read direction until the target closes.
7. On any fatal error the agent sends one `error` message (or a gRPC status)
   and ends the stream.

The agent reaches the target port by joining its network namespace, because it
generally shares no network with it — see `DESIGN-port-forward.md` for the
constraint and the measurements behind it. That is an agent-side implementation
detail and no part of this wire contract.

The buffer-safety rule (§6) applies to `data` in both directions.

### 3.3 Stats semantics (normative)

`Stats` is unary although the underlying data is continuous. The agent samples
its containers in the background and answers from memory; a client polls on
whatever refresh cycle it already has.

- `cpu_percent` is a **delta** between two readings, so it does not exist until
  the agent has taken two. `cpu_ready` says whether the CPU figures in this
  response are meaningful. Memory needs no delta and is valid from the first
  reading, so a response MAY carry usable memory with `cpu_ready=false`. A
  client MUST NOT render a `cpu_percent` of 0 as "idle" when `cpu_ready` is
  false.
- `cpu_percent` uses docker's own convention: the share of ONE cpu, so 250.0
  means two and a half cores.
- `memory_limit_bytes` is the container's own limit only when `memory_limited`
  is true; otherwise it is the node's total memory, which docker substitutes for
  a container with no limit. A client MUST consult `memory_limited` before
  describing a ratio as "of its limit".
- The agent MAY stop sampling while no client is asking, and MAY then report an
  empty `stats` list with `cpu_ready=false` until sampling resumes.
- The agent samples **every running container on the node**, not only swarm
  tasks: a `Stats` request with an empty `container_ids` asks for all of them,
  and the reference client sends exactly that. A node's totals therefore
  include containers the manager API has never heard of, and a client MUST NOT
  present such a total as "the services on this node".
- `name` is the container's name as docker reports it, without the leading
  slash, and is the only handle on a container with no task and no service. It
  is empty from an agent that predates the field; a client MUST fall back to
  the container id and MUST NOT render a blank name.
- `health` is the container's healthcheck verdict (`healthy` / `unhealthy` /
  `starting`), and is empty both when the container declares no healthcheck and
  when the agent could not determine one. A client MUST NOT read empty as
  healthy. The manager cannot supply this: a swarm task reads `running` while
  its container fails every probe, which is why it travels with the readings.
- An agent that predates this RPC answers `UNIMPLEMENTED`. Usage is
  supplementary, so a client MUST treat that as "no readings" rather than an
  error, and SHOULD back off rather than re-probing such a node every cycle.

### 3.4 Image accounting (normative)

`ListImages` reports disk figures, and how they are derived is part of the
contract because an operator deletes things by them.

- `total_bytes` is the layer store's real size, counting each layer once. It is
  NOT the sum of the images' `size_bytes`: an image's size includes every layer
  it is built from, and layers are shared, so that sum over-reports badly.
- `dangling_bytes + unused_bytes` is what removing every unused image would
  free: everything not held exclusively by an image a container is running.
- `dangling_bytes` alone is a LOWER bound on what the untagged-only prune
  frees. A layer shared by two untagged images belongs to neither one's unique
  size, and deriving the exact figure would need per-layer ownership the API
  does not expose. `unused_bytes` carries the remainder, so the two always sum
  to the exact total.
- `in_use` means a container is running from the image right now. It does NOT
  mean "needed": a service scaled to zero, or a task between restarts, still
  needs its image and reports `in_use=false`. This is why the two prune modes
  are not interchangeable.

`PruneImages` is destructive and authorized under two distinct actions,
`image.prune` for the untagged-only sweep and `image.prune.all` for the one
that also removes tagged images — so a policy can permit the first without the
second. A client MUST present them as separate choices and MUST NOT default to
`all`.

### 3.5 Container events (normative)

`WatchContainerEvents` exists because the manager cannot answer the question.
A task reads `running` while its container fails every health probe, is
OOM-killed, or exits and is restarted; only the daemon on the node knows, and
it knows immediately.

- **One container per stream.** The request names a container id and the agent
  subscribes with that filter at the DAEMON. An agent that received the node's
  whole event stream and discarded most of it would be doing the narrowing in
  the one place where a mistake leaks another container's lifecycle — including
  containers that are not part of any swarm service.
- **A typed subset crosses the wire, not the event.** Docker attaches the
  container's full label set to every event, and labels are operator-supplied
  strings. `ContainerEvent` therefore carries only `action`, `time_unix_nano`,
  `exit_code`, `health` and `error`; `Actor.Attributes` is never forwarded.
- `exit_code` is meaningful only when `action` is `die`, and is 0 otherwise.
  `health` is set only for `health_status:` actions and carries the verdict
  alone (`healthy` / `unhealthy` / `starting`).
- The RPC is authorized as `container.events` and audited at start and end. The
  audit record counts events; it never contains them.
- It counts against the agent's stream cap like Exec, Logs and PortForward. It
  is held open for as long as a view is open, so exempting it would be a quiet
  way around the limit.
- A client must treat this as an ENRICHMENT. An agent that predates the RPC
  answers `Unimplemented`, and the view it decorates has to keep working.

### 3.6 Container listing (normative)

`ListContainers` reports the node's running containers. Two of its fields are
derived, and how is part of the contract:

- `volumes` names the **named** volumes a container mounts; bind mounts and
  anonymous or tmpfs mounts have no name and are left out.
- `ports` is the container's **TCP** ports, container side (Docker's
  `PrivatePort`): those it `EXPOSE`s and those it publishes, deduplicated and
  ascending. UDP and SCTP are left out because `PortForward` is TCP only.
- `ports` was added after the RPC. An agent that predates it sends nothing, so
  an empty list means "not known", never "nothing to forward". A client MUST use
  it only as a suggestion, MUST still accept any port, and SHOULD merge it with
  what the manager knows (a service's endpoint target ports), which works
  against any agent.

### 3.7 Reclaim stats and Prune (normative)

`ReclaimStats` and `Prune` generalize the image accounting of §3.4 to every
kind of object that collects on a node. `PruneImages` stays, unchanged, for
older clients.

Categories and their authorization actions — each category is authorized and
audited on its own, so a policy can allow the cheap sweeps and refuse the
dangerous ones:

| Category | Name (labels, cli) | Action | What a prune removes |
| --- | --- | --- | --- |
| `CONTAINERS` | `containers` | `container.prune` | stopped containers that **finished** longer ago than `containers_until` |
| `IMAGES` | `images` | `image.prune.all` | every image no container uses, tagged or not |
| `DANGLING_IMAGES` | `dangling-images` | `image.prune` | untagged images only |
| `BUILD_CACHE` | `buildcache` | `buildcache.prune` | all build cache no build is using |
| `NETWORKS` | `networks` | `network.prune` | local-scope networks no container references |
| `VOLUMES` | `volumes` | `volume.prune` | every volume no container references, named ones included |

- `ReclaimStats` is authorized as `reclaim.read`. The agent measures in the
  background (shortly after start, then hourly, and after every prune) and
  answers from memory. `measure_now` forces a measurement; the agent MAY refuse
  one inside its rate limit (30s) and then answers from memory with
  `measure_throttled` set. A category whose measurement failed keeps its
  previous figure and `measure_error` says why.
- The figures are the same selection a prune makes: the containers figure
  counts what `containers_until` lets go and reports what it keeps as
  `held_back`; the image figures are §3.4's arithmetic (`IMAGES` = dangling +
  unused, `DANGLING_IMAGES` a lower bound); the volume figures come from the
  agent's volume-size cache. Networks have a count and no size
  (`bytes_known=false`).
- **Networks guard.** The agent MUST NOT call the Engine's `networks/prune`: on
  a manager it also removes every unused swarm-scope overlay network,
  cluster-wide, and cannot be filtered by scope. It lists networks and removes,
  one by one, only those with scope `local` that are not predefined (`bridge`,
  `host`, `none`, `docker_gwbridge`, `ingress`), not overlay, not config-only,
  referenced by no container (stopped ones included) and with no endpoint
  attached.
- **Containers guard.** `containers_until` counts from when a container
  STOPPED (its `FinishedAt`), not from its creation as Docker's own `until`
  filter does: the logs a client shows for a crashed task live in that
  container. Empty means 24h; `0s` removes every stopped container.
- **Volumes** are data. A client MUST NOT select `VOLUMES` as part of any
  default or "all" choice; it MUST be its own explicit choice. The agent prunes
  with Engine `all=true`, so NAMED volumes no container references are removed,
  not only anonymous ones.
- The agent runs the categories in its own order (containers, images, build
  cache, networks, volumes) whatever order the request lists them in, and
  `IMAGES` makes `DANGLING_IMAGES` redundant. A refused or failed category does
  not stop the others; each result carries its own `error`. `label_filters`
  scope every category that supports labels; build cache does not, and is
  reported `skipped` under a filter.
- An agent that predates these RPCs answers `UNIMPLEMENTED`. A client MUST
  treat that as "no prune stats" and keep working (it MAY fall back to
  `ListImages` / `PruneImages`).

**Prune schedule.** The agent reads a schedule from its OWN container labels at
start (`swarmexec.prune.*`, see §8) and runs `Prune` at the scheduled times as
the identity `scheduler` — authorized by the same policy, audited with
`trigger=schedule`. Invalid labels disable the schedule and are reported in
`schedule.error`; they never stop the agent. `schedule.next_run` and
`last_run` (the last scheduled run: times, per-category results, first error)
travel in every `ReclaimStatsResponse`.

### 3.8 Status codes (normative)

Every RPC ends with a gRPC status. This table is every code an agent returns
and what it means; a client SHOULD branch on the code, never on the message
text, which is for the operator and may change. A streaming RPC that fails
after it started (Exec, Logs, PortForward, WatchContainerEvents) MAY send one
in-band `error` message first; the status that follows carries the same cause.

| Code | When |
| --- | --- |
| `OK` | Success. A stream also ends `OK` when the client closed it, and when the target's output ended normally. |
| `INVALID_ARGUMENT` | The request is malformed: the first stream message is not `StartExec` / `StartForward`, a required field is missing (`container_id`, `cmd`, volume `name`), `port` is outside 1–65535, a `PruneRequest` names no or an unknown category, `containers_until` or `label_filters` do not parse, `network_ids` holds an empty id or more than 256. Also the Engine refusing a parameter (HTTP 400 and any other unexpected 4xx). |
| `UNAUTHENTICATED` | Transport authentication failed — **who** the caller is could not be established. The cause travels as a `reason` detail (see below), never only in the message. A client certificate the agent's CA does not trust never reaches a handler: the TLS handshake fails, and the client sees a transport error, not this code. |
| `PERMISSION_DENIED` | The caller is known and the Authorizer (policy, §2) refused the action: `authorization denied: <reason>`. Also the Engine refusing the **agent** (HTTP 401/403) — deliberately not `UNAUTHENTICATED`, which would point the operator at a credential that is fine. |
| `NOT_FOUND` | The Engine does not have the object: the container, volume or image is gone (HTTP 404). |
| `ALREADY_EXISTS` | The Engine already has an object of that name. |
| `FAILED_PRECONDITION` | The object is in the wrong state for the action (Engine HTTP 409, 412, 304): exec into a stopped container, removing a volume a container uses — the latter with the message `volume <name> is in use`. Also, from the agent itself, `KillContainer` / `InspectContainer` on a container that is not a swarm task (§3.10): `container <id> is not a swarm task; …`. |
| `RESOURCE_EXHAUSTED` | A per-node cap is full: `too many concurrent <streams / port-forward sidecars> on this node (limit N); retry shortly or raise <-max-streams / -max-forward-sidecars>`. Retrying later is reasonable. Also the Engine's HTTP 429. |
| `UNAVAILABLE` | The agent is draining for shutdown and refuses a new stream: `agent is shutting down; not accepting new <sessions / requests / forwards / watches>` — retry against the replacement. Also the Engine being unreachable or answering 503. A client cannot tell these from gRPC's own transport-level `UNAVAILABLE` (connection refused, TLS failure) by code alone. |
| `CANCELED`, `DEADLINE_EXCEEDED` | The RPC's context ended while the agent was waiting on the Engine. |
| `UNIMPLEMENTED` | Never sent by a handler. gRPC returns it for an RPC this agent predates, and a client MUST read it as "agent older than client" — which is why an Engine `NotImplemented` (HTTP 501) is reported as `INTERNAL`, not as this code. |
| `INTERNAL` | Anything else: an Engine failure that fits no class above (HTTP 5xx, a broken stream), a sidecar that failed to come up, a recovered handler panic (`internal error`). |

Engine failures are classified from the Engine's HTTP status (via the
`containerd/errdefs` classes the Docker client attaches), never from message
text, and the message is `<verb>: <Engine message>`, e.g. `list volumes: …`.

**`UNAUTHENTICATED` carries its cause (normative).** The code alone has never
been enough here — it has five causes, and a client that has to tell them apart
to say anything useful to the operator was forced to read the message text,
which this section forbids. An agent MUST therefore attach a
`google.rpc.ErrorInfo` detail with `domain` `swarmshell.dev` and one of these
`reason` values:

| `reason` | Cause |
| --- | --- |
| `SECRET_MISSING` | No credential at all — typically a client configured for mTLS talking to an agent in shared-secret mode. |
| `SECRET_INVALID` | A credential was sent and does not verify: the binding proof did not match, or the raw secret did not. |
| `LEGACY_REFUSED` | The raw secret was sent to an agent started without `-allow-legacy-secret`. |
| `BINDING_UNAVAILABLE` | A binding proof was sent, and this agent has no certificate to bind against. |
| `IDENTITY_UNAVAILABLE` | mTLS mode, and no identity could be taken from the client certificate (no verified chain, or an empty Common Name). |

An agent MUST keep sending a `reason` it has sent before; the message beside it
is for the operator and MAY change. A client MUST read a `reason` it does not
know as "some authentication failure" and MUST NOT fall through to reading the
text, which would make an added reason a behaviour change. An agent predating
this attaches no detail; a client MAY read the message text in that case only,
and the reference client does — it is the one place where it branches on text,
and it is a fallback, not a rule.

### 3.9 Network endpoints (normative)

`NetworkEndpoints` reports what the agent's **own** Docker daemon knows about
the endpoints on swarm-scope networks. Each daemon keeps its own replicated copy
(networkdb) of a network's endpoints and programs the kernel's overlay tables
from it; a node that missed a departure keeps stale IP/MAC entries the manager
no longer knows about. The agent reads that copy through the Docker API only —
the kernel FDB itself would need capabilities the agent does not have.

- Authorized as `network.inspect`. Read-only.
- `host_links` reports the NODE'S OWN interfaces — the underlay the overlays
  ride on — read from the host's sysfs bind-mounted read-only at `/host/sys`
  (`-sysfs-path`, default `/host/sys`; empty disables it). Name, MTU,
  `operstate` and the sysfs `type` only: sysfs carries no addresses, and the
  agent has neither the host's network namespace nor its `/proc`. An agent
  without the mount reports **no links**, which callers must read as "unknown",
  never as a default — the agent's own namespace would say 1500, and 1500 is
  already what Docker assumes when it sizes an overlay. Which link is the
  underlay is the CLIENT's conclusion, drawn from these facts and shown with
  its reasoning.
- Empty `network_ids`: every **swarm-scope** network this node has **joined**
  — listed with `scope=swarm` and inspected with `verbose=true, scope=swarm`. A
  network the daemon lists but has not instantiated (a manager lists every swarm
  network in the cluster) has no peers, endpoints or services and is left out,
  as is one removed between the listing and the inspect.
- Explicit `network_ids` (IDs or names; at most 256, none empty, otherwise
  `INVALID_ARGUMENT`): each is reported once, joined or not. One that is
  missing, not swarm-scope or fails to inspect comes back with only `id` (as
  requested) and `error` set; the RPC still succeeds.
- `local_endpoints` is the daemon's `Containers` map: the endpoints attached ON
  THIS NODE. `container_id` is the map key, which for the node's load-balancer
  endpoint is `lb-<network>` (`ingress-sbox` on the ingress network); that
  entry has `load_balancer=true`. Addresses are CIDR as the daemon reports
  them; `mac_address` is the endpoint's MAC.
- `services` is the daemon's verbose `Services` map: its networkdb view of the
  WHOLE network, every node's tasks included. The daemon files every node's
  load-balancer endpoint under the EMPTY service name, so a `name=""` entry is
  real. `host_ip` is the task's `Info["Host IP"]` — the node the daemon believes
  owns the endpoint. Tasks carry no MAC.
- `peers` are the nodes the daemon believes share the network, itself
  included.
- Every list is sorted (networks by name, endpoints and tasks by name, peers
  by IP), so two answers diff line by line.
- What is stale is the client's judgement, not the agent's: an endpoint IP or
  task here that no running task on the manager accounts for. The agent
  reports; it never removes anything.
- An agent that predates the RPC answers `UNIMPLEMENTED`; a client MUST treat
  that as "unknown" for that node, never as "no endpoints".

### 3.10 Container kill and inspect (normative)

`KillContainer` and `InspectContainer` act on ONE container on the agent's own
node — the two things the manager cannot do for a container on another node:
signal it, and read its runtime state (health probe output, network settings,
real mounts).

- **Swarm task containers only.** The agent inspects the container first and
  refuses one without the `com.docker.swarm.task.id` label with
  `FAILED_PRECONDITION` (`container <id> is not a swarm task; …`). A node may
  run other containers beside the swarm; neither RPC reaches them.
- **Authorization.** `KillContainer` is the action `kill`; `InspectContainer`
  is `inspect`. The request's service is resolved from the container as for
  exec, so a rule may name `services`. Both are deliberately outside the
  `container.*` namespace: one stops workloads, the other hands out the
  container's environment (credentials), and a policy that allowed
  `container.*` (for the listing and the event watch) before they existed must
  not start allowing either — only `*` or the action's own name does.
- **Kill** sends `SIGKILL` (no other signal; the request has no field for one).
  The agent does not restart, remove or replace anything: Swarm sees the task
  fail and schedules a replacement per the service's restart policy. A
  container that is not running fails with `FAILED_PRECONDITION` (the Engine's
  409). Audited as `container_kill` with `ok`/`error` — refusals because the
  container is not a swarm task included.
- **Inspect** returns the Engine's inspect document as JSON bytes, verbatim when
  the agent's Docker client kept them. It carries `Config.Env`, exactly as
  `docker container inspect` on the node would, so a client SHOULD NOT log it.
  Audited as `container_inspect`; the audit record never contains the document.
- A missing container is `NOT_FOUND`. An agent that predates either RPC answers
  `UNIMPLEMENTED` (§7); these are explicit operator actions, so a client sends
  them every time and reports "agent too old" rather than remembering it.

### 3.11 Copy semantics (normative)

`CopyFrom`, `CopyTo` and `StatPath` move files between a client and ONE
container on the agent's own node, and — by the client running both halves —
between two containers. They go through the Engine's archive endpoint
(`/containers/{id}/archive`), so **nothing has to exist inside the container**:
no tar, no shell. That is the point of having them rather than running `tar`
through `Exec`, which cannot work on a distroless or scratch image.

- **Every container, not only swarm tasks.** Unlike kill and inspect (§3.10),
  these are not restricted: copying is the second half of exec, and `Exec`
  reaches every container on the node. A copy refused where an exec is allowed
  would only send the operator back to `exec -- tar`.
- **Authorization: two actions, not one.** `CopyFrom` and `StatPath` are
  `copy.from`; `CopyTo` is `copy.to`. They are separate because they are
  different powers: one reads a file out, the other writes into a container's
  filesystem — the sharpest permission the agent has. A policy MUST be able to
  grant the first without the second. `copy.*` covers both, deliberately: it
  is a new namespace, so no policy written before these RPCs existed can grow
  the power by accident. The container's service is resolved as for exec, so
  a rule may name `services`. The path is carried to the authorizer and into
  the audit record; no rule matches on it.
- **Framing.** `CopyFrom` sends exactly one `CopyChunk` with a `stat` as its
  FIRST message, then `data` chunks of at most 256 KiB, then ends the stream.
  A client MUST treat a `data` chunk before the `stat` as a protocol error.
  `CopyTo` is the mirror: exactly one `StartCopyTo` as the FIRST message, then
  `data`; a second `StartCopyTo` is `INVALID_ARGUMENT`.
- **Size cap.** Both carry `max_bytes`. 0 means the agent's default (1 GiB).
  Exceeding it ends the stream with `RESOURCE_EXHAUSTED` — a copy of `/` must
  fail rather than fill the operator's disk. The agent enforces it; a client
  MUST NOT rely on its own counting alone.
- **`StatPath`** answers `exists=false` for a path the container does not have.
  That is an answer, not a failure: it is how a client tells "write this file"
  from "write into this directory" — the same question `docker cp` asks. A
  client refused `copy.from` MUST still be able to copy INTO a container; it
  then decides from the destination's trailing slash.
- **Symlinks.** `CopyFrom` with `follow_link` re-stats the source and copies
  what the link points at, resolving a relative target against the link's own
  directory. Without it, the link itself is copied, as a link entry.
- **Extraction.** Into a container, the Engine extracts, and its refusal to
  replace a directory with a file (and the reverse) stands unless the client
  sets `allow_overwrite_dir_with_file`. Onto the client, **the client
  extracts**, and that is where the danger is: the archive comes from a
  container's filesystem. A client MUST refuse any entry whose resolved target
  leaves the destination directory, including through a symlink the same
  archive created, and MUST NOT silently rewrite such a name into a safe one.
- **Audit.** `copy_start` (identity, container, service, direction, path,
  client address) and `copy_end` (duration, bytes, ok, error). A copy that
  fails mid-stream still writes `copy_end`, so a start without an end always
  means "still running".
- An agent that predates these RPCs answers `UNIMPLEMENTED` (§7). They are
  explicit operator actions, so a client sends them every time.

## 4. Session Lifecycle (normative)

1. Client opens the `Exec` stream.
2. Client sends exactly one `StartExec` as the **first** message. Sending stdin
   or resize before `StartExec` is a protocol violation → agent returns
   `INVALID_ARGUMENT`.
3. Agent authorizes; on failure returns a gRPC status error (`PERMISSION_DENIED`
   or `UNAUTHENTICATED`) and closes the stream.
4. Agent creates the exec, attaches, and applies the initial size if `tty=true`.
5. Steady state, concurrently:
   - Client → agent: `stdin` bytes and `resize` events.
   - Agent → client: `stdout`/`stderr` bytes.
6. Client signals end-of-input by half-closing the stream (`CloseSend`). The
   agent translates this to EOF on the exec's stdin (close-write only; the
   output direction stays open).
7. When the process exits, the agent sends one `exit_code` message, then ends
   the stream cleanly.
8. On any fatal error the agent sends an `error` message (or a gRPC status) and
   ends the stream.

## 5. TTY vs non-TTY framing (normative)

- **tty = true**: the underlying Docker attach is a single raw byte stream.
  The agent forwards everything as `stdout`. `stderr` is never used.
- **tty = false**: the Docker attach stream is multiplexed with an 8-byte frame
  header per chunk (stdcopy format). The agent MUST demultiplex it and route
  bytes to `stdout` / `stderr` accordingly. The client never sees the raw
  multiplexed format.

## 6. Buffer-safety rule (normative)

Any byte slice obtained from a reused read buffer MUST be copied before being
placed in a protobuf message (gRPC serializes asynchronously). Implementations
that send the live read buffer are non-conformant.

## 7. Versioning

- The proto `package` is `swarmshell`. Breaking changes require a new package or
  an explicit version field; do not silently repurpose field numbers.
- The protocol version is the constant `pb.ProtocolVersion` (currently
  `swarmexec/v1`), defined next to the generated code. Both binaries compile it
  from that one package, so they cannot report different values, and it is not
  a build flag — only the binary's release version is injected at build time.
  `doctor` compares the agents' value to the client's by exact equality.
- The `Version` RPC deliberately bypasses the Authorizer: it is not a policy
  action and is answered to every caller that passed transport authentication
  (mTLS or the shared secret), so `doctor` and skew detection work even for an
  identity a policy denies everything else, including a `deny: ["*"]` rule.
- `VersionResponse.now` is the node's wall clock at the moment the handler ran,
  RFC3339 with nanoseconds, UTC. An agent MUST read it inside the handler, not
  at dial or in an interceptor: every millisecond between reading it and
  sending it is indistinguishable from drift at the other end. An agent that
  does not implement the field sends `""`, which a client MUST read as
  *unknown* and MUST NOT render as zero drift. A client MUST measure against
  the midpoint of its own send/receive pair and MUST NOT report drift that half
  the round trip alone could explain; the reference client warns from two
  seconds of unexplained difference.
- **A field that NARROWS a request MUST NOT be added to an existing RPC.**
  `UNIMPLEMENTED` makes an unknown *RPC* visible; an unknown *field* is
  invisible — protobuf drops it and the handler runs as if it were never
  sent. For a field that enriches a request that is correct, and every
  late-arriving field so far has been one. For a field that restricts what the
  agent may do — another filter on `PruneRequest`, an `only_if_unused` on
  `RemoveVolume` — it is fail-open: the older agent performs the
  **unrestricted** operation, and the client has no way to learn that it did.
  `buf breaking` does not see this, because nothing about the wire broke.
  Such a restriction goes in a NEW RPC, whose absence the client learns from
  `UNIMPLEMENTED` and can refuse to work around. An agent-advertised
  capability list would be the other way to make it visible; there is none
  today, and a new RPC needs no new mechanism.
- Both binaries SHOULD expose `--version` and log the protocol/proto version on
  startup.
- New RPCs are added within `swarmexec/v1`, so a cluster may run agents older
  than the client. `UNIMPLEMENTED` from **any** RPC means "this agent is older
  than the RPC" (§3.8: no handler ever sends it). A client MUST degrade — leave
  out what that agent cannot provide, or tell the operator to redeploy it
  (`swarmshell init --force`) — and MUST NOT treat it as a transport failure or
  an unreachable node. A client MAY remember the answer per agent and RPC
  instead of asking again; the reference client does so for 15 minutes for the
  RPCs it issues on its own (stats, image list, reclaim stats, volume list,
  container events, network endpoints) and forgets it as soon as it opens a new connection to
  that agent, since a redeployed agent is a new connection. An operator's
  explicit action is always sent — `CopyFrom`, `CopyTo` and `StatPath` (§3.11)
  among them.

## 8. Deployment (normative)

§2 and §3 govern the bytes between a client and a running agent. This section
governs how the agent comes to exist, because that is a contract too: the client
writes the agent's command line, its secret mount, its socket mount and its
label, and the agent has to be the binary that accepts all four.

Every constant below lives in `internal/deploy`, which both halves import. Go's
`internal` rule makes a client↔agent import unconstructible, so a shared package
is the only place this vocabulary can be stated once — and stating it twice is
exactly how it used to drift: renaming an agent flag passed build, test and
review, then broke `swarmshell init` against every cluster.

| Fact | Value | Constant |
| --- | --- | --- |
| Service name | `swarmexec_agent` | `deploy.ServiceName` |
| Docker secret | `swarmexec_agent_secret` | `deploy.SecretName` |
| Secret path in the container | `/run/secrets/swarmexec_agent_secret` | `deploy.SecretPath` |
| Docker socket mount | `/var/run/docker.sock` | `deploy.SocketPath` |
| Docker endpoint flag value | `unix:///var/run/docker.sock` | `deploy.SocketURL` |
| Object label | `swarmexec.role` = `agent` / `port-forward` | `deploy.RoleLabel`, `deploy.RoleAgent`, `deploy.RoleForward` |
| Default port | 9443 | `deploy.DefaultPort` |
| Policy file in the container | `/run/configs/swarmexec_policy.yaml` (a Docker config `swarmexec_agent_policy_<hash>`) | `deploy.PolicyPath` |

- The deployed command line is `deploy.AgentArgs`, and the agent registers those
  flags from the same `deploy.Flag*` constants. The flags in that set —
  `-port`, `-self-signed`, `-agent-secret-file`, `-docker-host`,
  `-drain-timeout`, `-log-format`, `-audit-dest`, `-allow-legacy-secret`,
  `-metrics-addr`, `-policy-file` — are
  part of this contract and MUST NOT be renamed or repurposed on one side alone.
  Every other agent flag is the agent's own interface and carries no such
  promise.
- The prune schedule is part of this vocabulary too: container labels on the
  agent service, defined once in `internal/prunesched` and read by the agent at
  start. A worker's agent can read only its own container, which is why the
  schedule is not a service or node label. `swarmshell init --force` MUST carry
  existing `swarmexec.prune.*` labels into the spec it writes.

  | Label | Default |
  | --- | --- |
  | `swarmexec.prune.enabled` | absent: schedule off |
  | `swarmexec.prune.schedule.days` | every day (`mon,…,sun`, ranges `mon-fri`) |
  | `swarmexec.prune.schedule.start` | `00:00` |
  | `swarmexec.prune.schedule.times` | `1` (1–24, the day split evenly from `start`) |
  | `swarmexec.prune.schedule.tz` | `UTC` |
  | `swarmexec.prune.categories` | `containers,images,buildcache,networks` |
  | `swarmexec.prune.containers.until` | `24h` |
  | `swarmexec.prune.filter.label` | none |
- `-allow-legacy-secret` is written out only when turning the path OFF, so an
  agent deployed by an older client and one deployed by a current client carry
  identical command lines unless the operator asked for the change.
- `-metrics-addr` is written only when `swarmshell init --metrics-port` asks for
  it, as `:<port>`, and that port is then published in host mode next to the
  agent port. Without it the command line is unchanged.
- Container health. The agent image carries `HEALTHCHECK CMD ["/agent",
  "-healthcheck"]`; the spec `init` writes and the stack files carry only the
  timings (`deploy.HealthInterval` 10s, `deploy.HealthTimeout` 10s,
  `deploy.HealthStartPeriod` 30s, `deploy.HealthRetries` 6) and MUST NOT name
  the command: an agent rolled back to an image without the probe would
  otherwise fail every check and be restarted in a loop. The probe reads the
  agent's flags from `/proc/1/cmdline`, dials the agent's port on loopback and
  calls `Version` without credentials — a transport-auth refusal
  (`Unauthenticated`, or the TLS alert of an agent that requires client
  certificates) counts as an answer, so no RPC is exempted from authentication
  for it — then pings Docker over the agent's socket. `-healthcheck` is the
  agent's own flag, not part of the `deploy.Flag*` set: only the image names it.
- A round-trip test in `agent/internal/config` parses what `deploy.AgentArgs`
  produces and asserts the resulting `Config`. A rename is therefore a compile
  error on one side or a red test on the other — never a broken deployment.
- `agent/deploy/agent-stack-selfsigned.yml` provisions the same agent, not the
  same spec: it binds with `-listen` and attaches an overlay network where
  `swarmshell init` publishes `-port` in host mode. Both are valid deployments;
  only the vocabulary above is normative.
- The deployed service is checked against that vocabulary. `doctor` reads the
  agent service from the manager and reports, as *spec drift*, a service that
  lacks the socket mount, the read-only `/sys` mount
  (`deploy.HostSysfsPath` → `deploy.HostSysfsMount`), credentials of any kind,
  global mode, `restart: any` or `update: stop-first`. Those are the facts a
  deployment MUST carry under either model above. Everything the operator
  chooses — image, ports, policy, service name, prune-schedule labels — is NOT
  drift, and a client MUST NOT report it as such: a diagnosis that calls a
  decision a defect is one people learn to skip. The check exists because
  reachability and version agree on a stale spec: four clusters ran without the
  `/sys` mount for a release and every other check passed.
