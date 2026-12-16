// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package redact_test

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/redact"
)

// A token-shaped string: the marker and 49 base62 characters. It is not a real token.
const shapeU = "tpu_AbCdEfGhIjKlMnOpQrStUvWxYz0123456789AbCdEfGhIjKlM"
const shapeS = "tps_AbCdEfGhIjKlMnOpQrStUvWxYz0123456789AbCdEfGhIjKlM"

func TestMaskTokens(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, in, want string
		contains       bool
	}{
		{"alone", shapeU, redact.Placeholder, true},
		{"several", "a " + shapeU + " b " + shapeS, "a <hidden> b <hidden>", true},
		{"glued to a letter", "x" + shapeU, "x<hidden>", true},
		{"glued to digits", "abc123" + shapeS, "abc123<hidden>", true},
		{"after a separator", "id=a-" + shapeU, "id=a-<hidden>", true},
		{"bare prefix", "tpu_", "tpu_", false},
		{"too short", "tpu_short", "tpu_short", false},
		{"fifteen characters", "tpu_" + strings.Repeat("a", 15), "tpu_" + strings.Repeat("a", 15), false},
		{"nothing", "plain text", "plain text", false},
	} {
		if got := redact.MaskTokens(tc.in); got != tc.want {
			t.Errorf("%s: MaskTokens = %q, want %q", tc.name, got, tc.want)
		}
		if got := redact.ContainsToken(tc.in); got != tc.contains {
			t.Errorf("%s: ContainsToken = %v, want %v", tc.name, got, tc.contains)
		}
	}
}

func TestMaskLogLineHidesTokenShapes(t *testing.T) {
	t.Parallel()
	for _, line := range []string{"got " + shapeU + " from client", "id" + shapeU + " seen"} {
		got, masked := redact.MaskLogLine(line, nil)
		if !masked {
			t.Errorf("%q: nothing reported replaced", line)
		}
		if strings.Contains(got, "AbCdEfGh") || redact.ContainsToken(got) {
			t.Errorf("%q: token still in %q", line, got)
		}
	}
}

func TestReplaceTokenAttr(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{ReplaceAttr: redact.ReplaceTokenAttr}))
	log.Info("msg "+shapeU,
		"s", "value "+shapeS,
		slog.Group("g", slog.String("inner", "x"+shapeU)),
		"err", errors.New("failed with "+shapeU),
		"n", 42,
		"plain", "keep")
	out := buf.String()
	if strings.Contains(out, "AbCdEfGh") || redact.ContainsToken(out) {
		t.Fatalf("a token shape reached the log: %s", out)
	}
	for _, want := range []string{`"n":42`, `"plain":"keep"`, `"inner":"x<hidden>"`, `"s":"value <hidden>"`} {
		if !strings.Contains(out, want) {
			t.Errorf("log %s lacks %s", out, want)
		}
	}
}
