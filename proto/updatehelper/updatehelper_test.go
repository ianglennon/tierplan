// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package updatehelper_test

import (
	"testing"

	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/updatehelper"
)

// The two values are on containers that agents and servers of other 0.x versions read, so they are pinned here.
func TestTheValuesAreFrozen(t *testing.T) {
	t.Parallel()
	if updatehelper.Role != "update-helper" {
		t.Errorf("Role = %q, want update-helper", updatehelper.Role)
	}
	if updatehelper.NamePrefix != "tierplan-update-helper-" {
		t.Errorf("NamePrefix = %q, want tierplan-update-helper-", updatehelper.NamePrefix)
	}
	if updatehelper.EnvUpdateID != "TIERPLAN_UPDATE_ID" {
		t.Errorf("EnvUpdateID = %q, want TIERPLAN_UPDATE_ID", updatehelper.EnvUpdateID)
	}
}

// The name prefix and the role label together make the update helper. A label can be set by anyone, and so can a
// name, so either alone is a user's own container (D-23).
func TestIs(t *testing.T) {
	t.Parallel()
	role := map[string]string{scanwire.RoleLabel: "update-helper"}
	for _, tc := range []struct {
		why    string
		name   string
		labels map[string]string
		want   bool
	}{
		{"the prefix and the label", "tierplan-update-helper-7f3a", role, true},
		{"with Docker's leading slash", "/tierplan-update-helper-7f3a", role, true},
		{"the label under another name", "my-app", role, false},
		{"the label under a name that only contains the prefix", "my-tierplan-update-helper-7f3a", role, false},
		{"two slashes", "//tierplan-update-helper-7f3a", role, false},
		{"the name with no label", "tierplan-update-helper-7f3a", nil, false},
		{"the name with the scanner's role", "tierplan-update-helper-7f3a", map[string]string{scanwire.RoleLabel: scanwire.RoleScanner}, false},
		{"the name with the role under another key", "tierplan-update-helper-7f3a", map[string]string{"role": "update-helper"}, false},
		{"the bare prefix", "tierplan-update-helper-", role, false},
		{"the bare prefix after a slash", "/tierplan-update-helper-", role, false},
		{"no name", "", role, false},
	} {
		if got := updatehelper.Is(tc.name, tc.labels); got != tc.want {
			t.Errorf("%s: Is(%q, %v) = %t, want %t", tc.why, tc.name, tc.labels, got, tc.want)
		}
	}
}
