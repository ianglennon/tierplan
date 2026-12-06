// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package envs

import "time"

// The thresholds of the vulnerability DB staleness items (Phase 31, D-19, D-20, VDB-03). The install-wide
// vuln_db_stale item of the API and the environment's own item share them, so the two cannot disagree on when a DB is
// old.
const (
	// VulnDBStaleAfter is the age of a DB build at which the bell shows a warning. The comparison is inclusive: a
	// build exactly this old raises it, one a second younger does not. The age is measured from the build time
	// (metadata.json UpdatedAt), never from when TierPlan fetched the build.
	VulnDBStaleAfter = 72 * time.Hour
	// VulnDBEscalateAfter is the age at which the warning becomes an error. The comparison is inclusive and
	// measured from the build time like VulnDBStaleAfter.
	VulnDBEscalateAfter = 168 * time.Hour
)
