// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"path/filepath"
	"reflect"
	"testing"
)

// Every value reaches docker as one argument, byte for byte, in each shell.
func TestQuote(t *testing.T) {
	values := map[string]string{
		"a single quote":         `it's`,
		"two single quotes":      `''`,
		"a double quote":         `say "hi"`,
		"spaces":                 `  a   folder  `,
		"a variable":             `$HOME`,
		"a command substitution": `$(id)`,
		"backticks":              "`id`",
		"a backslash":            `a\b\`,
		"a newline":              "one\ntwo",
		"a trailing newline":     "one\n",
		"a leading hyphen":       `-rf`,
		"an exclamation mark":    `hi!there`,
		"a semicolon":            `a;id`,
		"an asterisk":            `*`,
		"the empty string":       ``,
		"outside ASCII":          `Zürich`,
		"a leading tilde":        `~root`,
		"a leading equals sign":  `=ls`,
		"a hash":                 `#x`,
		"redirections":           `<a>b|c&`,
		"braces and brackets":    `{a,b}[::1]`,
		"everything at once":     "'\"$(id)`id`\\ ;*\n'",
	}
	for _, shell := range shells(t) {
		t.Run(filepath.Base(shell), func(t *testing.T) {
			for name, value := range values {
				t.Run(name, func(t *testing.T) {
					quoted, ok := quote(value)
					if !ok {
						t.Fatalf("quote refused %q", value)
					}
					calls, status := runScript(t, shell, "docker run "+quoted)
					if want := [][]string{{"run", value}}; status != 0 || !reflect.DeepEqual(calls, want) {
						t.Errorf("docker run %s: status %d, the stub got %q, want %q", quoted, status, calls, want)
					}
				})
			}
		})
	}

	// What a common command is made of comes back as it is, so that it reads like the one in the docs.
	for _, plain := range []string{
		"tierplan", "unless-stopped", "on-failure:3", "7480:7480", "53:53/udp", "tierplan-data:/data",
		"/var/run/docker.sock:/var/run/docker.sock", "ghcr.io/ianglennon/tierplan:0.4.0@sha256:0a1b", "a_b,c=d+e%f",
	} {
		if got, ok := quote(plain); !ok || got != plain {
			t.Errorf("quote(%q) = %q, %v, want it as it is", plain, got, ok)
		}
		if got, ok := positional(plain); !ok || got != plain {
			t.Errorf("positional(%q) = %q, %v, want it as it is", plain, got, ok)
		}
	}
	// Alone as an argument, a leading hyphen would be read as an option.
	for _, hyphen := range []string{"-rf", "--privileged", "-"} {
		if got, ok := positional(hyphen); ok {
			t.Errorf("positional(%q) = %q, want it refused", hyphen, got)
		}
	}
	if got, ok := positional("a b"); !ok || got != "'a b'" {
		t.Errorf("positional(%q) = %q, %v, want it quoted", "a b", got, ok)
	}
}

// A value that could show one thing in a terminal or on a page and run another is not written at all.
func TestQuoteRefuses(t *testing.T) {
	for name, value := range map[string]string{
		"a carriage return":        "safe\rrm",
		"an escape character":      "a\x1b[2K",
		"a NUL":                    "a\x00b",
		"a tab":                    "a\tb",
		"a delete":                 "a\x7fb",
		"a bidirectional override": "a\u202eb",
		"a zero-width character":   "a\u200bb",
		"a line separator":         "a\u2028b",
		"bytes that are no text":   "a\xffb",
		"a replaced byte":          "a\ufffdb",
	} {
		t.Run(name, func(t *testing.T) {
			if got, ok := quote(value); ok {
				t.Errorf("quote(%q) = %q, want it refused", value, got)
			}
			if got, ok := positional(value); ok {
				t.Errorf("positional(%q) = %q, want it refused", value, got)
			}
		})
	}
}
