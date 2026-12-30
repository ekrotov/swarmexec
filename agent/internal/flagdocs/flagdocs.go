// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

// Package flagdocs renders the agent's flag table for agent/README.md and the
// site, from the flags config defines.
package flagdocs

import (
	"errors"
	"html"
	"regexp"
	"slices"
	"strings"

	"swarmshell/agent/internal/config"
)

// Markers around the generated table.
const (
	begin = "<!-- agent-flags:begin"
	end   = "<!-- agent-flags:end -->"
)

// format is what differs between the two documents.
type format struct {
	code func(string) string // sets a literal as code
	text func(string) string // escapes running text
	// seeAlso links a row to the section that explains it.
	seeAlso map[string]string
}

var markdown = format{
	code: func(s string) string { return "`" + s + "`" },
	text: func(s string) string { return s },
	seeAlso: map[string]string{
		"healthcheck": " (see [Health check](#health-check))",
	},
}

var page = format{
	code: func(s string) string { return "<code>" + html.EscapeString(s) + "</code>" },
	text: html.EscapeString,
	seeAlso: map[string]string{
		"ca-cert":       ` — see <a href="/docs/authentication#auth">mutual TLS</a>`,
		"policy-file":   ` — see <a href="/docs/authentication#policy">authorization policy</a>`,
		"forward-image": ` — see <a href="/docs/port-forward">port-forward</a>`,
		"audit-dest":    ` — see <a href="/docs/authentication#audit">events and fields</a>`,
		"metrics-addr":  ` — see <a href="#monitoring">monitoring the agents</a>`,
		"healthcheck":   ` — see <a href="#healthcheck">health check</a>`,
	},
}

// healthcheck is not in the FlagSet: cmd/agent handles it before the flags are
// parsed, and it has no environment variable.
var healthcheck = config.FlagDoc{
	Name:  "healthcheck",
	Usage: "run the container health probe instead of the agent and exit 0/1",
}

// flags returns what both tables list, in name order.
func flags() []config.FlagDoc {
	docs := append(config.FlagDocs(), healthcheck)
	slices.SortFunc(docs, func(a, b config.FlagDoc) int { return strings.Compare(a.Name, b.Name) })
	return docs
}

// quoted matches a quoted literal, flagRef something that reads like a flag.
var (
	quoted  = regexp.MustCompile(`"[^"]*"`)
	flagRef = regexp.MustCompile(`(^|[ (/])(-[a-z][a-z-]*)`)
)

// description marks up one usage string: quoted literals and the names of
// other flags become code.
func (f format) description(usage string, known map[string]bool) string {
	refs := func(s string) string {
		return flagRef.ReplaceAllStringFunc(f.text(s), func(m string) string {
			sub := flagRef.FindStringSubmatch(m)
			if !known[sub[2]] {
				return m
			}
			return sub[1] + f.code(sub[2])
		})
	}
	var b strings.Builder
	last := 0
	for _, at := range quoted.FindAllStringIndex(usage, -1) {
		b.WriteString(refs(usage[last:at[0]]))
		b.WriteString(f.code(usage[at[0]+1 : at[1]-1]))
		last = at[1]
	}
	b.WriteString(refs(usage[last:]))
	return b.String()
}

// rows returns the cells of every flag: flag, environment, default, meaning.
func (f format) rows() [][4]string {
	docs := flags()
	known := make(map[string]bool, len(docs))
	for _, d := range docs {
		known["-"+d.Name] = true
	}
	cell := func(s string) string {
		if s == "" {
			return "—"
		}
		return f.code(s)
	}
	rows := make([][4]string, 0, len(docs))
	for _, d := range docs {
		rows = append(rows, [4]string{
			f.code("-" + d.Name), cell(d.Env), cell(d.Default),
			f.description(d.Usage, known) + f.seeAlso[d.Name],
		})
	}
	return rows
}

// Markdown is the table of agent/README.md.
func Markdown() string {
	var b strings.Builder
	b.WriteString("| Flag | Env | Default | Description |\n|------|-----|---------|-------------|\n")
	for _, r := range markdown.rows() {
		b.WriteString("| " + strings.Join(r[:], " | ") + " |\n")
	}
	return b.String()
}

// HTML is the table of the site's agents page, indented as the page is.
func HTML() string {
	var b strings.Builder
	b.WriteString("      <div class=\"tablewrap\"><table>\n")
	b.WriteString("        <thead><tr><th>Flag</th><th>Env</th><th>Default</th><th>Meaning</th></tr></thead>\n")
	b.WriteString("        <tbody>\n")
	for _, r := range page.rows() {
		b.WriteString("          <tr><td>" + strings.Join(r[:], "</td><td>") + "</td></tr>\n")
	}
	b.WriteString("        </tbody>\n      </table></div>\n")
	return b.String()
}

// Apply replaces what is between the agent-flags markers of doc with table,
// leaving the markers in place.
func Apply(doc, table string) (string, error) {
	i := strings.Index(doc, begin)
	j := strings.Index(doc, end)
	if i < 0 || j < i {
		return "", errors.New("agent-flags markers not found")
	}
	nl := strings.Index(doc[i:], "\n")
	if nl < 0 || i+nl > j {
		return "", errors.New("agent-flags begin marker is malformed")
	}
	// The end marker keeps its indentation: cut back to the line start.
	last := strings.LastIndex(doc[:j], "\n") + 1
	return doc[:i+nl+1] + table + doc[last:], nil
}
