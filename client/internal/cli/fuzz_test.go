// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"reflect"
	"strings"
	"testing"

	"github.com/rivo/tview"

	"swarmshell/client/internal/portfwd"
)

// The env editor's text is typed (or pasted) by the operator. Whatever parses
// must render back to text that parses to the same entries: the editor
// re-renders after every apply, and a value that changed on the way would be a
// silent edit of a running service.
func FuzzParseEnvText(f *testing.F) {
	for _, s := range []string{
		"",
		"A=1\nB=two words\n# comment\n\nC=",
		"KEY<<EOF\nline one\nline two\nEOF\nB=1",
		"KEY<<EOF\nEOF\nEOF",
		"KEY<<EOF\nnever closed",
		"A=1\nA=2",
		"=novalue",
		"A=1\r\nB=2\r\n",
		"K<<X\n\nX\nL<<X2\nX\nX2",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, text string) {
		items, err := parseEnvText(text)
		if err != nil {
			return
		}
		again, err := parseEnvText(formatEnvText(items))
		if err != nil {
			t.Fatalf("rendered text does not parse: %v\n%q", err, formatEnvText(items))
		}
		if !reflect.DeepEqual(items, again) {
			t.Fatalf("env changed on a round trip:\n  %q\n  %q", items, again)
		}
	})
}

// Port arguments come straight from the command line and from the forward
// form: a spec is either an error or a pair of real ports.
func FuzzPortSpecs(f *testing.F) {
	for _, s := range []string{"8080", "9090:8080", "0", "65535:1", "65536", ":", "1:", ":1", " 80 : 90 ", "-1", "1e3", "٣"} {
		f.Add(s, s, s)
	}
	f.Fuzz(func(t *testing.T, spec, address, local string) {
		l, r, err := portfwd.ParsePortSpec(spec)
		if err == nil && (l == 0 || l > 65535 || r == 0 || r > 65535) {
			t.Fatalf("portfwd.ParsePortSpec(%q) = %d, %d without an error", spec, l, r)
		}
		fs, err := parseForwardForm(spec, address, local)
		if err == nil && (fs.local == 0 || fs.local > 65535 || fs.remote == 0 || fs.remote > 65535) {
			t.Fatalf("parseForwardForm(%q, %q, %q) = %+v without an error", spec, address, local, fs)
		}
	})
}

// The detail block cuts an image reference at a column limit. The reference is
// fetched from the Docker API and is valid UTF-8 in practice, but a function
// that cuts foreign text must be total: for any bytes and any limit it may not
// panic, the two halves must give the input back, and the head must fit.
func FuzzSplitWidth(f *testing.F) {
	for _, s := range []string{"", "nginx:1.27", "a\xffb\xc3", "\xe2\x82", "日本語:v1", "x\x00y", "[red]z[-]"} {
		f.Add(s, 3)
		f.Add(s, 0)
		f.Add(s, -1)
	}
	f.Fuzz(func(t *testing.T, s string, n int) {
		head, rest := splitWidth(s, n)
		if head+rest != s {
			t.Fatalf("splitWidth(%q, %d) = %q + %q, want the input back", s, n, head, rest)
		}
		if n >= 0 && tview.TaggedStringWidth(head) > n {
			t.Fatalf("head %q is wider than %d", head, n)
		}
		tail := tailWidth(s, n)
		if !strings.HasSuffix(s, tail) || (n >= 0 && tview.TaggedStringWidth(tail) > n) {
			t.Fatalf("tailWidth(%q, %d) = %q", s, n, tail)
		}
		_ = clampWidth(s, n)
	})
}
