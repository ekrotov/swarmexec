// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	cliconfig "github.com/docker/cli/cli/config"
	"github.com/spf13/cobra"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"google.golang.org/grpc/metadata"

	"swarmshell/client/internal/swarmfake"
	"swarmshell/internal/authmeta"
	pb "swarmshell/internal/pb"
)

// These run CLI commands end to end — flags in, printed text out — against a
// swarmfake manager and one fake agent, the way runInitOn does for init.

// agentNodeHost is the hostname the fake cluster's agent node reports: with
// addr_mode hostname, that is where the agent is dialled.
const agentNodeHost = "127.0.0.1"

// cliCluster points the Docker environment at f and writes a client config
// whose agent port is agent's (nil: a port nobody listens on). Nodes that
// should reach the agent are named agentNodeHost; any other loopback name
// (127.0.0.2) refuses.
func cliCluster(t *testing.T, f *swarmfake.Swarm, agent pb.AgentServer) *globalFlags {
	t.Helper()
	useSwarm(t, f)

	lis, err := net.Listen("tcp", agentNodeHost+":0")
	if err != nil {
		t.Fatal(err)
	}
	port := lis.Addr().(*net.TCPAddr).Port
	if agent != nil {
		pair := swarmfake.SelfSignedPair(t)
		gs := grpc.NewServer(
			grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{pair}})),
			grpc.UnaryInterceptor(proveAgent(pair)),
			grpc.StreamInterceptor(proveAgentStream(pair)),
		)
		pb.RegisterAgentServer(gs, agent)
		go func() { _ = gs.Serve(lis) }()
		t.Cleanup(gs.Stop)
	} else {
		lis.Close()
	}
	return clientConfig(t, port)
}

// useSwarm points the Docker environment at f, with an empty Docker config.
func useSwarm(t *testing.T, f *swarmfake.Swarm) {
	t.Helper()
	api := swarmfake.Serve(t, f)
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(api.URL, "http://"))
	t.Setenv("DOCKER_CONTEXT", "")
	dir := t.TempDir()
	prev := cliconfig.Dir()
	cliconfig.SetDir(dir)
	t.Cleanup(func() { cliconfig.SetDir(prev) })
	t.Setenv("DOCKER_CONFIG", dir)
}

// clientConfig writes a client config for an agent on port (shared secret
// s3cret, certificate not verified) and returns the flags that use it.
func clientConfig(t *testing.T, port int) *globalFlags {
	t.Helper()
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	cfg := fmt.Sprintf("port: %d\naddr_mode: hostname\ninsecure: true\nagent_secret: s3cret\n", port)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return &globalFlags{configPath: cfgPath}
}

// runCmd executes cmd with args and returns what it printed. The commands
// write to os.Stdout/os.Stderr directly, so both are swapped for the run.
func runCmd(t *testing.T, cmd *cobra.Command, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	capture := func(f **os.File) func() string {
		r, w, perr := os.Pipe()
		if perr != nil {
			t.Fatal(perr)
		}
		orig := *f
		*f = w
		var buf bytes.Buffer
		done := make(chan struct{})
		go func() { _, _ = io.Copy(&buf, r); close(done) }()
		return func() string {
			*f = orig
			w.Close()
			<-done
			r.Close()
			return buf.String()
		}
	}
	stopOut, stopErr := capture(&os.Stdout), capture(&os.Stderr)
	cmd.SetArgs(args)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	err = cmd.Execute()
	return stopOut(), stopErr(), err
}

// proveAgent answers the client's challenge the way a current agent does
// (authmeta.ProveAgent, SEC-05). It is installed for every fake agent in this
// package rather than written into each of them: a cli test is about the
// command, and an agent that could not prove itself would make every one of
// them fail on the same unrelated point.
func proveAgent(pair tls.Certificate) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
		if md := agentProof(ctx, pair); md != nil && proves(info.Server) {
			_ = grpc.SetHeader(ctx, md)
		}
		return h(ctx, req)
	}
}

func proveAgentStream(pair tls.Certificate) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, h grpc.StreamHandler) error {
		if md := agentProof(ss.Context(), pair); md != nil && proves(srv) {
			_ = ss.SetHeader(md)
		}
		return h(srv, ss)
	}
}

// silentAgent is implemented by a fake that predates SEC-05 and therefore
// answers no challenge, so a test can exercise what the client does about one.
type silentAgent interface{ provesItself() bool }

// agentProof is the answer, or nil when the caller asked nothing. The secret
// is the one clientConfig writes.
func agentProof(ctx context.Context, pair tls.Certificate) metadata.MD {
	md, _ := metadata.FromIncomingContext(ctx)
	vs := md.Get(authmeta.NonceKey)
	if len(vs) == 0 {
		return nil
	}
	return metadata.Pairs(authmeta.AgentProofKey,
		authmeta.ProveAgent("s3cret", pair.Certificate[0], vs[0]))
}

func proves(srv any) bool {
	sa, ok := srv.(silentAgent)
	return !ok || sa.provesItself()
}
