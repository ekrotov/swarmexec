// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The bridge from the old name is only worth having if it actually carries the
// one setting people cannot re-derive — the agent secret. These tests pin that
// it does, and that it says so, because a silent fallback would be a second
// supported spelling rather than a migration.

func TestEnvReaderPrefersCurrentName(t *testing.T) {
	t.Setenv("SWARMSHELL_CA", "/new/ca.pem")
	t.Setenv("SWARMEXEC_CA", "/old/ca.pem")

	var r envReader
	if got := r.get("SWARMSHELL_CA"); got != "/new/ca.pem" {
		t.Fatalf("got %q, want the current name to win", got)
	}
	if w := r.warning(); w != "" {
		t.Fatalf("got warning %q, want none when nothing fell back", w)
	}
}

func TestEnvReaderFallsBackAndSaysSo(t *testing.T) {
	os.Unsetenv("SWARMSHELL_AGENT_SECRET")
	t.Setenv("SWARMEXEC_AGENT_SECRET", "s3cret")

	var r envReader
	if got := r.get("SWARMSHELL_AGENT_SECRET"); got != "s3cret" {
		t.Fatalf("got %q, want the pre-v2.0.0 name to be read", got)
	}
	w := r.warning()
	for _, want := range []string{"SWARMEXEC_AGENT_SECRET", "SWARMSHELL_AGENT_SECRET"} {
		if !strings.Contains(w, want) {
			t.Errorf("warning %q does not name %s", w, want)
		}
	}
	if strings.Contains(w, "s3cret") {
		t.Errorf("warning %q repeats the secret's value", w)
	}
}

func TestOverlayEnvWarnsThroughConfig(t *testing.T) {
	os.Unsetenv("SWARMSHELL_OPERATOR")
	t.Setenv("SWARMEXEC_OPERATOR", "eugen")

	cfg := Default()
	if err := overlayEnv(&cfg); err != nil {
		t.Fatalf("overlayEnv: %v", err)
	}
	if cfg.Operator != "eugen" {
		t.Fatalf("operator = %q, want the value from the old variable", cfg.Operator)
	}
	if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], "SWARMEXEC_OPERATOR") {
		t.Fatalf("warnings = %q, want one naming SWARMEXEC_OPERATOR", cfg.Warnings)
	}
}

func TestDefaultFilePathPrefersCurrentDirectory(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", base)
	os.Unsetenv("SWARMSHELL_CONFIG")
	os.Unsetenv("SWARMEXEC_CONFIG")

	for _, dir := range []string{dirName, legacyDirName} {
		if err := os.MkdirAll(filepath.Join(base, dir), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(base, dir, "config.yaml"), []byte("port: 9443\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want := filepath.Join(base, dirName, "config.yaml")
	if got := DefaultFilePath(); got != want {
		t.Fatalf("got %q, want %q — the current directory wins when both exist", got, want)
	}
}

func TestDefaultFilePathFindsTheOldDirectory(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", base)
	os.Unsetenv("SWARMSHELL_CONFIG")
	os.Unsetenv("SWARMEXEC_CONFIG")

	if err := os.MkdirAll(filepath.Join(base, legacyDirName), 0o700); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(base, legacyDirName, "config.yaml")
	if err := os.WriteFile(legacy, []byte("agent_secret: s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := DefaultFilePath(); got != legacy {
		t.Fatalf("got %q, want the pre-v2.0.0 file %q", got, legacy)
	}

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.AgentSecret != "s3cret" {
		t.Fatalf("agent secret = %q, want the one the old directory holds", cfg.AgentSecret)
	}
	if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], legacyDirName) {
		t.Fatalf("warnings = %q, want one naming the old directory", cfg.Warnings)
	}
}

func TestDefaultFilePathWithNeitherDirectory(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", base)
	os.Unsetenv("SWARMSHELL_CONFIG")
	os.Unsetenv("SWARMEXEC_CONFIG")

	want := filepath.Join(base, dirName, "config.yaml")
	if got := DefaultFilePath(); got != want {
		t.Fatalf("got %q, want the current path %q when nothing exists yet", got, want)
	}
	if w := legacyConfigWarning(want); w != "" {
		t.Fatalf("got warning %q for the current path, want none", w)
	}
}

// The warning is read by a person, so it agrees with itself: one variable is
// "that name ... Rename it", several are "those names ... Rename them".
func TestEnvReaderWarningAgreesInNumber(t *testing.T) {
	for _, tc := range []struct {
		name  string
		vars  []string
		wants []string
	}{
		{"one", []string{"SWARMEXEC_CA"}, []string{"that name belongs", "Rename it to"}},
		{"two", []string{"SWARMEXEC_CA", "SWARMEXEC_KEY"}, []string{"those names belong", "Rename them to"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := envReader{legacy: tc.vars}
			w := r.warning()
			for _, want := range tc.wants {
				if !strings.Contains(w, want) {
					t.Errorf("warning %q lacks %q", w, want)
				}
			}
		})
	}
}
