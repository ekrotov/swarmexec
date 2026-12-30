# swarmshell — Agent

The **agent** component of `swarmshell`. It is a long-running gRPC server that
runs as a **global Docker Swarm service** (one task per node), has the local
Docker socket mounted, and proxies interactive `exec` sessions into containers
running **on its own node**.

It is the server side of the `Agent` gRPC service defined in
[`../CONTRACT.md`](../CONTRACT.md) — the authoritative wire protocol. This README
covers build, deploy, configuration, the reachability model, and cert rotation.

```
operator terminal ──gRPC/mTLS──> agent(nodeN) ──docker.sock──> container
```

## Features

- `ListContainers` — list running containers on the local node, with an
  optional service/container-name substring filter. Each entry carries the
  container's named volumes and its exposed TCP ports (the TUI's port-forward
  form suggests from them).
- `Exec` — bidirectional interactive exec stream: TTY and non-TTY, terminal
  resize, correct stdout/stderr demuxing (`stdcopy`), real exit codes.
- **Authenticated clients only**: either mTLS with client certs verified
  against a CA (the cert CN is the operator identity used for authorization
  and audit), or — the `swarmshell init` default — a self-signed agent cert plus
  a shared secret, proven per connection (CONTRACT.md §2.1).
- Pluggable **`Authorizer`** (default: allow any authenticated client;
  `-policy-file` loads a rule file instead).
- Structured **audit log** (session start/end, auth decisions) — never contains
  stdin/stdout payloads.
- `ReclaimStats` / `Prune` — what a prune would free on the node per category
  (stopped containers, images, build cache, networks, volumes), measured hourly
  in the background, and the prune itself with one authorization action per
  category. Networks are vetted and removed one by one (never the Engine's
  `networks/prune`, which on a manager also removes unused swarm overlay
  networks); stopped containers are kept for 24h after they stop.
- `NetworkEndpoints` — read-only: per swarm network the node has joined, the
  endpoints attached here (IP, MAC, the load balancer flagged) and the daemon's
  networkdb view (every service's tasks with their owning host, the peers).
  Docker API only, no extra capabilities; a client compares it with the
  manager's tasks to spot stale overlay entries (CONTRACT.md §3.9).
- `KillContainer` / `InspectContainer` — SIGKILL one swarm task container
  (Swarm reschedules the task; action `kill`) and the node-local
  `docker container inspect` of one (action `inspect`). Both refuse
  containers that are not swarm tasks and are audited (CONTRACT.md §3.10).
- **Prune schedule** read from the agent's own container labels
  (`swarmexec.prune.*`, see below): the agent prunes at the scheduled times and
  keeps the last run's result.
- Graceful shutdown with a configurable drain window; no goroutine/conn leaks on
  client disconnect.
- Optional **Prometheus** metrics.

## Layout

The agent and the cli share **one Go module** (`module swarmshell`, rooted at the
repository root) and the generated proto package in `internal/pb`. The agent's
own code lives under `agent/`:

```
proto/swarmexec.proto         contract proto (shared codegen source, repo root)
internal/pb/                  generated gRPC code (shared by cli + agent)
agent/internal/server/        Agent service: the gRPC handlers and their wiring
agent/internal/limits/        node caps (concurrent streams, forward sidecars)
agent/internal/muxpool/       one port-forward sidecar per target, connections multiplexed
agent/internal/volsize/       background volume-size cache
agent/internal/statsampler/   background container-stats sampler
agent/internal/reclaim/       background reclaim measurement (what a prune would free)
agent/internal/scheduler/     prune schedule runner (labels in internal/prunesched)
agent/internal/prunecat/      prune category table (name, authz action, order)
agent/internal/auth/          Authorizer interface + AllowAll default policy
agent/internal/audit/         structured audit logger
agent/internal/tlsconf/       mTLS config loader
agent/internal/metrics/       optional Prometheus sink
agent/internal/config/        flag/env configuration
agent/internal/version/       build + protocol version
agent/cmd/agent/              main
agent/Dockerfile              runtime image (build context = repo root)
agent/deploy/                 stack file, secret + dev-cert scripts
```

## Build

Requires the Go version in `go.mod` (`go 1.27.5` at the time of writing; any
toolchain that recent works). Run all `make` targets **from the repository
root**:

```sh
make agent          # static binary -> ./bin/agent
make build          # the cli      -> ./bin/swarmshell
make build-all      # both
make test           # unit tests for the whole module (cli + agent)
make agent-image    # docker image swarmshell-agent:<version>
```

### Regenerating proto code

Generated code (`internal/pb`) is checked in and shared by both components. To
regenerate after a contract change, from the repo root:

```sh
make tools          # installs buf + protoc-gen-go(-grpc) into GOPATH/bin
make generate       # buf generate -> internal/pb/
make check-generate # fail if internal/pb does not match the .proto (CI runs this)
```

## Configuration

Flags (each has an env-var equivalent). Run `agent --version` to print the
build and protocol version.

<!-- agent-flags:begin (generated by `make agent-docs` from agent/internal/config/config.go) -->
| Flag | Env | Default | Description |
|------|-----|---------|-------------|
| `-agent-secret` | `SWARMSHELL_AGENT_SECRET` | — | shared secret clients must present; empty disables the check. Prefer the file form, so it is not in the service spec |
| `-agent-secret-file` | `SWARMSHELL_AGENT_SECRET_FILE` | — | file to read the shared secret from, e.g. a Docker secret at `/run/secrets/…` |
| `-allow-legacy-secret` | `SWARMSHELL_ALLOW_LEGACY_SECRET` | `true` | also accept the raw shared secret from clients predating connection-bound auth; each agent logs a warning once when it does. Turn it off once every client is rolled forward |
| `-audit-dest` | `SWARMSHELL_AUDIT_DEST` | `stdout` | audit log destination: `stdout`, `stderr` or a file path |
| `-ca-cert` | `SWARMSHELL_CA_CERT` | — | CA certificate that verifies client certificates; with `-server-cert` and `-server-key` required unless `-self-signed` |
| `-cert-sans` | `SWARMSHELL_CERT_SANS` | — | extra SANs for the self-signed certificate, e.g. `DNS:swarmshell-agent,IP:10.0.0.5` |
| `-docker-host` | `SWARMSHELL_DOCKER_HOST` | `unix:///var/run/docker.sock` | the Docker daemon endpoint the agent proxies into |
| `-drain-timeout` | `SWARMSHELL_DRAIN_TIMEOUT` | `5s` | graceful-shutdown drain window |
| `-forward-image` | `SWARMSHELL_FORWARD_IMAGE` | — | image for port-forward sidecars; empty means the agent's own image |
| `-healthcheck` | — | — | run the container health probe instead of the agent and exit 0/1 (see [Health check](#health-check)) |
| `-idle-timeout` | `SWARMSHELL_IDLE_TIMEOUT` | `30m` | per-session idle timeout; `0` disables it |
| `-listen` | `SWARMSHELL_LISTEN` | — | gRPC listen address, e.g. `:9443`; overrides `-port`, from which it is derived when empty |
| `-log-format` | `SWARMSHELL_LOG_FORMAT` | `json` | log format: `json` or `text` |
| `-log-level` | `SWARMSHELL_LOG_LEVEL` | `info` | log level: `debug` / `info` / `warn` / `error` |
| `-max-forward-sidecars` | `SWARMSHELL_MAX_FORWARD_SIDECARS` | `64` | live port-forward sidecar containers, one per forward, not per connection; `0` means the built-in default, negative means unlimited |
| `-max-session` | `SWARMSHELL_MAX_SESSION` | `12h` | per-session maximum duration; `0` disables it |
| `-max-streams` | `SWARMSHELL_MAX_STREAMS` | `256` | concurrent streams (exec, logs, port-forward, event watches); `0` means the built-in default, negative means unlimited |
| `-metrics-addr` | `SWARMSHELL_METRICS_ADDR` | — | Prometheus listen address, e.g. `:9100`; empty disables it |
| `-policy-file` | `SWARMSHELL_POLICY_FILE` | — | authorization rule file (YAML); empty means every authenticated request is allowed |
| `-port` | `SWARMSHELL_PORT` | `9443` | gRPC listen port; `-listen` overrides it when set |
| `-self-signed` | `SWARMSHELL_SELF_SIGNED` | `false` | generate the server certificate at startup (no server cert/key needed); then needs `-ca-cert` or a shared secret. This is what `swarmshell init` deploys |
| `-server-cert` | `SWARMSHELL_SERVER_CERT` | — | server certificate |
| `-server-key` | `SWARMSHELL_SERVER_KEY` | — | server private key |
| `-sysfs-path` | `SWARMSHELL_SYSFS_PATH` | `/host/sys` | where the host's sysfs is mounted read-only, for the node's link MTUs; empty disables it |
| `-version` | — | — | print the build and protocol version and exit |
<!-- agent-flags:end -->

`-sysfs-path` expects the host's sysfs bind-mounted there **read-only**; an empty value
disables the link report. Without the mount the agent reports no links and the client
calls the underlay unknown — which is the honest answer, since a swarm service has its
own network namespace and would otherwise report its own veth's 1500.

An environment variable that is set but invalid (`SWARMSHELL_ALLOW_LEGACY_SECRET=flase`,
`SWARMSHELL_DRAIN_TIMEOUT=5` without a unit, a non-numeric port or limit) stops the agent
at startup with an error naming the variable, like an invalid flag — it no longer falls
back to the default silently. Booleans accept `1/true/yes/on` and `0/false/no/off`.

A shared secret shorter than 16 characters is accepted but logged as a `WARN` at startup
(length only, never the value); `swarmshell init` generates a 32-byte one.

If the agent cannot inspect a container, it refuses the exec, logs, port-forward, kill and
inspect request after authorizing and auditing it: the container's service is then unknown,
so a policy rule scoped to `services` could not have been applied.

### Shared-secret authentication

The client does not send the secret. It sends a proof computed from the secret
and the certificate of the connection carrying it, so the credential itself
never reaches the wire. That matters because in self-signed mode the client has
nothing to verify the agent against — the cert is regenerated on every restart,
on every node — and the old behaviour handed the raw secret to whatever server
answered. One capture was one credential valid on **every** node, each of which
holds the Docker socket.

`-allow-legacy-secret` (default on) still accepts the raw form so an agent
upgrade does not strand older clients; each agent logs a warning once when it
does. Turn it off once the clients are rolled forward.

Binding defeats credential theft and replay. It does not authenticate the agent
to the client: on an unverified connection, someone on the path still sees what
that session sends them. For an untrusted network, use a CA.

### Limits

The four limits above bound what a single node can be made to do. They exist
for blast radius, not rationing: a person driving a terminal holds a handful of
streams, and a busy TUI with several forwards and a log follow stays far below
the caps.

They matter because a port-forward creates a **container** on the node. One per
forward — that is, per target container and port — shared by every TCP
connection through it, and kept for a couple of minutes after the last one so a
reconnecting client does not pay the start again. Without a cap, a client that only ever spoke the protocol correctly could
open streams in a loop and exhaust the node's PIDs and memory, taking down every
Swarm workload sharing that machine. Over the cap the agent answers
`ResourceExhausted` and names the flag to raise — it refuses rather than queues,
because a queue turns a resource limit into unbounded waiting that the person on
the other end cannot tell apart from a hang.

The session timeouts end **abandoned** sessions: half an hour of silence in both
directions is not someone thinking, and a shell open for twelve hours is a shell
someone forgot. Set either to `0` to turn the check off — which is what they
used to default to, so a forgotten exec held a Docker attach for as long as the
agent ran.

Container-event watches count against `-max-streams` too. One is held open for
as long as an operator has a log view open, so exempting them would be a quiet
way around the cap.

Logs and port-forwards deliberately have **no** maximum lifetime: following a
log or holding a forward open for hours is the normal way to use them, and the
concurrency caps already bound the damage.

## Deploy

Deployed as a **global** Swarm service. The TLS key is injected via a Docker
**secret** (not a bind mount); the Docker socket is bind-mounted read-write
(exec needs write).

1. **Provide certs.** Production certs come from your own PKI (the agent does no
   PKI bootstrap). For local testing only:

   ```sh
   ./deploy/gen-dev-certs.sh certs "DNS:node1,IP:10.0.0.5"
   ```

2. **Create secrets** on a Swarm manager:

   ```sh
   ./deploy/secrets.sh certs/ca.crt certs/agent.crt certs/agent.key
   ```

3. **Publish the image** to a registry every node can reach. The included
   `.gitlab-ci.yml` pushes it to the GitLab Container Registry at
   `$CI_REGISTRY_IMAGE/agent` on default-branch commits and tags. To build/push
   manually instead (context is the repo root — the whole shared module):

   ```sh
   make agent-image VERSION=v1.0.0
   docker tag swarmshell-agent:v1.0.0 registry.gitlab.example.com/your-group/swarmshell/agent:v1.0.0
   docker push registry.gitlab.example.com/your-group/swarmshell/agent:v1.0.0
   ```

4. **Deploy the stack.** Point `SWARMSHELL_AGENT_IMAGE` at that image, log in to
   the registry, and deploy with `--with-registry-auth` so every node receives
   the credentials a global service needs to pull from a private registry:

   ```sh
   export SWARMSHELL_AGENT_IMAGE=registry.gitlab.example.com/your-group/swarmshell/agent:latest
   docker login registry.gitlab.example.com
   docker stack deploy --with-registry-auth -c deploy/agent-stack.yml swarmshell
   ```

### Health check

The image carries a Docker `HEALTHCHECK` that runs the agent binary itself as
the probe (`/agent -healthcheck`, exec form — the image is distroless and has
no shell). Because it is in the image, an image-only agent update (the TUI's
image update) is enough to turn it on; `init --force` is not needed. The probe:

1. reads the agent's command line from `/proc/1/cmdline` (Docker does not pass
   the service's args to a health check) and resolves the listen address the
   way the agent does — `-port`, `-listen`, `SWARMSHELL_*` env, defaults;
2. dials that port on `127.0.0.1` with TLS (`InsecureSkipVerify`: it is the
   container's own loopback) and calls `Version` without credentials. A reply,
   or the shared-secret layer's `Unauthenticated`, or — with `-ca-cert` — the
   TLS refusal of a client without a certificate, all prove the listener is
   serving; refused, reset or silent for 3s is a failure;
3. pings Docker over the agent's socket. This catches the one failure a restart
   fixes and nothing else reports: a daemon restarted with live-restore
   recreates `/var/run/docker.sock`, and the agent's bind mount keeps pointing
   at the dead one.

Timings: every 10s, 10s timeout, 6 retries, 30s start period. A dead or wedged
agent is replaced after a minute or two; a brief daemon restart is not enough
to trip it — the daemon runs no probes while it is down. Swarm holds a new task
in `starting` until its first passing probe, so a rolling agent update now
takes about 10s per node longer. `swarmshell init` and the stack files set the same timings but leave the
command to the image, so an agent rolled back to an image without the probe
just has no health check rather than a restart loop. The result, with the
probe's one-line reason, is in `docker inspect --format '{{json .State.Health}}'
<container>` on the node.

## Reachability model

The agent listens on `:9443` published with **`mode: host`**. Because the
service is `global`, every node runs one agent task and publishes `9443` on that
node's **own** interface — so `CLI → nodeN:9443` always reaches the agent task
**on nodeN**. This is exactly the direct-routing model the CLI uses (resolve the
node via the manager API, then connect straight to that node).

This deliberately does **not** use the Swarm routing mesh (which would load
balance `9443` across all agents and break per-node targeting).

Security posture:

- **Authentication is mTLS or a shared secret.** With `-ca-cert` and a server
  certificate, a connection without a valid client cert signed by that CA is
  rejected (`RequireAndVerifyClientCert`). With `-self-signed` and no CA, the
  connection-bound shared secret is the only authentication; with both, client
  certificates are verified as well.
- The raw Docker socket is **never** exposed to the network, but the gRPC API
  that is reachable is broad: 17 RPCs, among them exec, logs, port-forward and
  destructive ones (`Prune`, `RemoveVolume`, `KillContainer`). Whoever
  authenticates can call all of them unless a `-policy-file` restricts them.
- As defense-in-depth, restrict `9443` at the host firewall to operator
  networks. If you do not want it on the public interface, bind the published
  port to an internal address or front it with a management network.

## Authorization

`internal/auth` defines the `Authorizer` interface. The v1 default,
`auth.AllowAll`, permits every client that authenticated (a cert verified against the trusted CA, or the shared secret).
To enforce a richer policy (per-user/per-service allowlists, deny `root`,
command allowlists), implement `Authorizer` and pass it to `server.New` — the
exec bridge is untouched. Every decision (allow/deny + reason) is audited.

Without writing Go, `-policy-file` (or `swarmshell init --policy-file`) loads a
rule file — actions × services × ports × exec users × volumes × (with client certs)
identities, first match wins, a required `default`. It guards against
accidents and records intent; it is not access control, because every write to
services, secrets and stacks goes to the manager with the operator's own Docker
credentials and never passes an agent. The format and its limits are in the
docs, chapter "Authorization policy".

The actions are `container.list`, `container.events`, `kill`
(`KillContainer`), `inspect` (`InspectContainer`, which includes the
container's environment) — the last two deliberately not under `container.*`,
so an older `allow: [container.*]` grants neither; only `*` covers them —
`exec`, `logs`,
`portforward`, `stats.read`, `image.list`, `image.prune`, `image.prune.all`,
`volume.list`, `volume.create`, `volume.remove`, `network.inspect`
(`NetworkEndpoints`), and for disk cleanup
`reclaim.read` (the reclaimable figures), `container.prune`, `buildcache.prune`,
`network.prune` and `volume.prune`. The `Prune` RPC authorizes every category
on its own: "every unused image" is `image.prune.all`, "untagged images only" is
`image.prune`. A scheduled prune is authorized like a request from the identity
`scheduler`, so `deny: [volume.prune]` also keeps volumes out of the schedule.

## Prune schedule

The schedule is stored as **container labels** on the agent service
(`TaskTemplate.ContainerSpec.Labels`) — the only configuration an agent on a
worker can read, by inspecting its own container through the local socket. The
agent reads them once at start; changing them is a service update, so the
agents restart one by one. `swarmshell node prune-schedule set` and the TUI (Nodes
tab, `S`) edit them; `swarmshell init --force` keeps them.

| Label | Default | Meaning |
| --- | --- | --- |
| `swarmexec.prune.enabled` | — (no labels: off) | `true` runs the schedule |
| `swarmexec.prune.schedule.days` | every day | `mon,tue,…,sun`; ranges like `mon-fri` |
| `swarmexec.prune.schedule.start` | `00:00` | first run of the day, `HH:MM` |
| `swarmexec.prune.schedule.times` | `1` | runs per day (1–24), the day split evenly from `start` |
| `swarmexec.prune.schedule.tz` | `UTC` | IANA time zone of `days` and `start` |
| `swarmexec.prune.categories` | `containers,images,buildcache,networks` | also `dangling-images`, and `volumes` (never a default) |
| `swarmexec.prune.containers.until` | `24h` | keep stopped containers this long after they stop; `0` keeps none |
| `swarmexec.prune.filter.label` | — | only prune objects with these labels (`key` or `key=value`, comma separated); build cache is skipped |

A label that does not parse is logged and disables the schedule; the agent
starts regardless. A run belongs to the weekday it happens on, in `tz`.

## Audit & observability

- **Failed authentication** is not an audit event (no identity yet) but is never
  silent: `swarmexec_auth_failures_total{reason}` counts every failed shared-secret
  check (`missing`, `invalid`, `legacy_refused`), and the operational log gets a
  `WARN authentication failed` line with `peer` and `reason` — the first
  occurrence at once, then at most one per peer and reason per minute with
  `suppressed_since_last`. A credential-less call from loopback is the agent's own
  health probe and is neither counted nor logged.

- **Audit log** (`-audit-dest`): one structured JSON line per event, each with
  `component=audit`, `identity`, `identity_verified` and an `event` field to
  filter on:
  - `auth_decision` — every allow/deny, with the reason and what was asked:
    `action`, `container_id`, `service`, plus `port`, `user` (the effective exec
    user), `volume` and `client_addr` where the action carries them. Never the
    command line or environment. Allowed *polled* reads (`stats.read`,
    `volume.list`, `image.list`, `reclaim.read`, `network.inspect`,
    `container.list`) are written once per identity and action per minute, the
    next one carrying `suppressed` (how many it stands for); denials are never
    thrown away
  - `session_start` / `session_end` — exec (user, command, tty; exit code,
    duration, bytes in/out)
  - `logs_start` / `logs_end` — log streams (follow; duration, bytes out)
  - `forward_start` / `forward_end` — port-forwards (port, sidecar; duration,
    bytes in/out)
  - `event_watch_start` / `event_watch_end` — container event watches (the
    count of events, never their content)
  - `container_list` — discovery (filter and match count, never the listing)
  - `volume_create`, `volume_remove`, `image_prune` — with outcome and error
  - `container_kill`, `container_inspect` — with the container, service, outcome
    and error (an inspect document is never recorded: it carries the environment)
  - `prune` — one record per category of a `Prune` call or a scheduled run
    (`trigger` = `manual` / `schedule`, `category`, `freed_bytes`, `count`,
    `skipped`, outcome and error)

  Payload bytes are never logged.
- **Operational logs** go to stderr at the configured level/format.
- **Metrics** (optional, `-metrics-addr`; `swarmshell init --metrics-port 9464`
  sets it and publishes the port): `/metrics` exposes `swarmexec_agent_info`
  (build and protocol version), active/total exec sessions, active/total
  streams per streaming RPC (`swarmexec_active_streams{method}`,
  `swarmexec_streams_total{method}`), auth denials, cap refusals per limit, and
  bytes transferred (exec, logs and port-forward). A scrape config, alert rules and a
  Grafana dashboard are in [`deploy/monitoring/`](deploy/monitoring/).

## Rotating certs

Certs are external; rotation is a redeploy:

1. Issue new server cert/key from your CA.
2. Create new **versioned** secrets (Swarm secrets are immutable):

   ```sh
   docker secret create swarmexec_cert_v2 agent.crt
   docker secret create swarmexec_key_v2  agent.key
   ```

3. Update `deploy/agent-stack.yml` to reference the new secret names and
   redeploy (`docker stack deploy …`). `update_config.order` is `stop-first`
   (host-mode port 9443 admits one task per node), so each node's agent is
   briefly down while its task is replaced; nodes roll one at a time.
4. Remove the old secrets once the rollout completes.

To rotate the **CA**, distribute a bundle CA (old + new) first, roll all
server/client certs onto the new CA, then drop the old CA from the bundle.

## Non-goals

An agent serves **its own node only**. There is no exec into a container on
another node, because that is the client's job: it asks the manager which node
runs the target, then connects to that node's agent directly.

The project-wide non-goals are in the [top-level README](../README.md#non-goals).
