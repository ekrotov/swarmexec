# swarmshell

> **Renamed: `swarmexec` is now `swarmshell`.** Since v2.0.0 the command is
> `swarmshell` and the agent image is `swarmshell/agent`. The old name keeps
> working — the installer and the Homebrew formula leave a `swarmexec` symlink,
> `SWARMEXEC_*` variables are still read, a configuration in
> `~/.config/swarmexec` is still found, and the agent image is still published
> as `logleio/swarmexec-agent` so clusters deployed before v2.0.0 keep
> updating. Nothing a deployed agent looks at was renamed — not the protocol,
> not the Swarm objects, not the labels, not the metrics.
> [What to change, and what to leave alone →](https://swarmshell.dev/docs/install#renamed)
>
> This repository keeps the name `swarmexec`, so every existing link, clone and
> release URL still resolves.

**`docker exec`, logs, port-forward and a terminal UI for any container in a Docker Swarm — from one terminal, without SSH to the node that runs it.**

🌐 **Website and full documentation: [swarmshell.dev](https://swarmshell.dev)** — [docs](https://swarmshell.dev/docs) · [recipes](https://swarmshell.dev/examples) · [how it compares](https://swarmshell.dev/docker-swarm-exec-alternatives) · [release notes](https://swarmshell.dev/releases)

![swarmshell vs docker exec: instead of docker node ls → find the node → ssh node-3 → docker exec, just run `swarmshell exec web -- sh`](site/demo.gif)

Docker Swarm schedules tasks from the manager, but a container's shell, its logs,
a port nobody published and the volume on its disk live on one node — and the
manager API reaches none of them. swarmshell (also written *swarm-exec*) puts a
small agent on every node and asks it directly. The
[website](https://swarmshell.dev) shows the mechanism as an animated
scene: health, exec, port-forward and `logs -f`.

swarmshell does not replace the Docker CLI and does not want to. It is the layer you
live in on an ordinary day — logs, a shell, a forwarded port, a checked deploy;
`docker` remains the primitive underneath and the canonical source. Nothing here is
hidden from `docker`, and nothing requires it to be absent.
[What each one is for →](https://swarmshell.dev/docs/next-to-docker)

## What it does

- **Exec anywhere** — `swarmshell exec web -- sh` opens a shell in the task, on whatever node it runs. [Targets →](https://swarmshell.dev/docs/exec)
- **Copy files in, out and between containers** — `swarmshell cp ./patch.sql db:/tmp/`, and `web.1:/etc/nginx.conf db.2:/tmp/` across two nodes. Nothing is needed inside the container, not even tar. [cp →](https://swarmshell.dev/docs/exec#cp)
- **Logs of a service or a whole stack** — every replica in one stream, following containers across replacement. [logs →](https://swarmshell.dev/docs/logs)
- **Port-forward** to ports nobody published, without touching the stack. [port-forward →](https://swarmshell.dev/docs/port-forward) · [recipe: forward a database port](https://swarmshell.dev/examples#forward-db)
- **A terminal UI** for services, volumes, networks, secrets, configs and nodes — across several clusters in one session, with live CPU/RAM and health. [The TUI →](https://swarmshell.dev/docs/tui#tui)
- **Stack diff and a pre-deploy check for CI** — a content diff of a file against the deployed stack, and a security gate before `stack deploy`. [stack diff →](https://swarmshell.dev/docs/stack)
- **Disk cleanup per node** — what stopped containers, images, build cache, networks and volumes cost on each node, a per-category prune that never touches swarm overlays, and a cluster-wide prune schedule the agents run themselves. [Pruning a node →](https://swarmshell.dev/docs/tui-nodes#nodeprune)
- **Secret rotation that keeps the name** — `swarmshell secret rotate NAME --from-file new.txt` gives a secret in use new content without a `_v2` rename; resumable if interrupted. [secret rotate →](https://swarmshell.dev/docs/secrets)
- **A security report** of the whole cluster, as Markdown you can file and compare. [security report →](https://swarmshell.dev/docs/security-scan#securityreport)
- **An MCP server for AI assistants** — `swarmshell mcp` lets Claude Code and friends read status, logs and stack diffs of the services you opt in by label; read-only apart from an opt-in single command (`exec_run`, only where a service's labels allow it), labels hidden from the assistant. [mcp →](https://swarmshell.dev/docs/mcp)
- **Its own identity and audit** — mTLS or a connection-bound shared secret, an audit log, an optional policy file. [Authentication →](https://swarmshell.dev/docs/authentication)

Apache-2.0, self-hosted, no telemetry, no node limit. Docker Engine 19.03 or newer.
The client asks swarmshell.dev/latest.json at most once a day
whether a newer release exists, sending nothing about you or your cluster;
`ui.check_updates: false` turns it off.

Whole workflows — debugging a crash-looping service, shelling into one replica,
gating a deploy in CI — are in the [recipes](https://swarmshell.dev/examples),
CLI and TUI side by side.

## Install

```sh
curl -fsSL https://swarmshell.dev/install.sh | sh   # Linux, macOS — verifies the checksum
brew install ekrotov/swarmshell/swarmshell                         # macOS, Linux
scoop bucket add swarmshell https://github.com/ekrotov/scoop-swarmshell
scoop install swarmshell                                          # Windows
```

Or take a binary from the [latest release](https://github.com/ekrotov/swarmexec/releases/latest). [Install →](https://swarmshell.dev/docs/install) · [What changed in each release →](https://swarmshell.dev/releases)

## Quick start

```sh
swarmshell --context prod init      # deploy the agent to every node, write the client config
swarmshell ps                       # what you can exec into, and on which node
swarmshell exec web -- sh           # a shell in a task of the service "web"
swarmshell cp web:/etc/app.conf .   # a file out of it, no tar needed in the image
swarmshell ui                       # the terminal UI
```

[Quick start →](https://swarmshell.dev/docs/install#quickstart)

## How it works

```
your terminal ──gRPC (mTLS or bound secret)──> agent on node N ──docker.sock──> container
      │
      └── Docker manager API: which node runs the task, and its container id
```

The **agent** runs as a global Swarm service, one task per node, with the node's
Docker socket mounted. The **client** asks the manager where the target runs and
connects straight to that node's agent — there is no mesh between agents.
[How it works →](https://swarmshell.dev/docs#model)

## Non-goals

No mesh between agents, no web UI, and no PKI bootstrap: certificates come from
your own CA, or the agent self-signs and clients authenticate with a shared
secret instead. Each half has its own limits —
[agent](agent/README.md#non-goals), [client](client/README.md#non-goals).

## Documentation

The full documentation lives at **[swarmshell.dev/docs](https://swarmshell.dev/docs)**:
[configuration](https://swarmshell.dev/docs/configuration) ·
[Docker contexts and SSH](https://swarmshell.dev/docs/contexts) ·
[all commands](https://swarmshell.dev/docs/cli) ·
[the TUI](https://swarmshell.dev/docs/tui#tui) ·
[monitoring](https://swarmshell.dev/docs/agents#monitoring) ·
[policy file](https://swarmshell.dev/docs/authentication#policy) ·
[exit codes](https://swarmshell.dev/docs/configuration#exit)

In this repository:

- [`docs/manual-setup.md`](docs/manual-setup.md) — deploying the agent by hand with your own CA, the agent and client flags, troubleshooting, production notes.
- [`docs/related-work.md`](docs/related-work.md) — how swarmshell compares with d4s, swarmcli, Portainer, Swarmpit, Komodo and the older swarm-exec scripts; the short version is the [comparison on the website](https://swarmshell.dev/docker-swarm-exec-alternatives) (SSH, docker contexts, Portainer, Swarmpit, lazydocker, socat tunnels, kubectl).
- [`DEVELOPMENT.md`](DEVELOPMENT.md) — building, tests, the documentation site, the release pipeline.
- [`CONTRACT.md`](CONTRACT.md) and [`proto/swarmexec.proto`](proto/swarmexec.proto) — the wire protocol; [`agent/README.md`](agent/README.md), [`client/README.md`](client/README.md) — the two components' internals.

The agent image is public on Docker Hub as [`swarmshell/agent`](https://hub.docker.com/r/swarmshell/agent).
Source: [gitlab.logle.io/cs-public/swarm-remote-exec](https://gitlab.logle.io/cs-public/swarm-remote-exec), mirrored to [github.com/ekrotov/swarmexec](https://github.com/ekrotov/swarmexec).

## License

swarmshell is open source under the [Apache License 2.0](LICENSE).

Copyright 2026 Cloud Surfers GmbH.

Contributions are welcome under the same license and require a DCO sign-off
(`git commit -s`) — see [`CONTRIBUTING.md`](CONTRIBUTING.md).

If you redistribute swarmshell — as source, as a binary, or inside a derivative
work — the license requires you to keep the [`LICENSE`](LICENSE) and
[`NOTICE`](NOTICE) files with it, so the attribution to this project travels
along. Modified files must be marked as changed.
