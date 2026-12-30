// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

// Package config parses agent configuration from flags with environment
// variable fallbacks (REQUIREMENTS §7).
package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"swarmshell/internal/deploy"

	"swarmshell/agent/internal/hostlink"
)

// DefaultPort is the agent's gRPC/TLS port (CONTRACT.md §2).
// DefaultPort is the agent's listen port. It lives in internal/deploy because
// the client dials it and `swarmshell init` publishes it; three copies of 9443
// is exactly the kind of drift that package exists to prevent.
const DefaultPort = deploy.DefaultPort

// Session lifetime defaults. Chosen to end ABANDONED sessions without
// interrupting working ones: half an hour of complete silence in both
// directions is not someone thinking, and a shell open for twelve hours is a
// shell someone forgot. Both are configurable, and 0 still means "no check".
const (
	DefaultIdleTimeout    = 30 * time.Minute
	DefaultMaxSessionTime = 12 * time.Hour
)

// Config holds all runtime configuration for the agent.
type Config struct {
	Port       int    // gRPC listen port (default 9443); used to derive ListenAddr
	ListenAddr string // gRPC listen address, e.g. ":9443" (overrides Port when set)

	CACert     string // path to CA cert used to verify client certs (optional in self-signed mode)
	ServerCert string // path to server certificate (unused in self-signed mode)
	ServerKey  string // path to server private key (unused in self-signed mode)

	// SelfSigned makes the agent generate its own server certificate at startup
	// (SANs taken from the Docker node info), so no server cert/key need to be
	// provisioned. Clients then skip server-cert verification and authenticate
	// with the shared AgentSecret instead (Portainer-style).
	SelfSigned bool
	// CertSANs are extra comma-separated SANs to add to the self-signed cert,
	// e.g. "DNS:swarmexec-agent,IP:10.0.0.5". The node hostname/IP and loopback
	// are always included.
	CertSANs string

	// AgentSecret is the shared secret clients must present (gRPC metadata). When
	// set, every RPC is authenticated against it. Empty disables the check.
	AgentSecret string
	// AgentSecretFile, if set, is read to obtain AgentSecret (e.g. a Docker
	// secret at /run/secrets/swarmexec_agent_secret).
	AgentSecretFile string

	// AllowLegacySecret accepts the RAW shared secret from clients that predate
	// connection-bound authentication. On by default so an agent upgrade does
	// not strand older clients; turn it off once they are rolled forward.
	AllowLegacySecret bool

	DockerHost string // docker daemon endpoint

	// ForwardImage overrides the image port-forward sidecars run from; empty
	// means the agent's own image, found by self-inspection.
	ForwardImage string

	// SysfsPath is where the host's sysfs is bind-mounted read-only, so the
	// agent can report the node's own link MTUs. The deployment mounts it;
	// without the mount the agent reports no links and the client treats the
	// underlay as unknown rather than guessing 1500 — which is the number
	// that causes the problem it is trying to detect.
	SysfsPath string

	DrainTimeout   time.Duration // graceful-shutdown drain window
	IdleTimeout    time.Duration // per-session idle timeout (0 = disabled)
	MaxSessionTime time.Duration // per-session max duration (0 = disabled)

	// MaxStreams caps concurrent Exec/Logs/PortForward streams on this node and
	// MaxForwardSidecars caps live port-forward sidecar containers. 0 = the
	// built-in default, negative = no limit.
	MaxStreams         int
	MaxForwardSidecars int

	LogLevel  string // debug|info|warn|error
	LogFormat string // json|text
	AuditDest string // audit log destination: "stdout", "stderr", or a file path

	MetricsAddr string // optional Prometheus listen address, e.g. ":9100" (empty = disabled)
	PolicyFile  string // optional rule file; empty = allow every authenticated request

	ShowVersion bool
}

// envReader reads typed environment variables. A variable that is set but
// cannot be parsed is not silently replaced by the default — for a security
// switch such as SWARMSHELL_ALLOW_LEGACY_SECRET, "flase" meant the unsafe default
// stayed on without a word. The error is recorded and Parse refuses to start,
// as it does for an invalid flag.
//
// The environment is read through lookup, so that FlagDocs can ask for the
// defaults of an empty one.
type envReader struct {
	lookup func(string) (string, bool)
	errs   []error
}

// str returns the environment variable value or the provided default.
func (r *envReader) str(key, def string) string {
	if v, ok := r.lookup(key); ok {
		return v
	}
	return def
}

func (r *envReader) bad(key, v, want string) {
	r.errs = append(r.errs, fmt.Errorf("invalid %s=%q: %s", key, v, want))
}

// duration parses a duration env var; unset means def, invalid is an error.
func (r *envReader) duration(key string, def time.Duration) time.Duration {
	v, ok := r.lookup(key)
	if !ok {
		return def
	}
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil {
		r.bad(key, v, "want a duration such as 30s or 5m")
		return def
	}
	return d
}

// int parses an integer env var; unset means def, invalid is an error.
func (r *envReader) int(key string, def int) int {
	v, ok := r.lookup(key)
	if !ok {
		return def
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		r.bad(key, v, "want an integer")
		return def
	}
	return n
}

// bool parses a boolean env var (1/true/yes/on, 0/false/no/off); unset means
// def, anything else is an error.
func (r *envReader) bool(key string, def bool) bool {
	v, ok := r.lookup(key)
	if !ok {
		return def
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	r.bad(key, v, "want one of 1/true/yes/on or 0/false/no/off")
	return def
}

// Parse builds a Config from the given args (excluding the program name).
// Flags take precedence over environment variables, which take precedence over
// built-in defaults. Output and errors are written to out for testability.
func Parse(args []string, out io.Writer) (*Config, error) {
	c := &Config{}
	ev := &envReader{lookup: os.LookupEnv}
	fs := newFlagSet(c, ev, out)

	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if len(ev.errs) > 0 && !c.ShowVersion {
		return nil, errors.Join(ev.errs...)
	}
	// -listen (or SWARMSHELL_LISTEN) takes precedence; otherwise derive the
	// address from -port so the port is a first-class, simple knob.
	if c.ListenAddr == "" {
		if c.Port < 1 || c.Port > 65535 {
			return nil, fmt.Errorf("invalid -port %d (must be 1-65535)", c.Port)
		}
		c.ListenAddr = fmt.Sprintf(":%d", c.Port)
	}
	return c, nil
}

// newFlagSet defines every flag of the agent, bound to c. The usage strings are
// also the documentation: FlagDocs hands them to gen-agent-docs, which writes
// the flag tables of agent/README.md and the site. End one with "(env NAME)"
// when the flag has an environment variable, quote a literal value to have it
// set as code there, and run `make agent-docs` after a change. Backquotes are
// not for that: package flag reads them as the name of the value.
func newFlagSet(c *Config, ev *envReader, out io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet("swarmexec-agent", flag.ContinueOnError)
	fs.SetOutput(out)

	// The flags named from deploy.Flag* are the ones `swarmshell init` writes:
	// they are a contract with the client, not just this binary's interface.
	// The literal ones below are the agent's own.
	fs.IntVar(&c.Port, deploy.FlagPort, ev.int("SWARMSHELL_PORT", DefaultPort), "gRPC listen port; -listen overrides it when set (env SWARMSHELL_PORT)")
	fs.StringVar(&c.ListenAddr, "listen", ev.str("SWARMSHELL_LISTEN", ""), "gRPC listen address, e.g. \":9443\"; overrides -port, from which it is derived when empty (env SWARMSHELL_LISTEN)")
	fs.StringVar(&c.CACert, "ca-cert", ev.str("SWARMSHELL_CA_CERT", ""), "CA certificate that verifies client certificates; with -server-cert and -server-key required unless -self-signed (env SWARMSHELL_CA_CERT)")
	fs.StringVar(&c.ServerCert, "server-cert", ev.str("SWARMSHELL_SERVER_CERT", ""), "server certificate (env SWARMSHELL_SERVER_CERT)")
	fs.StringVar(&c.ServerKey, "server-key", ev.str("SWARMSHELL_SERVER_KEY", ""), "server private key (env SWARMSHELL_SERVER_KEY)")
	fs.BoolVar(&c.SelfSigned, deploy.FlagSelfSigned, ev.bool("SWARMSHELL_SELF_SIGNED", false), "generate the server certificate at startup (no server cert/key needed); then needs -ca-cert or a shared secret. This is what \"swarmshell init\" deploys (env SWARMSHELL_SELF_SIGNED)")
	fs.StringVar(&c.CertSANs, "cert-sans", ev.str("SWARMSHELL_CERT_SANS", ""), "extra SANs for the self-signed certificate, e.g. \"DNS:swarmshell-agent,IP:10.0.0.5\" (env SWARMSHELL_CERT_SANS)")
	fs.StringVar(&c.AgentSecret, "agent-secret", ev.str("SWARMSHELL_AGENT_SECRET", ""), "shared secret clients must present; empty disables the check. Prefer the file form, so it is not in the service spec (env SWARMSHELL_AGENT_SECRET)")
	fs.StringVar(&c.AgentSecretFile, deploy.FlagAgentSecretFile, ev.str("SWARMSHELL_AGENT_SECRET_FILE", ""), "file to read the shared secret from, e.g. a Docker secret at \"/run/secrets/…\" (env SWARMSHELL_AGENT_SECRET_FILE)")
	fs.BoolVar(&c.AllowLegacySecret, deploy.FlagAllowLegacySecret, ev.bool("SWARMSHELL_ALLOW_LEGACY_SECRET", true), "also accept the raw shared secret from clients predating connection-bound auth; each agent logs a warning once when it does. Turn it off once every client is rolled forward (env SWARMSHELL_ALLOW_LEGACY_SECRET)")
	fs.StringVar(&c.DockerHost, deploy.FlagDockerHost, ev.str("SWARMSHELL_DOCKER_HOST", deploy.SocketURL), "the Docker daemon endpoint the agent proxies into (env SWARMSHELL_DOCKER_HOST)")
	fs.DurationVar(&c.DrainTimeout, deploy.FlagDrainTimeout, ev.duration("SWARMSHELL_DRAIN_TIMEOUT", 5*time.Second), "graceful-shutdown drain window (env SWARMSHELL_DRAIN_TIMEOUT)")
	// Non-zero by default. These used to be 0/disabled, which meant an exec
	// session that nobody ever closed lived as long as the agent — a forgotten
	// shell on a production node, holding a docker attach, indefinitely. The
	// values are deliberately generous: they end abandoned sessions, they do not
	// ration working ones. Set them to 0 to turn the checks off again.
	fs.DurationVar(&c.IdleTimeout, "idle-timeout", ev.duration("SWARMSHELL_IDLE_TIMEOUT", DefaultIdleTimeout), "per-session idle timeout; \"0\" disables it (env SWARMSHELL_IDLE_TIMEOUT)")
	fs.DurationVar(&c.MaxSessionTime, "max-session", ev.duration("SWARMSHELL_MAX_SESSION", DefaultMaxSessionTime), "per-session maximum duration; \"0\" disables it (env SWARMSHELL_MAX_SESSION)")
	fs.IntVar(&c.MaxStreams, "max-streams", ev.int("SWARMSHELL_MAX_STREAMS", 0), "concurrent streams (exec, logs, port-forward, event watches); \"0\" means the built-in default, negative means unlimited (env SWARMSHELL_MAX_STREAMS)")
	fs.IntVar(&c.MaxForwardSidecars, "max-forward-sidecars", ev.int("SWARMSHELL_MAX_FORWARD_SIDECARS", 0), "live port-forward sidecar containers, one per forward, not per connection; \"0\" means the built-in default, negative means unlimited (env SWARMSHELL_MAX_FORWARD_SIDECARS)")
	fs.StringVar(&c.ForwardImage, "forward-image", ev.str("SWARMSHELL_FORWARD_IMAGE", ""), "image for port-forward sidecars; empty means the agent's own image (env SWARMSHELL_FORWARD_IMAGE)")
	fs.StringVar(&c.SysfsPath, "sysfs-path", ev.str("SWARMSHELL_SYSFS_PATH", hostlink.DefaultSysfs), "where the host's sysfs is mounted read-only, for the node's link MTUs; empty disables it (env SWARMSHELL_SYSFS_PATH)")
	fs.StringVar(&c.LogLevel, "log-level", ev.str("SWARMSHELL_LOG_LEVEL", "info"), "log level: \"debug\" / \"info\" / \"warn\" / \"error\" (env SWARMSHELL_LOG_LEVEL)")
	fs.StringVar(&c.LogFormat, deploy.FlagLogFormat, ev.str("SWARMSHELL_LOG_FORMAT", "json"), "log format: \"json\" or \"text\" (env SWARMSHELL_LOG_FORMAT)")
	fs.StringVar(&c.AuditDest, deploy.FlagAuditDest, ev.str("SWARMSHELL_AUDIT_DEST", "stdout"), "audit log destination: \"stdout\", \"stderr\" or a file path (env SWARMSHELL_AUDIT_DEST)")
	fs.StringVar(&c.PolicyFile, deploy.FlagPolicyFile, ev.str("SWARMSHELL_POLICY_FILE", ""), "authorization rule file (YAML); empty means every authenticated request is allowed (env SWARMSHELL_POLICY_FILE)")
	fs.StringVar(&c.MetricsAddr, deploy.FlagMetricsAddr, ev.str("SWARMSHELL_METRICS_ADDR", ""), "Prometheus listen address, e.g. \":9100\"; empty disables it (env SWARMSHELL_METRICS_ADDR)")
	fs.BoolVar(&c.ShowVersion, "version", false, "print the build and protocol version and exit")
	return fs
}

// Validate checks that required fields are present and consistent. It is not
// called when only --version was requested.
func (c *Config) Validate() error {
	if c.SelfSigned {
		// The server cert/key are generated at startup; ca-cert is optional
		// (when set, client certificates are still verified for identity).
		// Without a CA, the shared secret is the only authentication, so warn
		// callers by requiring it.
		secret, err := c.AgentSecretValue()
		if err != nil {
			return err
		}
		if c.CACert == "" && secret == "" {
			return fmt.Errorf("self-signed mode needs either -ca-cert (verify client certs) or -agent-secret/-agent-secret-file (shared-secret auth); otherwise anyone reachable could exec")
		}
		return nil
	}

	var missing []string
	if c.CACert == "" {
		missing = append(missing, "ca-cert")
	}
	if c.ServerCert == "" {
		missing = append(missing, "server-cert")
	}
	if c.ServerKey == "" {
		missing = append(missing, "server-key")
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required TLS configuration: %v (or use -self-signed)", missing)
	}
	return nil
}

// MinSecretLength is the length under which a shared secret is called weak at
// startup. It is a warning threshold, not a refusal: see WeakSecret.
const MinSecretLength = 16

// WeakSecret reports whether a configured shared secret is shorter than
// MinSecretLength. The agent warns and carries on rather than refusing to
// start: a refusal would take an existing deployment's agents down on upgrade
// for a secret that has worked until now, while the guessing it makes possible
// is already counted and logged (failed-auth metric and log). `swarmshell init`
// generates 32 random bytes, so only a hand-set secret can trip this.
func WeakSecret(secret string) bool {
	return secret != "" && len(secret) < MinSecretLength
}

// AgentSecretValue resolves the shared secret: the contents of AgentSecretFile
// if set (trimmed), otherwise AgentSecret. Returns "" when no secret is configured.
func (c *Config) AgentSecretValue() (string, error) {
	if c.AgentSecretFile != "" {
		b, err := os.ReadFile(c.AgentSecretFile)
		if err != nil {
			return "", fmt.Errorf("read agent secret file %q: %w", c.AgentSecretFile, err)
		}
		return strings.TrimSpace(string(b)), nil
	}
	return c.AgentSecret, nil
}
