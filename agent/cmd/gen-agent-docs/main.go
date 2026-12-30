// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

// Command gen-agent-docs writes the agent's flag table into agent/README.md and
// the site's agents page, from the flags the agent defines. Run it from the
// repository root, via `make agent-docs`; `make agent-docs-check` regenerates
// and fails on a diff.
package main

import (
	"flag"
	"fmt"
	"os"

	"swarmshell/agent/internal/flagdocs"
)

func main() {
	readme := flag.String("readme", "agent/README.md", "the agent's README")
	page := flag.String("page", "site/docs/agents.html", "the site's agents page")
	flag.Parse()

	err := write(*readme, flagdocs.Markdown())
	if err == nil {
		err = write(*page, flagdocs.HTML())
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "gen-agent-docs:", err)
		os.Exit(1)
	}
}

// write puts table between the markers of the file at path.
func write(path, table string) error {
	prev, err := os.ReadFile(path) // #nosec G304 -- a documentation file of this repository
	if err != nil {
		return err
	}
	doc, err := flagdocs.Apply(string(prev), table)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return os.WriteFile(path, []byte(doc), 0o644) // #nosec G306 -- public documentation
}
