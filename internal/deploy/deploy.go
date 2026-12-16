// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

// Package deploy is the vocabulary the client and the agent must agree on for
// `swarmshell init` to deploy an agent this agent binary can actually run.
//
// CONTRACT.md and the proto govern the bytes on the wire, and they govern them
// well. They did not govern how the agent comes to exist. The client writes the
// agent's command line, its secret mount path, its socket path and its label —
// and every one of those spellings existed twice, once where it is written and
// once where it is parsed, joined by nothing but habit. Renaming an agent flag
// passed `go build`, passed `go test`, passed review, and then broke
// `swarmshell init` against every cluster at deploy time. It was the only
// coupling in the system with no compile-time and no wire-time check.
//
// This package is that second contract, written down. Both halves import it:
// agent/internal/config registers the deployed flags from these names, and its
// round-trip test parses what AgentArgs produces. A rename is now a compile
// error on one side or a red test on the other, never a broken deployment.
//
// It holds ONLY what both sides touch. An agent flag the client never sets
// (-ca-cert, -max-streams …) stays where it is: moving it here would advertise
// a contract that does not exist. -metrics-addr moved in when init learned to
// set it.
package deploy

import (
	"fmt"
	"time"
)

// Identity and layout of a deployed agent.
const (
	// ServiceName is the swarm service `swarmshell init` creates.
	ServiceName = "swarmexec_agent"

	// SecretName is the Docker secret holding the shared secret, and SecretPath
	// is where the agent reads it inside the container. The two must agree: the
	// client mounts the secret under this name, and the agent is told to read
	// exactly this path.
	SecretName = "swarmexec_agent_secret"

	// PolicyPath is where `init --policy-file` mounts the rule file, as a
	// Docker config, and where the agent is told to read it.
	PolicyPath = "/run/configs/swarmexec_policy.yaml"
	SecretPath = "/run/secrets/" + SecretName

	// SocketPath is the Docker socket the client bind-mounts into the agent, and
	// SocketURL is the same path as the agent's -docker-host value.
	SocketPath = "/var/run/docker.sock"
	SocketURL  = "unix://" + SocketPath

	// HostSysfsPath and HostSysfsMount are the node's sysfs, bind-mounted
	// READ-ONLY so the agent can report the node's own link MTUs.
	//
	// It is a mount rather than something the agent reads directly because a
	// swarm service has its own network namespace — swarm has no
	// `network_mode: host` — so the agent's own interfaces are a veth pair
	// into a bridge and would report 1500 for a node whose link carries 1450.
	// 1500 is the number Docker already assumes, so reporting it again would
	// confirm the mistake rather than find it.
	//
	// Read-only, and only link metadata is read (name, mtu, operstate, type);
	// sysfs carries no addresses. An agent without the mount reports no links
	// and the client says the underlay is unknown.
	HostSysfsPath  = "/sys"
	HostSysfsMount = "/host/sys"

	// RoleLabel marks the objects swarmshell creates, so an operator (and
	// `swarmshell down`) can find them without guessing from an image name.
	// RoleAgent is on the agent service, RoleForward on a port-forward sidecar:
	// one key, two values, defined together so they cannot drift apart.
	RoleLabel   = "swarmexec.role"
	RoleAgent   = "agent"
	RoleForward = "port-forward"

	// DefaultPort is the agent's gRPC/TLS port (CONTRACT.md §2). The client
	// dials it, `init` publishes it, and the agent listens on it — three places
	// that used to hold three copies of 9443.
	DefaultPort = 9443
)

// The agent flags `swarmshell init` sets. These are the deployment contract: the
// agent registers them from these same constants, so a rename moves both sides
// at once. Flags the client never writes are deliberately absent.
const (
	FlagPort              = "port"
	FlagSelfSigned        = "self-signed"
	FlagAgentSecretFile   = "agent-secret-file"
	FlagDockerHost        = "docker-host"
	FlagDrainTimeout      = "drain-timeout"
	FlagLogFormat         = "log-format"
	FlagAuditDest         = "audit-dest"
	FlagAllowLegacySecret = "allow-legacy-secret"
	FlagMetricsAddr       = "metrics-addr"
	FlagPolicyFile        = "policy-file"
)

// DrainTimeout is the graceful-shutdown window a deployed agent gets. Written
// out explicitly rather than left to the agent's own default, so the deployed
// spec says what it does.
const DrainTimeout = 5 * time.Second

// AgentOptions are the parts of the deployed command line that vary.
type AgentOptions struct {
	Port int
	// AllowLegacySecret keeps the pre-channel-binding auth path open. The flag
	// is only emitted when turning it OFF: leaving it out otherwise keeps the
	// deployed command identical to what earlier versions produced, so re-running
	// init does not show a spurious spec change.
	AllowLegacySecret bool
	// MetricsPort, when non-zero, turns on the agent's Prometheus endpoint on
	// that port. Zero writes nothing, so a deployment without metrics keeps the
	// command line earlier versions produced.
	MetricsPort int
	// Policy, when set, points the agent at the rule file mounted at
	// PolicyPath. Unset writes nothing: the agent then allows every
	// authenticated request, as it always has.
	Policy bool
}

// AgentArgs is the agent's command line as `swarmshell init` deploys it.
//
// One construction, so the argv that is written and the flags that are parsed
// cannot be edited apart. Its exact output is pinned by a test here, and parsed
// by a test in agent/internal/config.
func AgentArgs(o AgentOptions) []string {
	args := []string{
		fmt.Sprintf("-%s=%d", FlagPort, o.Port),
		"-" + FlagSelfSigned,
		"-" + FlagAgentSecretFile + "=" + SecretPath,
		"-" + FlagDockerHost + "=" + SocketURL,
		"-" + FlagDrainTimeout + "=" + DrainTimeout.String(),
		"-" + FlagLogFormat + "=json",
		"-" + FlagAuditDest + "=stdout",
	}
	if !o.AllowLegacySecret {
		args = append(args, "-"+FlagAllowLegacySecret+"=false")
	}
	if o.MetricsPort > 0 {
		args = append(args, fmt.Sprintf("-%s=:%d", FlagMetricsAddr, o.MetricsPort))
	}
	if o.Policy {
		args = append(args, "-"+FlagPolicyFile+"="+PolicyPath)
	}
	return args
}

// The agent's container health check timings. The probe itself is the image's
// (agent/Dockerfile: HEALTHCHECK CMD ["/agent", "-healthcheck"]), which ships
// these same values, so an image-only update activates it. `swarmshell init`
// and the stack files write the timings only and leave the command to the
// image on purpose: a spec that named `-healthcheck` would put an agent
// rolled back to an image without the probe into a restart loop — the moment
// an operator can least afford one.
//
// Chosen so that a dead or wedged agent is replaced after a minute or two, and
// nothing short of that is: six consecutive failures, 10s apart plus up to 10s
// each. A probe takes milliseconds; 10s of timeout leaves a daemon under load
// room to answer its ping. The interval is also the time a rolling update waits
// per node, since Swarm holds a new task in "starting" until its first passing
// probe — which is why it is not longer. (A --start-interval would shorten
// that, but the release image is built with Kaniko, which drops the field.)
// The start period covers the self-signed startup, whose Docker info lookup
// for the certificate SANs is bounded at 5s.
const (
	HealthInterval    = 10 * time.Second
	HealthTimeout     = 10 * time.Second
	HealthStartPeriod = 30 * time.Second
	HealthRetries     = 6
)
