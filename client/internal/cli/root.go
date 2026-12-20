// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

// Package cli implements the swarmshell command surface (exec, logs,
// port-forward, ps, volume, secret, node, stack, doctor, init, ui, …) on top of
// cobra and the terminal UI, wires flags/env/config into a resolved
// configuration, and maps outcomes to process exit codes.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"swarmshell/client/internal/agentcall"
	"swarmshell/client/internal/clientlog"
	"swarmshell/client/internal/config"
	"swarmshell/client/internal/dockerctx"
	"swarmshell/client/internal/endpoint"
	"swarmshell/client/internal/resolve"
)

// Version info, injected from main via -ldflags.
type Version struct {
	Binary string
	Proto  string
}

// globalFlags hold settings shared by all subcommands.
type globalFlags struct {
	warned          map[string]bool // config warnings already printed (reportConfigWarnings)
	configPath      string
	ca              string
	cert            string
	key             string
	port            int
	addrMode        string
	serverName      string
	agentSecret     string
	agentSecretFile string
	insecure        bool
	operator        string
	dockerContext   string
	logLevel        string  // debug|info|warn|error|off
	logFile         string  // log file path; "" = default next to config
	version         Version // build info, for `doctor` skew checks
}

// licenseName is shown by --info. See the LICENSE file for the full text.
const licenseName = "Apache-2.0 — © 2026 Cloud Surfers GmbH"

// contactEmail is the maintainer contact shown by --info.
const contactEmail = "eugen.krotov@cloud-surfers.de"

// infoText renders the --info block.
func infoText(v Version) string {
	return fmt.Sprintf("swarmshell %s\n  protocol: %s\n  license:  %s\n  contact:  %s\n",
		v.Binary, v.Proto, licenseName, contactEmail)
}

// cmdContext returns the command's context, falling back to context.Background()
// when cobra did not attach one. In normal execution cmd.Context() is non-nil;
// the fallback keeps every runX free of the copy-pasted nil guard.
func cmdContext(cmd *cobra.Command) context.Context {
	if ctx := cmd.Context(); ctx != nil {
		return ctx
	}
	return context.Background()
}

// Execute builds and runs the root command, returning a process exit code.
func Execute(v Version) int {
	// ssh runs us as its SSH_ASKPASS (see askpass.go): answer and leave.
	if len(os.Args) > 1 && os.Args[1] == endpoint.HelperArg {
		return endpoint.RunHelper(os.Args[2:], os.Stdout)
	}
	defer endpoint.Stop()

	g := &globalFlags{version: v}
	root := newRootCmd(g, v)

	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)
	return runWithSignals(root, g, sigs, os.Stderr)
}

// stopGrace is how long a command gets, after the first stop signal, to notice
// its cancelled context, run its cleanups and return. Past it the process
// ends anyway: a command stuck in a blocking read must not make Ctrl-C a
// no-op now that the default "die at once" is gone.
var stopGrace = 5 * time.Second

// hardExit ends the process without waiting for the command. A variable so a
// test can watch it instead of dying.
var hardExit = os.Exit

// runWithSignals runs root with a context that the first stop signal on sigs
// cancels (CLI-02). The command sees ctx.Done(), returns, its deferred
// cleanups run (the askpass socket, agent connections, a port-forward's
// sidecar, log filter flushes) and the process exits with 128+signal. A second
// signal, or the command not returning within stopGrace, ends the process at
// once, after the askpass cleanup.
func runWithSignals(root *cobra.Command, g *globalFlags, sigs <-chan os.Signal, w io.Writer) int {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	finished := make(chan struct{})
	var got atomic.Value // os.Signal, set before ctx is cancelled
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		select {
		case <-finished:
			return
		case s := <-sigs:
			got.Store(s)
			cancel()
			timer := time.NewTimer(stopGrace)
			defer timer.Stop()
			select {
			case <-finished:
				return
			case <-sigs:
			case <-timer.C:
			}
			endpoint.Stop()
			hardExit(exitCodeForSignal(s))
		}
	}()

	err := root.ExecuteContext(ctx)
	code := reportError(w, err, g)
	close(finished)
	<-watcherDone
	if s, ok := got.Load().(os.Signal); ok {
		return exitCodeForSignal(s)
	}
	return code
}

// reportError prints a command's failure to w and returns the exit code.
func reportError(w io.Writer, err error, g *globalFlags) int {
	if err == nil {
		return 0
	}
	var ce *cliError
	if errors.As(err, &ce) {
		if !ce.silent && ce.err != nil {
			fmt.Fprintln(w, "swarmshell: "+ce.err.Error()+sshAuthHintFor(ce.err, g))
		}
		return ce.code
	}
	// cobra usage / flag-parse errors.
	fmt.Fprintln(w, "swarmshell: "+err.Error())
	// A wrong argument count also says what the command expects.
	var ae *argError
	if errors.As(err, &ae) {
		fmt.Fprintln(w, "usage: "+ae.usage)
	}
	return exitUsage
}

// sshAuthHintFor names the way past an ssh sign-in failure on the endpoint
// this run used. Resolved only on that failure: it reads the Docker context.
func sshAuthHintFor(err error, g *globalFlags) string {
	if !endpoint.IsAuthError(err) {
		return ""
	}
	ep := endpoint.Resolve(g.dockerContext)
	return endpoint.AuthHint(err, ep.Host, ep.ProxyJump)
}

// newRootCmd assembles the whole command tree.
//
// Split out of Execute so the tree can be built without running it: a test can
// then walk every command and check the things that are declared twice and have
// to agree — the Use line's placeholders against the Args validator, which is
// where `logs api worker` came from.
func newRootCmd(g *globalFlags, v Version) *cobra.Command {
	var showInfo bool
	root := &cobra.Command{
		Use:           "swarmshell",
		Short:         "exec, logs, port-forward and a terminal UI for Docker Swarm — without SSH to the nodes",
		SilenceErrors: true,
		SilenceUsage:  true,
		Version:       fmt.Sprintf("%s (proto %s)", v.Binary, v.Proto),
		PersistentPreRunE: func(_ *cobra.Command, _ []string) error {
			return g.initLogging()
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			if showInfo {
				fmt.Fprint(cmd.OutOrStdout(), infoText(v))
				return nil
			}
			return cmd.Help()
		},
	}
	root.SetVersionTemplate("swarmshell {{.Version}}\n")
	root.Flags().BoolVar(&showInfo, "info", false, "show version, license, and contact info")

	pf := root.PersistentFlags()
	pf.StringVar(&g.configPath, "config", "", "config file path (default ~/.config/swarmshell/config.yaml)")
	pf.StringVar(&g.ca, "ca", "", "CA certificate to verify the agent (mTLS)")
	pf.StringVar(&g.cert, "cert", "", "client certificate (mTLS; CN is the operator identity)")
	pf.StringVar(&g.key, "key", "", "client private key (mTLS)")
	pf.IntVar(&g.port, "port", 0, fmt.Sprintf("agent port (default %d)", config.DefaultPort))
	pf.StringVar(&g.addrMode, "addr-mode", "", "node dial address: hostname|ip (default hostname)")
	pf.StringVar(&g.serverName, "server-name", "", "override TLS server name for agent verification")
	pf.StringVar(&g.agentSecret, "agent-secret", "", "shared secret for a self-signed agent (Portainer-style auth)")
	pf.StringVar(&g.agentSecretFile, "agent-secret-file", "", "file to read the shared secret from")
	pf.BoolVar(&g.insecure, "insecure", false, "skip agent server-certificate verification (self-signed agents)")
	pf.StringVar(&g.operator, "operator", "", "operator identity reported for audit (default: OS username)")
	pf.StringVar(&g.dockerContext, "context", "", "docker context for the manager API; supports ssh:// (also $DOCKER_CONTEXT)")
	pf.StringVar(&g.logLevel, "client-log-level", "info", "swarmshell's own log verbosity: debug|info|warn|error|off")
	pf.StringVar(&g.logFile, "client-log-file", "", "swarmshell's own log file (default swarmshell.log next to config; the TUI also has a live viewer)")
	addHiddenFlagAliases(pf, map[string]string{"log-level": "client-log-level", "log-file": "client-log-file"})
	markConnectionFlags(pf, "ca", "cert", "key", "port", "addr-mode", "server-name",
		"agent-secret", "agent-secret-file", "insecure", "operator")
	root.SetUsageFunc(groupedUsage)

	root.AddCommand(newInitCmd(g))
	root.AddCommand(newDownCmd(g))
	root.AddCommand(newDoctorCmd(g))
	root.AddCommand(newWaitCmd(g))
	root.AddCommand(newConfigCmd(g))
	root.AddCommand(newContextCmd(g))
	root.AddCommand(newExecCmd(g))
	root.AddCommand(newCpCmd(g))
	root.AddCommand(newPsCmd(g))
	root.AddCommand(newLogsCmd(g))
	root.AddCommand(newPortForwardCmd(g))
	root.AddCommand(newVolumeCmd(g))
	root.AddCommand(newNodeCmd(g))
	root.AddCommand(newHiddenPruneScheduleCmd(g))
	root.AddCommand(newStatsCmd(g))
	root.AddCommand(newStatusCmd(g))
	root.AddCommand(newSecurityCmd(g))
	root.AddCommand(newStackCmd(g))
	root.AddCommand(newSecretCmd(g))
	root.AddCommand(newUICmd(g))
	root.AddCommand(newMCPCmd(g))
	root.AddCommand(newConnectionHelpTopic(root))
	helpCmd := newHelpCommand(root)
	root.SetHelpCommand(helpCmd) // before AddCommand: cobra adds its own otherwise
	root.AddCommand(helpCmd)
	registerCompletions(root, g)
	usageOnArgErrors(root)
	runtimeErrors(root)
	return root
}

// addHiddenFlagAliases registers each old flag name as a hidden flag sharing
// the value of the flag it was renamed to, so scripts written for the old
// name keep working, silently: --log-level and --log-file became
// --client-log-level and --client-log-file (review C-02), because next to
// logs --min-level they read as a filter on the log OUTPUT. Sharing the Value
// (not a second variable) means the last one given wins when both are set.
// NoOptDefVal is shared too, so a renamed bool flag still needs no value.
func addHiddenFlagAliases(fs *pflag.FlagSet, aliases map[string]string) {
	for old, cur := range aliases {
		f := fs.Lookup(cur)
		alias := fs.VarPF(f.Value, old, "", f.Usage)
		alias.DefValue = f.DefValue
		alias.NoOptDefVal = f.NoOptDefVal
		alias.Hidden = true
		markRenamed(alias, "--"+cur)
	}
}

// parseLogLevel checks --client-log-level. clientlog quietly maps anything it
// does not know to info, so a typo (`--client-log-level debg`) used to give
// the wrong verbosity with no word about it.
func parseLogLevel(s string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug", "info", "warn", "warning", "error", "off":
		return s, nil
	}
	return "", fmt.Errorf("--client-log-level %q: want debug, info, warn, error or off", s)
}

// renamedAnnotation is clidocs.RenamedAnnotation (cli cannot import clidocs:
// its tests import cli); a test pins the two equal.
const renamedAnnotation = "swarmshell/renamed-to"

// markRenamed records on a hidden flag what replaced it, for the "Renamed
// names" table of the CLI reference (renamedAnnotation).
func markRenamed(f *pflag.Flag, now string) {
	if f.Annotations == nil {
		f.Annotations = map[string][]string{}
	}
	f.Annotations[renamedAnnotation] = []string{now}
}

// initLogging sets up the shared logger for every subcommand: an in-memory ring
// (fed to the TUI viewer) and, unless disabled, a log file. "--client-log-level off"
// leaves the no-op logger in place. A log-file open failure is non-fatal — it
// falls back to ring-only so a command never fails just because it could not
// write a log.
func (g *globalFlags) initLogging() error {
	if g.logLevel == "off" {
		return nil
	}
	if _, err := parseLogLevel(g.logLevel); err != nil {
		return &cliError{code: exitUsage, err: err}
	}
	path := g.logFile
	if path == "" {
		cfgPath := g.configPath
		if cfgPath == "" {
			cfgPath = config.DefaultFilePath()
		}
		path = clientlog.DefaultLogPath(cfgPath)
	}
	if _, err := clientlog.Init(g.logLevel, path); err != nil {
		if _, rerr := clientlog.Init(g.logLevel, ""); rerr != nil {
			return nil // ring-only init cannot fail; belt and braces
		}
		clientlog.L().Warn("log file unavailable, logging to memory only", "path", path, "err", err.Error())
	}
	return nil
}

// resolveConfig merges defaults + file + the endpoint's context block + env,
// then overlays explicitly-set global flags.
// ep is the endpoint this run is pointed at, and it is a PARAMETER rather than
// something looked up here on purpose. Looking it up here is exactly what the
// bug was: this function used g.dockerContext (the --context flag, never
// updated) while the ui pointed its Docker client somewhere else, so after a
// cluster switch the agent traffic still tunnelled through the previous
// cluster's bastion. Taking the endpoint means the caller has already decided
// where it is going, and the manager client and the agent tunnel come out of
// that one decision.
func (g *globalFlags) resolveConfig(cmd *cobra.Command, ep endpoint.Docker) (config.Config, error) {
	cfg, err := config.Load(g.configPath)
	if err != nil {
		return cfg, err
	}
	g.reportConfigWarnings(cmd, cfg.Warnings)
	// The context's own credentials, over the global ones and under the
	// environment (config.ForContext); flags then win over everything.
	cfg = cfg.ForContext(dockerctx.ResolveName(ep.Context))
	pf := cmd.Flags()
	flag := func(name, key string, apply func()) {
		if pf.Changed(name) {
			apply()
			cfg.SetSource(key, "flag --"+name)
		}
	}
	flag("ca", config.KeyCA, func() { cfg.CA = g.ca })
	flag("cert", config.KeyCert, func() { cfg.Cert = g.cert })
	flag("key", config.KeyKey, func() { cfg.Key = g.key })
	flag("port", config.KeyPort, func() { cfg.Port = g.port })
	flag("addr-mode", config.KeyAddrMode, func() { cfg.AddrMode = g.addrMode })
	flag("server-name", config.KeyServerName, func() { cfg.ServerName = g.serverName })
	// The secret is one setting spelled two ways and AgentSecretValue prefers
	// the file, so a flag has to clear the other spelling or an
	// agent_secret_file from the config would beat --agent-secret.
	flag("agent-secret", config.KeyAgentSecret, func() { cfg.AgentSecret, cfg.AgentSecretFile = g.agentSecret, "" })
	flag("agent-secret-file", config.KeyAgentSecret, func() { cfg.AgentSecret, cfg.AgentSecretFile = "", g.agentSecretFile })
	flag("insecure", config.KeyInsecure, func() { cfg.Insecure = g.insecure })
	if pf.Changed("operator") {
		cfg.Operator = g.operator
	}

	// With an ssh:// Docker context, tunnel agent traffic over the same ssh host
	// (the nodes are usually only reachable through the bastion).
	dialer, err := ep.AgentDialer()
	if err != nil {
		return cfg, err
	}
	cfg.ProxyDialer = dialer

	return cfg, nil
}

// reportConfigWarnings prints what Load tolerated, once per process (a TUI
// session resolves the config on every cluster switch). In the TUI the screen
// is owned by tview, so there it goes to the client log only.
func (g *globalFlags) reportConfigWarnings(cmd *cobra.Command, warnings []string) {
	for _, w := range warnings {
		if g.warned[w] {
			continue
		}
		if g.warned == nil {
			g.warned = map[string]bool{}
		}
		g.warned[w] = true
		clientlog.L().Warn(w)
		if cmd.Name() != "ui" {
			fmt.Fprintln(cmd.ErrOrStderr(), "warning: "+w)
		}
	}
}

func addrModeOf(cfg config.Config) resolve.AddrMode { return agentcall.AddrMode(cfg) }

// group makes c a command group: it has subcommands and nothing of its own to
// run. NoArgs is what turns a mistyped subcommand into `unknown command
// "chekc" for "swarmshell stack"` and exit 2. Without it cobra treats the word
// as a stray argument and prints help with exit 0, which a pipeline
// (`swarmshell stack chekc f.yml && deploy`) reads as success. Bare
// `swarmshell stack` still shows the help.
func group(c *cobra.Command) *cobra.Command {
	c.Args = cobra.NoArgs
	c.RunE = func(cmd *cobra.Command, _ []string) error { return cmd.Help() }
	return c
}
