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
	// The sync states in which a transfer to the agent is on its way.
	vulnDBQueued  = "queued"
	vulnDBSyncing = "syncing"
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
// An agent that holds a DB is behind when the mirror holds a strictly newer build of its schema and the DB's age (at minus its
// build time, D-19) reaches VulnDBStaleAfter, inclusive: a warning, an error from VulnDBEscalateAfter. An agent that holds no
// DB is behind, as a warning with no age, when the mirror holds a promoted build of its schema, which is newer than nothing,
// and no transfer to it is queued or running. While the mirror holds no build of the schema there is nothing to be behind of,
// and the install-wide item says so. An agent that does no DB sync (schema 0) or whose DB is not known says nothing.
//
// The item names the dated agent with the oldest build, or, when only agents without a DB are behind, the first by node and
// then agent ID. Its count is every agent that raised and its severity the worst of them.
func VulnDBBehindWarnings(envID, envName string, scanOn bool, agents []VulnDBAgentFacts, mirror func(schema int) (time.Time, bool), at time.Time) []EnvWarning {
	if !scanOn || mirror == nil {
		return nil
	}
	var worst *VulnDBAgentFacts
	severity := ""
	count := 0
	for i := range agents {
		a := &agents[i]
		if a.Schema <= 0 {
			continue
		}
		latest, ok := mirror(a.Schema)
		if !ok {
			continue
		}
		level := SeverityWarning
		switch a.DB {
		case vulnDBPresent:
			if a.BuiltAt.IsZero() || !latest.After(a.BuiltAt) {
				continue
			}
			age := at.Sub(a.BuiltAt)
			switch {
			case age >= VulnDBEscalateAfter:
				level = SeverityError
			case age >= VulnDBStaleAfter:
			default:
				continue
			}
		case vulnDBAbsent:
			if a.State == vulnDBQueued || a.State == vulnDBSyncing {
				continue
			}
		default:
			continue
		}
		count++
		if level == SeverityError {
			severity = SeverityError
		} else if severity == "" {
			severity = SeverityWarning
		}
		if worst == nil || vulnDBWorse(a, worst) {
			worst = a
		}
	}
	if worst == nil {
		return nil
	}
	w := EnvWarning{
		ID: WarnVulnDBBehind, Severity: severity, EnvID: envID, EnvName: envName, Node: worst.Node, AgentID: worst.AgentID,
		Count: count, DBError: worst.ErrorCode,
	}
	if worst.DB == vulnDBAbsent {
		w.DBState = vulnDBAbsent
	} else {
		w.DBBuiltAt = worst.BuiltAt.UTC()
	}
	return []EnvWarning{w}
}

// vulnDBWorse reports whether a is a worse agent to name than b: a dated one before an absent one, the older build of two
// dated ones, and of two absent ones the first by node and then agent ID. Equal builds fall back to the same order, so the
// choice does not depend on the order the agents come in.
func vulnDBWorse(a, b *VulnDBAgentFacts) bool {
	aDated, bDated := a.DB == vulnDBPresent, b.DB == vulnDBPresent
	if aDated != bDated {
		return aDated
	}
	if aDated && !a.BuiltAt.Equal(b.BuiltAt) {
		return a.BuiltAt.Before(b.BuiltAt)
	}
	if a.Node != b.Node {
		return a.Node < b.Node
	}
	return a.AgentID < b.AgentID
}
