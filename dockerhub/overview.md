# swarmshell agent

**`docker exec`, logs and port-forward for any container in a Docker Swarm** —
from one terminal, without SSH to the node that runs the task and without
publishing a port. Plus a terminal UI across several clusters, volumes across all
nodes, a content diff of deployed stacks, and a security gate before
`docker stack deploy`. Apache-2.0, no node limit, no telemetry.

🌐 **Website & documentation:** <https://swarmshell.dev> ·
📦 **Source:** <https://github.com/ekrotov/swarmexec>

This image is the **agent**: it runs as a **global** Swarm service (one task per
node), has the local Docker socket mounted, and serves a TLS gRPC endpoint (mTLS, or self-signed + shared secret) that
the `swarmshell` CLI connects to. The CLI resolves which node hosts your target
via the Swarm manager API, then talks **directly** to that node's agent.

```
operator terminal ──gRPC/mTLS──> agent(nodeN) ──docker.sock──> container
        │
        └── Docker manager API (TaskList / NodeInspect) to resolve node + container id
```

## Why

Swarm has no built-in cluster-wide `docker exec`: containers, volumes and images
are node-local, so the manager API only exposes services/tasks — not a shell into
the container on a worker. swarmshell closes that gap with a small persistent
agent and a scriptable CLI/TUI, with its own auth and audit log.

## Tags

- `:latest` — the latest **stable** release.
- `:vX.Y.Z` — a specific release (recommended to pin in production).

## Quick start

The easy path provisions the agent on every node from your machine (needs a
Docker context pointing at a Swarm manager, including an `ssh://` context):

```sh
swarmshell init                       # deploy the agent fleet + write client config
swarmshell ps                         # list what you can exec into
swarmshell exec <service> -- sh       # interactive shell into a task
swarmshell logs <service>             # stream logs
swarmshell volume ls                  # swarm-wide volume view
swarmshell ui                         # interactive TUI
```

Pin this image explicitly if you like:

```sh
swarmshell init --image swarmshell/agent:latest
```

### Manual deploy (global service)

The agent refuses to start without TLS configuration or `-self-signed`, so the
manual path needs a shared secret. Create it once on a manager, then create the
service (self-signed server certificate, shared-secret authentication):

```sh
openssl rand -base64 32 | docker secret create swarmexec_agent_secret -

docker service create \
  --name swarmexec_agent \
  --mode global \
  --label swarmexec.role=agent \
  --secret swarmexec_agent_secret \
  --mount type=bind,src=/var/run/docker.sock,dst=/var/run/docker.sock \
  --publish mode=host,target=9443,published=9443 \
  --update-order stop-first \
  swarmshell/agent:latest \
  -self-signed -agent-secret-file=/run/secrets/swarmexec_agent_secret
```

The agent listens on host port **9443** on every node. Put the same secret in
the client config (`agent_secret`, plus `insecure: true` for the self-signed
certificate); `swarmshell init` does all of this for you. For CA-verified mTLS
use the stack files in the project repository (`agent/deploy/`) and the docs.

## Security

- **mTLS** (CA-verified) or **self-signed + shared secret** authentication.
- Every action is recorded in an **audit log**.
- The agent needs the Docker socket, so treat access to it as
  root-equivalent on that node and lock down the port/credentials accordingly.

## Configuration (agent)

Every flag has an environment-variable equivalent. The full table is at
<https://swarmshell.dev/docs/agents#flags>.

The four you are most likely to set here: `SWARMSHELL_LISTEN` (listen address,
default `:9443`), `SWARMSHELL_LOG_LEVEL` (`debug|info|warn|error`, default
`info`), `SWARMSHELL_LOG_FORMAT` (`json|text`, default `json`) and
`SWARMSHELL_AUDIT_DEST` (`stdout|stderr|<file>`, default `stdout`).

Operational and audit logs go to the container's stdout/stderr, so they land in
your Docker log driver (`docker service logs swarmexec_agent`).

## Links

- **Documentation:** <https://swarmshell.dev/docs> — install,
  quick start, configuration, authentication, every command, the TUI.
- **Manual agent setup** with your own CA, troubleshooting, security notes:
  [docs/manual-setup.md](https://github.com/ekrotov/swarmexec/blob/main/docs/manual-setup.md).
- **CLI binaries** (Linux / macOS / Windows) are attached to each
  [release](https://github.com/ekrotov/swarmexec/releases); or
  `curl -fsSL https://swarmshell.dev/install.sh | sh`.
- **Source:** <https://github.com/ekrotov/swarmexec>, mirrored from
  <https://gitlab.logle.io/cs-public/swarm-remote-exec>.

## License

Apache-2.0 — © 2026 Cloud Surfers GmbH. The `LICENSE` and `NOTICE` files ship
inside the image at `/licenses/`.

---

*The `swarmshell` CLI and this agent are versioned together — keep them on
matching versions (`swarmshell doctor` flags version skew).*
