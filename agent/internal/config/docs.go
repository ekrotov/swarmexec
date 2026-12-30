// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"flag"
	"io"
	"strconv"
	"strings"

	"swarmshell/agent/internal/limits"
)

// FlagDoc is one flag as the documentation shows it.
type FlagDoc struct {
	Name    string // without the leading dash
	Env     string // environment variable, "" when there is none
	Default string // default in an empty environment, "" when there is none
	Usage   string // usage string without its "(env …)" suffix
}

// FlagDocs describes every flag of the FlagSet, in name order as -h lists
// them. The defaults are the built-in ones: whatever the environment of the
// calling process holds is not consulted.
func FlagDocs() []FlagDoc {
	unset := func(string) (string, bool) { return "", false }
	fs := newFlagSet(&Config{}, &envReader{lookup: unset}, io.Discard)

	var docs []FlagDoc
	fs.VisitAll(func(f *flag.Flag) {
		d := FlagDoc{Name: f.Name, Usage: f.Usage}
		if usage, env, ok := strings.Cut(f.Usage, " (env "); ok {
			d.Usage, d.Env = usage, strings.TrimSuffix(env, ")")
		}
		// A switch without a variable, such as -version, has no default
		// worth a column.
		if d.Env != "" {
			d.Default = docDefault(f)
		}
		docs = append(docs, d)
	})
	return docs
}

// docDefault is the value a flag has in effect when nothing sets it.
func docDefault(f *flag.Flag) string {
	// 0 stands for "the built-in default" here; document the number.
	switch f.Name {
	case "max-streams":
		return strconv.Itoa(limits.DefaultMaxStreams)
	case "max-forward-sidecars":
		return strconv.Itoa(limits.DefaultMaxForwardSidecars)
	}
	v := f.DefValue
	// time.Duration prints 30m as "30m0s" and 12h as "12h0m0s".
	if strings.HasSuffix(v, "m0s") {
		v = strings.TrimSuffix(v, "0s")
	}
	if strings.HasSuffix(v, "h0m") {
		v = strings.TrimSuffix(v, "0m")
	}
	return v
}
