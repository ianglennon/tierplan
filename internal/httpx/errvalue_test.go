// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package httpx

import (
	"testing"

	"github.com/danielgtaylor/huma/v2"
)

func TestRedactErrorValues(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		loc   string
		value any
		keep  bool
	}{
		{"body", map[string]any{"currentPassword": "x"}, false},
		{"", "x", true},
		{"reason", "2026-01-01T00:30:00Z", true},
		{"ingress_port_in_use", []any{"web"}, true},
		{"body.envIds", []any{"a", "b"}, false},
		{"body.currentPassword", "x", false},
		{"body.newPassword", "x", false},
		{"body.items[0].secret", "x", false},
		{"body.passphrase", "x", false},
		{"body.envIds", "env-1", false},
		{"body.envIds[1]", 5, false},
		{"body.pools[3].cidr", 3, true},
		{"body.name", "a-name", true},
		{"query.limit", 500, true},
		{"path.id", "abc", true},
	} {
		em := &huma.ErrorModel{Errors: []*huma.ErrorDetail{{Location: c.loc, Message: "m", Value: c.value}}}
		if _, err := redactErrorValues(nil, "422", em); err != nil {
			t.Fatal(err)
		}
		if got := em.Errors[0].Value != nil; got != c.keep {
			t.Errorf("%s %#v: value kept = %v, want %v", c.loc, c.value, got, c.keep)
		}
		if em.Errors[0].Location != c.loc || em.Errors[0].Message != "m" {
			t.Errorf("%s: location or message changed", c.loc)
		}
	}
	// Anything that is not a problem passes through untouched.
	body := map[string]string{"a": "b"}
	out, err := redactErrorValues(nil, "200", body)
	if m, ok := out.(map[string]string); err != nil || !ok || m["a"] != "b" {
		t.Error("a non-problem body was changed")
	}
}
