// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package envs

import (
	"testing"
	"time"
)

func TestVulnDBLevelBoundaries(t *testing.T) {
	at := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name    string
		builtAt time.Time
		want    string
	}{
		{"zero", time.Time{}, VulnDBLevelNone},
		{"fresh", at.Add(-time.Hour), VulnDBLevelCurrent},
		{"a second below stale", at.Add(-VulnDBStaleAfter + time.Second), VulnDBLevelCurrent},
		{"exactly stale", at.Add(-VulnDBStaleAfter), VulnDBLevelStale},
		{"a second below escalated", at.Add(-VulnDBEscalateAfter + time.Second), VulnDBLevelStale},
		{"exactly escalated", at.Add(-VulnDBEscalateAfter), VulnDBLevelEscalated},
		{"far past escalated", at.Add(-VulnDBEscalateAfter * 3), VulnDBLevelEscalated},
	}
	for _, c := range cases {
		if got := VulnDBLevel(c.builtAt, at); got != c.want {
			t.Errorf("%s: level = %q, want %q", c.name, got, c.want)
		}
	}
}
