# Manual setup, configuration reference and troubleshooting

<!-- Moved out of the top-level README, unchanged; the README now keeps the essentials and points to https://swarmshell.dev for the rest. -->

`swarmshell init` sets the agents up in one command — see [Quick start](https://swarmshell.dev/docs/install#quickstart). This page is the long way round: deploying the agent stack by hand with your own CA (mTLS), the agent and client flags, troubleshooting, production notes and tear-down.

## 3. Set up the agent (server side)

### Quick start — `swarmshell init` (recommended)

If your Docker CLI already targets the swarm (e.g. `docker context use prod`,
including an `ssh://` context), one command provisions everything via the
manager API — no certificate handling, no stack file:

```sh
swarmshell init                 # deploys the agent on every node + writes your client config
swarmshell init --image <reg>/agent:v1.0.7   # pin a specific image
swarmshell init --port 8443     # use a custom port everywhere (default 9443)
swarmshell init --force         # update an already-deployed agent
swarmshell init --force --allow-legacy-secret=false   # …and stop accepting the raw secret
```

`init` first shows **which Docker context** it will deploy into. If you have
several contexts it lets you pick one (the active one is the default); with a
single context it just tells you. `--context <name>` (or `$DOCKER_CONTEXT`)
selects non-interactively. It then creates a shared-secret Docker secret,
deploys the agent as a **global** service in self-signed mode (host port 9443 on
every node), passes your local registry credentials so nodes can pull a private
image, waits for the agents to come up (showing `agents: X/Y running`), and
writes `~/.config/swarmshell/config.yaml` (secret + `insecure: true` +
`addr_mode: ip`). After it finishes, `swarmshell ps` / `ui` / `exec` / `volume`
just work.

> If a command later reports **“no swarmshell agent found in this swarm — run
> `swarmshell init`”**, the agent isn't deployed (or isn't reachable) — run
> `init` to provision it. To diagnose the whole swarm (manager reachable, agent
> deployed, each node's agent reachability + version), run **`swarmshell doctor`**
> — it flags nodes whose agent is unreachable or too old (run
> `swarmshell init --force` to update those). It also compares the deployed
> agent service against the spec `init` writes and reports what is missing, and
> shows each node's clock against your own — a node more than two seconds out
> is marked, because that is where certificate lifetimes and log timestamps
> start to mislead. A service deployed from the stack files below is not
> reported for the ways it legitimately differs (overlay network, `-listen`,
> mTLS secrets).

The manual paths below give you full control (mTLS, custom stack) if you prefer.

### Step 3.1 — Get certificates

This guide sets up mTLS (CA-verified client certificates). You need:

| File | Purpose | Key requirement |
|------|---------|-----------------|
| `ca.crt` | CA that signs both server and client certs | shared by agent + operators |
| `agent.crt` / `agent.key` | the agent's server certificate | **SAN must match how the cli dials the node** (see note) |
| `operator.crt` / `operator.key` | one per operator | **CN = the operator identity** used for authz + audit |

> **SAN note.** The cli dials a node by its **hostname** (default `--addr-mode
> hostname`) or its **IP** (`--addr-mode ip`). The agent's server certificate
> must carry a matching SAN. For a swarm whose nodes are `node1/node2/node3`,
> issue the server cert with `DNS:node1,DNS:node2,DNS:node3` (and/or the node
> IPs). One shared server cert with all node SANs is simplest.

For **testing only**, generate a throwaway CA + server + operator certs:

```sh
# args: <output-dir> <server-SAN-list>
./agent/deploy/gen-dev-certs.sh certs "DNS:node1,DNS:node2,DNS:node3,IP:10.0.0.1"
# -> certs/{ca.crt, agent.crt, agent.key, operator.crt, operator.key}
```

### Step 3.2 — Make the agent image available to every node

A **global** service runs on all nodes, so every node must be able to pull the
image from a registry they can all reach.

**GitLab Container Registry (recommended).** The included
[`.gitlab-ci.yml`](../.gitlab-ci.yml) builds and pushes the agent image on every
default-branch commit and tag to:

```
$CI_REGISTRY_IMAGE/agent:<version>      # e.g. registry.gitlab.example.com/your-group/swarmshell/agent:latest
```

Nothing to build by hand — just note that image path for step 3.4.

**Build/push manually** (any other registry):

```sh
make agent-image VERSION=v1.0.0
docker tag swarmshell-agent:v1.0.0 registry.example.com/swarmshell/agent:v1.0.0
docker push registry.example.com/swarmshell/agent:v1.0.0
```

**Single-node swarm** can skip the registry and just build locally
(`make agent-image VERSION=v1.0.0` → `swarmshell-agent:v1.0.0`).

### Step 3.3 — Create the Docker secrets

The CA/cert/key are injected as Docker **secrets** (the key is never a bind
mount). Run on a manager:

```sh
./agent/deploy/secrets.sh certs/ca.crt certs/agent.crt certs/agent.key
# creates secrets: swarmexec_ca, swarmexec_cert, swarmexec_key
```

(`docker secret create` reads the files locally and sends their contents to the
manager, so this works even over an `ssh://` Docker context.)

### Step 3.4 — Deploy the stack

The stack file is [`agent/deploy/agent-stack.yml`](../agent/deploy/agent-stack.yml).
Its `image:` defaults to `${SWARMSHELL_AGENT_IMAGE:-...}`, so point that variable
at the image from step 3.2 (or edit the file). From a manager:

```sh
# 1. tell the stack which image to use
export SWARMSHELL_AGENT_IMAGE=registry.gitlab.example.com/your-group/swarmshell/agent:latest

# 2. log in to the registry so the manager can authenticate
docker login registry.gitlab.example.com
#    (in CI/headless, use a deploy token:
#     docker login -u <token-name> -p <token> registry.gitlab.example.com)

# 3. deploy — --with-registry-auth forwards the login to every node so the
#    GLOBAL service can pull from the private registry on all of them
docker stack deploy --with-registry-auth -c agent/deploy/agent-stack.yml swarmshell
```

> **`--with-registry-auth` is required** for a private registry: without it the
> manager pulls fine but the other nodes have no credentials and their agent
> tasks fail with a pull/authentication error.

This creates a `global` service `swarmexec_agent` (one task per node), mounts
`/var/run/docker.sock` read-write and `/sys` read-only (link MTUs only; sysfs
carries no addresses), attaches the secrets, and publishes `9443`
with **`mode: host`** so `node:9443` always reaches the agent **on that node**
(the direct-routing model the cli relies on — not the routing mesh).

### Step 3.5 — Verify

```sh
docker service ls                         # swarmexec_agent should be N/N
docker service ps swarmexec_agent         # one Running task per node
docker service logs swarmexec_agent       # JSON startup + audit lines
```

### Alternative: self-signed + shared secret (less cert management)

Provisioning per-node server certs (and getting the SANs right) is fiddly. The
agent can instead **generate its own server certificate at startup** — SANs are
taken from the Docker node info, so it is automatically valid for the node's
hostname and address — and authenticate clients with a **shared secret**
(Portainer-style). There is then only **one** secret to manage and no server
cert/key or per-node SANs at all.

```sh
# 1. one shared secret for the whole fleet
openssl rand -base64 32 | docker secret create swarmexec_agent_secret -

# 2. deploy the self-signed stack (no server cert/key secrets needed)
#    the default agent image is public on Docker Hub, so no registry login:
docker stack deploy -c agent/deploy/agent-stack-selfsigned.yml swarmshell
```

Client side — put the same secret in `~/.config/swarmshell/config.yaml`:

```yaml
agent_secret: <the value created above>
insecure: true        # self-signed agent — no CA to verify against
addr_mode: ip
operator: eugen       # reported in the agent audit log (default: OS username)
```

Trade-off vs. full mTLS: the shared secret is one fleet-wide credential, and
`insecure: true` skips server-cert verification. You lose per-operator
certificate identity — though the client still reports an `operator` name for
audit. To keep per-operator identity, additionally provide a client CA
(`swarmexec_ca` secret + `-ca-cert=/run/secrets/swarmexec_ca`): the agent then
self-signs its server cert **and** verifies operator client certs.

**What `insecure: true` does and does not cost you.** It does *not* put the
secret at risk: the client never sends it. It sends a proof computed from the
secret and the certificate of the connection it is travelling on, so a server
that answered the connection — including one that presented a certificate you
did not verify — receives nothing that works against a real agent. That closes
the attack that mattered: capture one credential, replay it to every node, get
Docker-socket access on each.

**Upgrading from before v1.17.3.** A v1.17.3 client sends only the bound proof,
so it cannot authenticate to an older agent, which does not know that form.
Update the agents first:

```sh
swarmshell init --force
```

If you need the client working against not-yet-updated agents in the meantime,
add `legacy_secret: true` to the client config — it then also sends the raw
secret, with the exposure described above. Remove it once the agents are
current, then close the door behind you:

```sh
swarmshell init --force --allow-legacy-secret=false
```

After that the agents refuse the raw secret outright, so no client can put the
credential on the wire by accident.

**The agent proves itself too (v2.1.0).** The secret both sides hold answers in
both directions: before anything travels over a new connection, the client
sends a one-off challenge and requires an answer only a holder of the secret
could compute, over that connection's certificate. An impostor cannot compute
it, and cannot relay a real agent's — the real answer is bound to the real
agent's certificate. An agent older than v2.1.0 answers nothing, which is
indistinguishable from an impostor answering nothing, so the client permits it
by default and says so (`swarmshell doctor` names the node and does not call
the cluster healthy). Set `require_agent_proof: true` — globally or per context
— once a cluster's agents are current. A *wrong* answer is refused either way.

What remains is eavesdropping. Someone who can place themselves on the path is
now detected before the client sends anything, but a connection whose
certificate you chose not to verify is still only as trustworthy as that
choice. So: self-signed + secret is fine on a network you trust; on one you do
not, provision a CA and drop `insecure`.

The two modes use different agent flags:

| | mTLS (default) | self-signed + secret |
|---|---|---|
| server cert | provisioned (`-server-cert`/`-server-key`) | generated at startup (`-self-signed`) |
| client auth | client cert verified vs CA (`-ca-cert`) | shared secret (`-agent-secret-file`) |
| operator identity | client cert CN | `operator` header (or client cert CN if CA also set) |
| client config | `ca` + `cert` + `key` | `agent_secret` + `insecure` (+ `require_agent_proof`) |
| agent authenticated | by the CA, at the handshake | by its answer to the client's challenge |

---

## 4. Connect with the client (operator side)

### Step 4.1 — Get the cli and your operator cert

Install the client — the script picks the build for your machine, verifies it
against the release's `SHA256SUMS`, refuses an unverified binary, and never uses
sudo ([read it first](../site/install.sh)):

```sh
curl -fsSL https://swarmshell.dev/install.sh | sh
curl -fsSL https://swarmshell.dev/install.sh | SWARMSHELL_VERSION=v1.19.2 sh   # a specific release
```

Or with a package manager, so `brew upgrade` / `scoop update` keep the client in
step with the agents:

```sh
brew install ekrotov/swarmexec/swarmshell                                   # macOS, Linux
scoop bucket add swarmshell https://github.com/ekrotov/scoop-swarmshell && scoop install swarmshell   # Windows
```

Or put a build from `./bin/swarmshell` on your `PATH`. For mTLS, have your
`ca.crt`, `operator.crt`, `operator.key` available locally.

Shell completion (completes service names, slots, stacks and contexts — it asks
only the manager, gives up after two seconds, and never prompts over ssh):

```sh
swarmshell completion bash > ~/.local/share/bash-completion/completions/swarmshell
swarmshell completion zsh  > "${fpath[1]}/_swarmshell"
# macOS with Homebrew: $(brew --prefix)/share/zsh/site-functions/_swarmshell
```

Installed with `brew`, the completions are already in place — the formula
generates them.

### Step 4.2 — Point the cli at a Swarm manager

The cli queries the **manager API** to resolve a target to a node. It uses your
**Docker CLI context** the same way `docker` does — including `ssh://` endpoints
— so if `docker ps` already works against your swarm, so does swarmshell.
Resolution order (highest first):

```sh
swarmshell --context pk ps          # explicit context (a)
export DOCKER_CONTEXT=pk           # or via env                       (b)
export DOCKER_HOST=tcp://mgr:2376  # or a raw host (TLS via DOCKER_TLS_VERIFY/_CERT_PATH)  (c)
swarmshell ps                       # else the active context from ~/.docker/config.json (d)
```

So with an `ssh://root@manager` context (e.g. `docker context use pk`),
`swarmshell ps` simply works from your workstation — no need to run on a manager
or expose the API over TLS.

Over an `ssh://` context the manager API and the node agents each get their own
ssh connection, and there is one per exec, log stream, port-forward and refresh.
They **share one transport** via OpenSSH's `ControlMaster`, so only the first
pays for the handshake and the authentication — measured on a three-node cluster
behind a jump host, `swarmshell doctor` went from 8 authentications and 3.6 s to
2 and 1.0 s. The sockets live in `$XDG_RUNTIME_DIR/swarmshell/ssh/` (mode 0700)
and the shared connection exits 60 s after the last command. Set
`SWARMSHELL_SSH_MULTIPLEX=0` to turn it off; it is unavailable on Windows, whose
OpenSSH does not implement connection sharing.

A key with a passphrase works without `ssh-add`: with OpenSSH 8.4 or newer,
swarmshell answers ssh's `SSH_ASKPASS` and asks you — in the TUI as a dialog,
otherwise on the terminal — for the passphrase, a password or an unknown host
key. With older OpenSSH or on Windows the TUI offers to run `ssh-add` for you and
the CLI prints the exact command. `SWARMSHELL_SSH_ASKPASS=0` switches asking off.
See [ssh passphrases and questions](https://swarmshell.dev/docs/contexts#sshprompt).

### Step 4.3 — Provide the mTLS material

Via flags, env vars, or a config file (precedence: defaults → file → env →
flags). Config file lives at `~/.config/swarmshell/config.yaml` (override with
`$SWARMSHELL_CONFIG`):

```yaml
# ~/.config/swarmshell/config.yaml
ca:   /home/me/certs/ca.crt
cert: /home/me/certs/operator.crt
key:  /home/me/certs/operator.key
port: 9443           # default
addr_mode: hostname  # or "ip"
# server_name: node1 # optional: override TLS SNI (e.g. when dialing by IP)
# ui:
#   dim: 0.6         # TUI: fade behind an open overlay (0 = off, 1 = flat bg)
#   check_updates: false  # never ask the site for a newer release (default on)
```

Env equivalents: `SWARMSHELL_CA`, `SWARMSHELL_CERT`, `SWARMSHELL_KEY`,
`SWARMSHELL_PORT`, `SWARMSHELL_ADDR_MODE`, `SWARMSHELL_SERVER_NAME`,
`SWARMSHELL_UI_DIM`; `SWARMSHELL_NO_UPDATE_CHECK=1` switches the daily release
check off.

### Step 4.4 — List what you can exec into

```sh
swarmshell ps                 # all running tasks across the swarm
swarmshell ps <service>       # filter to one service
```

Wait until a deploy has actually converged — for CI (exit 0, or 1 with the reason):

```sh
swarmshell stack deploy shop.yml --yes && swarmshell wait --stack shop --timeout 3m
swarmshell wait api worker --healthy   # also require healthy containers
```

Stream logs — of one container, several, every replica of a service, or a
whole stack:

```sh
swarmshell logs web                 # all logs (every replica, prefixed, if web has several)
swarmshell logs web -f --tail 100   # follow, starting from the last 100 lines
swarmshell logs web -t --since 10m  # with timestamps, last 10 minutes
swarmshell logs -f api worker db    # several services at once, one prefixed stream
swarmshell logs -f --stack shop     # every service of a stack
```

### Volumes (swarm-wide)

Swarm volumes are node-local, so deleting one means visiting every node.
swarmshell aggregates them: it queries each node's agent and shows which nodes
hold each volume, and can delete on all nodes at once or on selected ones.

```sh
swarmshell volume ls                    # VOLUME  DRIVER  NODES (which nodes hold it)
swarmshell volume rm data --all         # remove on every node that has it
swarmshell volume rm data --node docker1 --node docker2   # only these nodes
```

### Interactive ui

Browse interactively — a seven-tab view: **Stacks/Services** (1), **Volumes**
(2), **Forwards** (3), **Networks** (4), **Secrets** (5), **Nodes** (6) and
**Configs** (7). Switch with **Tab** or **1**–**7**; the docker contexts are a
sidebar (**c**), and **?** lists every key of the tab you are on:

```sh
swarmshell ui                 # j/k move, Tab/1-7 switch tab, Enter, r refresh, ? keys, q quit
swarmshell ui <service>       # open with the tree filtered to one service
```

- **Stacks/Services** tab: a tree of stacks, services and their containers.
  Enter on a container opens a menu — **logs**, **bash** or **sh** in a modal
  pane (the shells run in an embedded terminal; **Ctrl-]** detaches).
- **Volumes** tab: Enter on a volume lists the nodes that hold it; **space**
  selects (**a** selects all), **X** deletes the selected (or highlighted) ones
  on every node that holds them — with a confirmation step.
- The other tabs follow the same pattern; the full key reference is the
  [TUI page of the site](https://swarmshell.dev/docs/tui).

### Step 4.5 — Exec

```sh
# interactive shell into the (single) task of a service
swarmshell exec web

# a specific replica
swarmshell exec web.3

# by task id or container id (container id needs a node hint)
swarmshell exec <task-id>
swarmshell exec <container-id> --node node2

# one-off command (non-interactive: stdout/stderr/exit code are preserved)
swarmshell exec web -- ls -la /app
swarmshell exec api -- sh -c 'echo $HOSTNAME'
```

If TLS material is on the config file/env, the full command is just
`swarmshell exec web`. With explicit flags:

```sh
swarmshell exec \
  --ca ca.crt --cert operator.crt --key operator.key \
  --addr-mode hostname \
  web -- echo hello
```

A multi-replica service with no slot specified prompts you to pick one (or, when
non-interactive, lists the candidates and exits).

---

## 5. Configuration reference

### Agent flags

The complete table — flag, environment variable, default and meaning for all of
them — is in [`agent/README.md`](../agent/README.md#configuration), next to the
code that defines them. It is the one place that is kept current; this page used
to carry a second copy and it had drifted.

On the site: <https://swarmshell.dev/docs/agents#flags>.

### Client: global flags + `exec` flags

Global: `--ca`, `--cert`, `--key`, `--port` (9443), `--addr-mode hostname|ip`,
`--server-name`, `--config`, `--context` (Docker context for the manager API,
also `$DOCKER_CONTEXT`), `--agent-secret`(`-file`), `--insecure`, `--operator`.
All but `--config` and `--context` are connection flags: `swarmshell help
connection` lists them (a subcommand's `--help` only points there).

`exec`: `-i/--stdin` (default on), `-t/--tty` (auto: on iff stdin is a terminal
and no command), `-u/--user`, `-w/--workdir`, `-e/--env KEY=VALUE` (repeatable),
`--node` (hint for container-id targets), `--connect-timeout` (10s).

---

## 6. Troubleshooting

| Symptom | Cause / fix |
|---------|-------------|
| `tls: unknown certificate authority` | Client cert not signed by the agent's CA, **or** `--ca` doesn't match the agent's server CA. Use certs from the same CA. |
| `x509: certificate is valid for X, not Y` | Server cert SAN doesn't match the dialed host. Add the node hostname/IP to the server cert SAN, or set `--server-name` / `--addr-mode`. |
| `cannot reach agent on node:9443` | Port not reachable from the operator (firewall), or the agent task isn't running on that node. Check `docker service ps swarmexec_agent`. |
| `connect to Docker manager API` fails | No reachable manager: pick a context with `--context`/`$DOCKER_CONTEXT`, or check `docker ps` works for that context (ssh keys, host). See step 4.2. |
| agent task stuck `Pending`/`Rejected` (image) | Node can't pull the image. Push to a registry all nodes can reach (step 3.2) and deploy with `--with-registry-auth` (step 3.4). |
| `first message must be StartExec` / `PERMISSION_DENIED` | Protocol/authorization errors surfaced by the agent — check `docker service logs swarmexec_agent`. |

---

## 7. Security & production notes

- **Authentication is mTLS or a shared secret.** With a CA-signed client cert
  (this guide) anyone holding such a cert can use the agent; protect operator
  keys and scope the CA. A self-signed agent (`swarmshell init` default) instead
  authenticates a connection-bound proof of the shared secret, optionally
  combined with a client CA. Whoever authenticates can use the whole agent
  API: exec and logs, but also port-forward, volume create/remove, image and
  disk prune, and killing task containers (17 RPCs in all). The default
  authorizer (`agent/internal/auth`, `AllowAll`) permits every authenticated
  client — use `-policy-file`, or implement the `Authorizer` interface, for
  per-action/per-service allowlists, `root` denial, or command allowlists
  without touching the exec bridge.
- **The Docker socket is never exposed to the network** — the agent only offers
  its own gRPC API, which is broad (see above), not a raw socket. The agent
  mounts the socket read-write (exec needs write) and runs as root, which is
  inherent to socket access.
- **Defense in depth:** restrict `9443` at the host firewall to operator
  networks even though mTLS (or the shared secret) is the primary control.
- **Audit:** every session start/end and authorization decision is logged as one
  structured JSON line (no stdin/stdout payloads). Ship `audit-dest` somewhere
  durable.
- **Certs are external.** Rotate by issuing new certs and redeploying with
  versioned secrets (`update_config: stop-first` — the host-mode port allows one task per node — so each node's agent is briefly down while it rolls). See the
  rotation section in [`agent/README.md`](../agent/README.md).

---

## 8. Tear down

If you provisioned with `swarmshell init`, the inverse removes the global agent
service and its shared secret (with a confirmation):

```sh
swarmshell down                 # remove the agent service + secret
swarmshell down --keep-secret   # keep the secret (e.g. to re-init with it)
swarmshell down -y              # no confirmation prompt
```

For a manually-deployed stack:

```sh
docker stack rm swarmshell
docker secret rm swarmexec_ca swarmexec_cert swarmexec_key
# if you created a throwaway registry:
docker service rm registry
```

---
