// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package vulndb is the server's verified mirror of the Trivy vulnerability DB (VDB-01, Phase 31).
//
// The blobs live under <data>/vulndb/<schema>/ and there is one state row per schema in vuln_db_state, kept
// by StateStore. Neither the blobs nor the state rows are ever backed up: a restored server mirrors again.
// The settings that drive the mirror are backed up, as part of the settings table.
package vulndb
