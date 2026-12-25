// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// quote is s as one argument of a POSIX shell command (D-13): as it is when it is made of plain characters, and in
// single quotes otherwise. It is the one place that decides how a value from Docker is written into a command that a
// person pastes into a root shell.
//
// False means that the value must not be written at all: it holds a control character other than a newline, a format
// character such as a bidirectional override or a zero-width space, or bytes that are not text. It could show one
// thing in a terminal or on a page and run another. The caller then names what it could not write.
func quote(s string) (string, bool) {
	// utf8.RuneError is also what a byte that is not text became when the engine's answer was decoded.
	if strings.ContainsFunc(s, func(r rune) bool { return r == utf8.RuneError || r != '\n' && !unicode.IsGraphic(r) }) {
		return "", false
	}
	// zsh reads a leading equals sign as the path of a command.
	if s != "" && s[0] != '=' && !strings.ContainsFunc(s, notPlain) {
		return s, true
	}
	// Nothing is special between single quotes, and a single quote cannot be written there: end the quotes, escape
	// one and open them again.
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'", true
}

// notPlain reports whether a shell could read r as something else than itself.
func notPlain(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return false
	}
	return !strings.ContainsRune("_./:@=,+-%", r)
}

// positional is quote for a value that stands alone as an argument, where a leading hyphen would be read as an option:
// it refuses those too.
func positional(s string) (string, bool) {
	if strings.HasPrefix(s, "-") {
		return "", false
	}
	return quote(s)
}
