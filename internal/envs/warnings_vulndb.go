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

// WarnVulnDBBehind is the environment's vulnerability DB item (Phase 31, D-20): a scanning agent in the environment holds a DB
// that lags the mirror's build by VulnDBStaleAfter or more, or holds none while the mirror has one to give. It is a warning,
// an error from VulnDBEscalateAfter. It is told to callers who can read the environment, is derived from live state like the
// rest and blocks nothing (VDB-03).
const WarnVulnDBBehind = "vuln_db_behind"

// The values of VulnDBAgentFacts.DB, which are the values an agent reports.
const (
	vulnDBPresent = "present"
	vulnDBAbsent  = "absent"
)

// VulnDBAgentFacts is what the bell needs to know of the DB of one live DB-sync agent.
type VulnDBAgentFacts struct {
	AgentID string
	// Node is the host name the agent reports, at most 64 characters.
	Node string
	// DB is "present", "absent" or "unknown", as the agent reported.
	DB string
	// Schema is the DB schema the agent's scanner reads; 0 when the agent does no DB sync.
	Schema int
	// BuiltAt is the build time of the DB the agent holds (never when it was fetched); zero when it holds none.
	BuiltAt time.Time
	// State is the sync state ("current", "queued", "syncing", "failed", "retrying" or empty); ErrorCode the code of the last
	// failed sync, empty when there is none.
	State, ErrorCode string
}

// VulnDBBehindWarnings is the environment's vuln_db_behind item: at most one, naming the worst agent (D-20). mirror answers
// the build time of the mirror's promoted DB of a schema, false when the schema has none. It is pure: the caller reads the
// facts and the clock.
//
// An agent is behind when its DB is present, its schema is one the mirror holds a strictly newer build of, and the DB's age
// (at minus its build time, D-19) reaches VulnDBStaleAfter, inclusive. The item is an error when the worst age reaches
// VulnDBEscalateAfter.
func VulnDBBehindWarnings(envID, envName string, scanOn bool, agents []VulnDBAgentFacts, mirror func(schema int) (time.Time, bool), at time.Time) []EnvWarning {
	if !scanOn || mirror == nil {
		return nil
	}
	var worst *VulnDBAgentFacts
	var severity string
	count := 0
	for i := range agents {
		a := &agents[i]
		if a.Schema <= 0 || a.DB != vulnDBPresent || a.BuiltAt.IsZero() {
			continue
		}
		latest, ok := mirror(a.Schema)
		if !ok || !latest.After(a.BuiltAt) {
			continue
		}
		age := at.Sub(a.BuiltAt)
		level := ""
		switch {
		case age >= VulnDBEscalateAfter:
			level = SeverityError
		case age >= VulnDBStaleAfter:
			level = SeverityWarning
		default:
			continue
		}
		count++
		if level == SeverityError {
			severity = SeverityError
		} else if severity == "" {
			severity = SeverityWarning
		}
		if worst == nil || a.BuiltAt.Before(worst.BuiltAt) {
			worst = a
		}
	}
	if worst == nil {
		return nil
	}
	return []EnvWarning{{
		ID: WarnVulnDBBehind, Severity: severity, EnvID: envID, EnvName: envName, Node: worst.Node, AgentID: worst.AgentID,
		Count: count, DBBuiltAt: worst.BuiltAt.UTC(), DBError: worst.ErrorCode,
	}}
}
