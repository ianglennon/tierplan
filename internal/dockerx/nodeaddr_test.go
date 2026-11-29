// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockerx_test

import (
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx"
)

// The host address falls back to the manager address's host only for an unspecified status address, and keeps what
// Docker reports in every other case.
func TestNodeHostAddress(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, status, manager, want string
	}{
		{"unspecified v4 with a manager address", "0.0.0.0", "192.168.4.11:2377", "192.168.4.11"},
		{"unspecified v6 with a bracketed manager address", "::", "[fd00::1]:2377", "fd00::1"},
		{"worker with an unspecified address", "0.0.0.0", "", "0.0.0.0"},
		{"a specified address is never replaced", "192.168.4.12", "192.168.4.11:2377", "192.168.4.12"},
		{"manager address that does not split", "0.0.0.0", "not-an-address", "0.0.0.0"},
		{"manager host that is not an IP", "0.0.0.0", "manager-host:2377", "0.0.0.0"},
		{"manager host that is itself unspecified", "0.0.0.0", "0.0.0.0:2377", "0.0.0.0"},
		{"empty status address is kept", "", "192.168.4.11:2377", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := (dockerx.NodeRow{Address: tc.status, ManagerAddr: tc.manager}).HostAddress(); got != tc.want {
				t.Errorf("NodeRow.HostAddress() = %q, want %q", got, tc.want)
			}
			if got := (dockerx.NodeDetail{Address: tc.status, ManagerAddr: tc.manager}).HostAddress(); got != tc.want {
				t.Errorf("NodeDetail.HostAddress() = %q, want %q", got, tc.want)
			}
		})
	}
}
