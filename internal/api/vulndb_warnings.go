// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"slices"
	"time"

	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/vulndb"
)

// The levels of a vuln_db_stale item.
const (
	vulnDBLevelWarning = "warning"
	vulnDBLevelError   = "error"
)

// staleItems is the install-wide vuln_db_stale item, one per schema (Phase 31, D-19, D-20, VDB-03). It is pure: the
// caller reads the state rows and the clock.
//
// While scanning is in use, a schema with a promoted build (its row has a digest) is old when now minus the build
// time reaches envs.VulnDBStaleAfter, and an error when it reaches envs.VulnDBEscalateAfter, both inclusive. A schema
// with no promoted build, or no row at all for the default schema, is neverFilled: it carries no build time and no
// age, so it cannot read as fresh. While scanning is not in use nothing is raised for any schema: the scheduler
// skips its rounds then (D-13), so an idle mirror ages by design and no admin action but a manual refresh could
// clear the item. The item names the row's last mirror error code. It is for the bell only and blocks nothing.
func staleItems(states []vulndb.State, scanningInUse bool, now time.Time) []WarningBody {
	rows := slices.Clone(states)
	if !slices.ContainsFunc(rows, func(s vulndb.State) bool { return s.Schema == vulndb.DefaultSchema }) {
		rows = append(rows, vulndb.State{Schema: vulndb.DefaultSchema})
	}
	slices.SortStableFunc(rows, func(a, b vulndb.State) int { return a.Schema - b.Schema })

	var out []WarningBody
	if !scanningInUse {
		return out
	}
	for _, s := range rows {
		if s.Digest == "" {
			out = append(out, WarningBody{ID: warningVulnDBStale, VulnDB: &WarningVulnDBBody{
				Schema: s.Schema, Level: vulnDBLevelWarning, NeverFilled: true, LastErrorCode: s.LastErrorCode,
			}})
			continue
		}
		age := now.Sub(s.BuiltAt)
		level := ""
		switch {
		case age >= envs.VulnDBEscalateAfter:
			level = vulnDBLevelError
		case age >= envs.VulnDBStaleAfter:
			level = vulnDBLevelWarning
		default:
			continue
		}
		built := s.BuiltAt.UTC()
		seconds := int64(age / time.Second)
		out = append(out, WarningBody{ID: warningVulnDBStale, VulnDB: &WarningVulnDBBody{
			Schema: s.Schema, Level: level, BuiltAt: &built, AgeSeconds: &seconds, LastErrorCode: s.LastErrorCode,
		}})
	}
	return out
}
