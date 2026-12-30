// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package redact

import (
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/ianglennon/tierplan/internal/jobs"
)

// The forms a log line writes a secret in, besides a value it is told about.
var (
	// ansi matches the terminal escape sequences a program writes to colour or retitle its output:
	// CSI sequences (ESC [ ... final byte), OSC strings (ESC ] ... BEL or ESC \) and two-byte escapes.
	ansi = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)?|[@-Z\\-_])`)
	// authorization matches an Authorization header or pair and keeps the scheme word, so
	// "Authorization: Bearer abc" becomes "Authorization: Bearer <hidden>".
	authorization = regexp.MustCompile(`(?i)(\b(?:proxy-)?authorization\b["']?\s*[:=]\s*["']?)((?:bearer|basic|token|digest)\s+)?[^\s"',;]+`)
	// bearer matches a bearer or basic credential written on its own. A short word after "bearer" is
	// prose, so at least eight characters of token are needed.
	bearer = regexp.MustCompile(`(?i)\b(bearer|basic)(\s+)[A-Za-z0-9._~+/=-]{8,}`)
	// quotedColon matches "name": "value" and name: 'value', a quoted value after a colon; a JSON log
	// line is written this way.
	quotedColon = regexp.MustCompile(`"?([A-Za-z_][A-Za-z0-9_.-]*)"?\s*:\s*("[^"]*"|'[^']*')`)
	// pairAfterColon matches name: other=value, where the whole pair is what the name stands before.
	pairAfterColon = regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_.-]*)\s*:\s+([A-Za-z_][A-Za-z0-9_.-]*=(?:"[^"]*"|'[^']*'|[^\s"']*))`)
	// bareColon matches name: value with a space after the colon. A clock time (12:30:45) has none.
	bareColon = regexp.MustCompile(`(?i)\b([A-Za-z_][A-Za-z0-9_.-]*)\s*:\s+((?:(?:bearer|basic|token|digest)\s+)?[^\s"',;]+)`)
	// namedValue matches a name=value pair: a name of letters, digits, dots, dashes and underscores,
	// an equals sign, and a value that is a quoted text or a run without spaces.
	namedValue = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_.-]*)=("[^"]*"|'[^']*'|[^\s"']+)`)
)

// MaskLogLine hides the secrets in one line of a container's log before it is stored (D-06). It
// replaces, in this order: every control character and terminal escape sequence is removed, so one
// cannot split a secret to get past the masks; every one of secrets of at least four characters,
// the longest first; the user-info of a URL (//user:password@host); the credential of an
// Authorization header or a Bearer or Basic token; every token shape (tpu_ or tps_ and sixteen or more base62 characters, wherever it sits); and the value of each name=value or name: value
// pair whose name looks like a secret (password, token, key and the other words secretName knows),
// so "password=hunter2" becomes "password=<hidden>" and "PORT=8080" is left alone. A pair is also found inside a list
// written as one run, as "o=addr=h,password=x", and its value ends before a ": " that goes on with the message. Last, bytes that
// are not UTF-8 are dropped and the line is cut at jobs.MaxDetailRunes characters. The second result
// reports whether anything was replaced as a secret.
//
// Masking is best effort: a log can write a secret in any form, and the people who read what is
// stored are told so.
func MaskLogLine(line string, secrets []string) (string, bool) {
	base := StripControls(line)
	out := base
	if r := literalReplacer(secrets); r != nil {
		out = r.Replace(out)
	}
	out = maskUserInfo(out)
	out = authorization.ReplaceAllString(out, "${1}${2}"+Placeholder)
	out = bearer.ReplaceAllString(out, "${1}${2}"+Placeholder)
	out = MaskTokens(out)
	out = quotedColon.ReplaceAllStringFunc(out, func(m string) string {
		sub := quotedColon.FindStringSubmatch(m)
		if !secretName(sub[1]) {
			return m
		}
		quote := sub[2][:1]
		return m[:len(m)-len(sub[2])] + quote + Placeholder + quote
	})
	// Before bareColon, which would take the pair's name and leave what follows a quote or a semicolon in the line.
	out = pairAfterColon.ReplaceAllStringFunc(out, func(m string) string {
		sub := pairAfterColon.FindStringSubmatch(m)
		if !secretName(sub[1]) || strings.Contains(sub[2], Placeholder) {
			return m
		}
		return m[:len(m)-len(sub[2])] + Placeholder
	})
	out = bareColon.ReplaceAllStringFunc(out, func(m string) string {
		sub := bareColon.FindStringSubmatch(m)
		// The name can be the value of a pair before it, as in "token=password: x": what follows is hidden all the same,
		// and with it the word after a secret value that itself names a secret (A2-WR-02).
		if !secretName(sub[1]) || strings.Contains(sub[2], Placeholder) {
			return m
		}
		return m[:len(m)-len(sub[2])] + Placeholder
	})
	out = namedValue.ReplaceAllStringFunc(out, maskPair)
	masked := out != base
	return jobs.Clean(out, nil), masked
}

// maskPair is one match of namedValue with what is secret in it hidden. A value without quotes is one run, so a list of
// options, as a mount's, is one match: the first pair in it whose name looks like a secret is hidden with all that
// follows it, since a password can hold a comma.
func maskPair(m string) string {
	// A colon at the end of the run ends the value and is no part of it, unless it is all the value there is.
	run := strings.TrimSuffix(m, ":")
	if strings.HasSuffix(run, "=") {
		run = m
	}
	// tail is what stays behind a pair inside the run: the quote that closes the run's value, and the colon.
	tail := m[len(run):]
	if last := run[len(run)-1]; last == '"' || last == '\'' {
		tail = string(last) + tail
	}
	for i := 1; i+1 < len(run); i++ {
		if run[i] != '=' {
			continue
		}
		start := i
		for start > 0 && nameByte(run[start-1]) {
			start--
		}
		switch {
		case !secretName(run[start:i]):
		case run[i+1] == '"' || run[i+1] == '\'':
			// The quotes of a value of its own go with it.
			return run[:i+1] + Placeholder + m[len(run):]
		default:
			return run[:i+1] + Placeholder + tail
		}
	}
	return m
}

// nameByte says whether c can be part of the name of a pair, as namedValue has it.
func nameByte(c byte) bool {
	return c == '_' || c == '.' || c == '-' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// StripControls removes bytes that are not UTF-8, terminal escape sequences and every control
// character except a tab. MaskLogLine starts with it; a caller that masks a line with values of its
// own before MaskLogLine must strip the line first too, or an escape written inside a secret hides it
// from that mask and the stripping then puts it back together.
func StripControls(s string) string {
	s = ansi.ReplaceAllString(strings.ToValidUTF8(s, ""), "")
	return strings.Map(func(r rune) rune {
		if r != '\t' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

// literalReplacer replaces each of secrets by Placeholder, the longest first so a secret that holds
// another is hidden whole, or is nil when none is worth hiding.
func literalReplacer(secrets []string) *strings.Replacer {
	var values []string
	for _, s := range secrets {
		if len(s) >= minLogSecret && !slices.Contains(values, s) {
			values = append(values, s)
		}
	}
	if len(values) == 0 {
		return nil
	}
	slices.SortFunc(values, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	pairs := make([]string, 0, 2*len(values))
	for _, v := range values {
		pairs = append(pairs, v, Placeholder)
	}
	return strings.NewReplacer(pairs...)
}

// minLogSecret is the shortest value hidden wherever it appears in a log line. A shorter one would
// turn up inside ordinary words, so hiding it would only spoil the line.
const minLogSecret = 4

// maxSecretLines and maxSecretBytes bound the work of hiding a multi-line secret line by line, as the
// stack masker's limits do. The value as a whole is always hidden, whatever its size.
const (
	maxSecretLines = 200
	maxSecretBytes = 64 << 10
)

// SecretEnvValues are the values of the "NAME=value" entries of a container's environment whose
// name looks like a secret (see secretName), at least minLogSecret characters long. They are what a
// container's log is most likely to echo, so MaskLogLine hides them wherever they appear. A value of
// several lines (a PEM key, a JSON credential) never appears whole in one log line, so each of its
// lines, trimmed and at least minLogSecret characters long, is a value of its own after the whole.
func SecretEnvValues(env []string) []string {
	var out []string
	for _, kv := range env {
		name, value, ok := strings.Cut(kv, "=")
		if !ok || len(value) < minLogSecret || !secretName(name) {
			continue
		}
		out = append(out, value)
		if len(value) > maxSecretBytes || !strings.Contains(value, "\n") {
			continue
		}
		lines := strings.Split(value, "\n")
		for _, line := range lines[:min(len(lines), maxSecretLines)] {
			if line = strings.TrimSpace(line); len(line) >= minLogSecret && !slices.Contains(out, line) {
				out = append(out, line)
			}
		}
	}
	return out
}
