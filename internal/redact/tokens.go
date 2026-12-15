// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package redact

import (
	"log/slog"
	"regexp"
)

// tokenShape is the one shape of a TierPlan API token: the personal (tpu_) or service (tps_)
// marker followed by at least sixteen base62 characters. It has no word-boundary anchor on
// purpose: a token glued to preceding word characters (x plus a token) must still be found, and
// the length floor, not a bare prefix, is what keeps ordinary words alone.
var tokenShape = regexp.MustCompile(`t(?:pu|ps)_[0-9A-Za-z]{16,}`)

// ContainsToken reports whether s holds a token shape anywhere. It is the single source of the
// shape for the query guard and the log masks, so they cannot drift (D-05).
func ContainsToken(s string) bool {
	return tokenShape.MatchString(s)
}

// MaskTokens replaces each token shape in s with Placeholder (D-05).
func MaskTokens(s string) string {
	return tokenShape.ReplaceAllString(s, Placeholder)
}

// ReplaceTokenAttr is a slog.HandlerOptions.ReplaceAttr that hides token shapes in every log line
// the server writes: the message and any string or error attribute, grouped or not. An error is
// replaced by the masked text of its message only when that text held a token, and any other
// attribute is returned unchanged (D-05, T-40-08).
func ReplaceTokenAttr(_ []string, a slog.Attr) slog.Attr {
	switch a.Value.Kind() {
	case slog.KindString:
		if s := a.Value.String(); ContainsToken(s) {
			a.Value = slog.StringValue(MaskTokens(s))
		}
	case slog.KindAny:
		if err, ok := a.Value.Any().(error); ok {
			if s := err.Error(); ContainsToken(s) {
				a.Value = slog.StringValue(MaskTokens(s))
			}
		}
	}
	return a
}
