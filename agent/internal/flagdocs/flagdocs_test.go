// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package flagdocs

import (
	"os"
	"strings"
	"testing"
)

// The committed tables are what the flags render, so a changed usage string or
// default cannot merge without its documentation even where make is not run.
func TestCommittedTablesAreCurrent(t *testing.T) {
	for path, table := range map[string]string{
		"../../README.md":                Markdown(),
		"../../../site/docs/agents.html": HTML(),
	} {
		doc, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		want, err := Apply(string(doc), table)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if want != string(doc) {
			t.Errorf("%s: the flag table is out of date: run `make agent-docs`", path)
		}
	}
}

// The generating machine's environment must not end up in the documentation.
func TestDefaultsIgnoreTheEnvironment(t *testing.T) {
	clean := Markdown()
	t.Setenv("SWARMSHELL_PORT", "1234")
	t.Setenv("SWARMSHELL_LOG_LEVEL", "debug")
	t.Setenv("SWARMSHELL_IDLE_TIMEOUT", "1s")
	t.Setenv("SWARMSHELL_SELF_SIGNED", "true")
	if got := Markdown(); got != clean {
		t.Errorf("table changed with the environment:\n%s", got)
	}
}

func TestRows(t *testing.T) {
	got := Markdown()
	for _, want := range []string{
		"| `-port` | `SWARMSHELL_PORT` | `9443` | gRPC listen port; `-listen` overrides it when set |\n",
		"| `-idle-timeout` | `SWARMSHELL_IDLE_TIMEOUT` | `30m` |",
		"| `-max-session` | `SWARMSHELL_MAX_SESSION` | `12h` |",
		"| `-max-streams` | `SWARMSHELL_MAX_STREAMS` | `256` |",
		"| `-max-forward-sidecars` | `SWARMSHELL_MAX_FORWARD_SIDECARS` | `64` |",
		"| `-listen` | `SWARMSHELL_LISTEN` | — | gRPC listen address, e.g. `:9443`;",
		"| `-healthcheck` | — | — |",
		"| `-version` | — | — |",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing row %q in:\n%s", want, got)
		}
	}
	// "port-forward" is a word, not a reference to a flag called -forward.
	if strings.Contains(got, "port`-forward`") {
		t.Error("a hyphenated word was marked up as a flag")
	}
}

func TestApplyNeedsMarkers(t *testing.T) {
	for _, doc := range []string{"", end + "\n" + begin + "\n", begin + " " + end} {
		if _, err := Apply(doc, "x\n"); err == nil {
			t.Errorf("Apply(%q) accepted a document without usable markers", doc)
		}
	}
}
