// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"fmt"
	"os"
	"strings"
)

// The client was called swarmexec until v2.0.0, and its configuration carried
// that name twice: in the directory under $XDG_CONFIG_HOME and in the prefix of
// every environment variable. A rename that simply stopped reading those would
// have started the new binary against an empty configuration — with the agent
// secret among the things it no longer found, and no error to say why, because
// a missing config file is not an error.
//
// So both old spellings are still read, and both say so once. That makes this a
// bridge with an end, not a second supported spelling: the warning names what to
// rename, and a later release can drop this file.

const (
	// dirName is the configuration directory under $XDG_CONFIG_HOME.
	dirName = "swarmshell"
	// legacyDirName is what that directory was called before v2.0.0.
	legacyDirName = "swarmexec"

	envPrefix = "SWARMSHELL_"
	// legacyEnvPrefix is what every variable started with before v2.0.0.
	legacyEnvPrefix = "SWARMEXEC_"
)

// legacyEnvName maps a current variable name to the one it had before v2.0.0.
// It reports false for a name that never carried the prefix.
func legacyEnvName(name string) (string, bool) {
	rest, ok := strings.CutPrefix(name, envPrefix)
	if !ok {
		return "", false
	}
	return legacyEnvPrefix + rest, true
}

// envReader reads the environment and remembers every pre-v2.0.0 name it fell
// back to, so Load can name them all in one warning instead of one per
// variable. The zero value is ready to use.
type envReader struct{ legacy []string }

// get returns the value of name, or — when name is unset — of the pre-v2.0.0
// spelling, remembering that it did.
func (r *envReader) get(name string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	old, ok := legacyEnvName(name)
	if !ok {
		return ""
	}
	v := os.Getenv(old)
	if v != "" {
		r.legacy = append(r.legacy, old)
	}
	return v
}

// warning returns the single line Load adds to Config.Warnings, or "" when
// every variable was spelled the current way.
func (r *envReader) warning() string {
	if len(r.legacy) == 0 {
		return ""
	}
	noun, verb := "that name belongs", "Rename it to"
	if len(r.legacy) > 1 {
		noun, verb = "those names belong", "Rename them to"
	}
	return fmt.Sprintf("read %s from the environment: %s to swarmexec, this client's name before v2.0.0. %s %s — the old spelling is read for now and will stop being read in a later release",
		strings.Join(r.legacy, ", "), noun, verb, strings.Join(renamed(r.legacy), ", "))
}

// renamed spells a list of pre-v2.0.0 variable names the current way.
func renamed(old []string) []string {
	out := make([]string, len(old))
	for i, name := range old {
		out[i] = envPrefix + strings.TrimPrefix(name, legacyEnvPrefix)
	}
	return out
}

// legacyConfigWarning returns the line Load adds when the configuration was
// read from the directory the client used before v2.0.0, or "" when it was not.
func legacyConfigWarning(path string) string {
	if path == "" || !strings.Contains(path, string(os.PathSeparator)+legacyDirName+string(os.PathSeparator)) {
		return ""
	}
	return fmt.Sprintf("read the configuration from %s, where swarmexec kept it before v2.0.0. Move that directory to %s — this client looks there first and will stop looking in the old one in a later release",
		path, strings.Replace(path, string(os.PathSeparator)+legacyDirName+string(os.PathSeparator), string(os.PathSeparator)+dirName+string(os.PathSeparator), 1))
}
