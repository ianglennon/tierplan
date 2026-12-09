// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package envs

import "time"

// The values of the staleness level of a vulnerability DB build (Phase 34, G8).
const (
	// VulnDBLevelNone is the level of a DB with no build time: none is held.
	VulnDBLevelNone = "none"
	// VulnDBLevelCurrent is the level of a build younger than VulnDBStaleAfter.
	VulnDBLevelCurrent = "current"
	// VulnDBLevelStale is the level of a build VulnDBStaleAfter old or more, and younger than VulnDBEscalateAfter.
	VulnDBLevelStale = "stale"
	// VulnDBLevelEscalated is the level of a build VulnDBEscalateAfter old or more.
	VulnDBLevelEscalated = "escalated"
)

// VulnDBLevel is the staleness level of a DB built at builtAt, judged at the moment at. It is the level the settings DB
// table and the stale_db badge draw, so the SPA never holds the hour figures. It measures the age from the build time
// with the thresholds of the bell items (VulnDBStaleAfter, VulnDBEscalateAfter), both inclusive, so a build exactly
// that old is on the higher level and one a second younger is not. A zero build time is VulnDBLevelNone.
func VulnDBLevel(builtAt, at time.Time) string {
	if builtAt.IsZero() {
		return VulnDBLevelNone
	}
	age := at.Sub(builtAt)
	switch {
	case age >= VulnDBEscalateAfter:
		return VulnDBLevelEscalated
	case age >= VulnDBStaleAfter:
		return VulnDBLevelStale
	default:
		return VulnDBLevelCurrent
	}
}
