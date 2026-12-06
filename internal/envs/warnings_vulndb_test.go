// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package envs

import (
	"testing"
	"time"
)

// The environment's vuln_db_behind rule (Phase 31, D-19, D-20, VDB-03): a pure function of the agents' facts, the mirror's
// builds and the clock.

var vulnDBNow = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

// mirrorBuilt is a mirror whose promoted DB of schema 1 was built one hour ago; any other schema has none.
func mirrorBuilt(schema int) (time.Time, bool) {
	if schema == 1 {
		return vulnDBNow.Add(-time.Hour), true
	}
	return time.Time{}, false
}

// mirrorEmpty is a mirror that was never filled.
func mirrorEmpty(int) (time.Time, bool) { return time.Time{}, false }

// dbAgent is a live agent of schema 1 that holds a DB built age ago.
func dbAgent(id, node string, age time.Duration) VulnDBAgentFacts {
	return VulnDBAgentFacts{AgentID: id, Node: node, DB: "present", Schema: 1, BuiltAt: vulnDBNow.Add(-age), State: "current"}
}

// noDBAgent is a live agent of schema 1 that holds no DB, in state.
func noDBAgent(id, node, state string) VulnDBAgentFacts {
	return VulnDBAgentFacts{AgentID: id, Node: node, DB: "absent", Schema: 1, State: state}
}

func behind(scanOn bool, mirror func(int) (time.Time, bool), agents ...VulnDBAgentFacts) []EnvWarning {
	return VulnDBBehindWarnings("env-1", "Home swarm", scanOn, agents, mirror, vulnDBNow)
}

// TestVulnDBBehindThresholdsAreInclusive pins the adjacency of the two thresholds, shared with vuln_db_stale: exactly 72 h
// raises the warning and exactly 168 h the error; a second less raises one level less (VDB-03).
func TestVulnDBBehindThresholdsAreInclusive(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		age  time.Duration
		want string
	}{
		{"72 h minus 1 s", VulnDBStaleAfter - time.Second, ""},
		{"72 h", VulnDBStaleAfter, SeverityWarning},
		{"168 h minus 1 s", VulnDBEscalateAfter - time.Second, SeverityWarning},
		{"168 h", VulnDBEscalateAfter, SeverityError},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			got := behind(true, mirrorBuilt, dbAgent("a1", "n1", c.age))
			if c.want == "" {
				if len(got) != 0 {
					t.Fatalf("got %+v, want nothing", got)
				}
				return
			}
			if len(got) != 1 || got[0].ID != WarnVulnDBBehind || got[0].Severity != c.want {
				t.Fatalf("got %+v, want one %s %s", got, WarnVulnDBBehind, c.want)
			}
		})
	}
}

// TestVulnDBBehindNeedsANewerMirrorBuild pins that an old DB is not "behind" when the mirror has nothing newer: the install-wide
// item covers a stale mirror (D-20).
func TestVulnDBBehindNeedsANewerMirrorBuild(t *testing.T) {
	t.Parallel()
	old := dbAgent("a1", "n1", 10*24*time.Hour)
	same := func(int) (time.Time, bool) { return old.BuiltAt, true }
	older := func(int) (time.Time, bool) { return old.BuiltAt.Add(-time.Hour), true }
	for name, m := range map[string]func(int) (time.Time, bool){"same build": same, "older build": older, "no build": mirrorEmpty} {
		if got := behind(true, m, old); len(got) != 0 {
			t.Errorf("%s: got %+v, want nothing", name, got)
		}
	}
}

// TestVulnDBBehindAbsentAgentNeedsAMirrorBuild pins D-20's absent case: an agent with no DB is behind when the mirror has a
// build of its schema to give it, with no age, and not while a transfer is queued or running or the mirror was never filled.
func TestVulnDBBehindAbsentAgentNeedsAMirrorBuild(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"failed", "retrying", ""} {
		got := behind(true, mirrorBuilt, noDBAgent("a1", "n1", state))
		if len(got) != 1 || got[0].Severity != SeverityWarning || got[0].DBState != "absent" || !got[0].DBBuiltAt.IsZero() ||
			got[0].Node != "n1" || got[0].AgentID != "a1" || got[0].Count != 1 {
			t.Errorf("state %q: got %+v, want one absent warning for n1 with no build time", state, got)
		}
	}
	for _, state := range []string{"queued", "syncing"} {
		if got := behind(true, mirrorBuilt, noDBAgent("a1", "n1", state)); len(got) != 0 {
			t.Errorf("state %q: got %+v, want nothing while a transfer is on its way", state, got)
		}
	}
	for _, state := range []string{"failed", "retrying", "", "queued"} {
		if got := behind(true, mirrorEmpty, noDBAgent("a1", "n1", state)); len(got) != 0 {
			t.Errorf("never filled, state %q: got %+v, want nothing: the install-wide item covers it", state, got)
		}
	}
}

// TestVulnDBBehindGroupsToTheWorstAgent pins that an environment gets one item, naming the oldest agent with its node and last
// sync error, counting every agent that raised, at the worst severity.
func TestVulnDBBehindGroupsToTheWorstAgent(t *testing.T) {
	t.Parallel()
	worst := dbAgent("a2", "n2", 200*time.Hour)
	worst.ErrorCode = "no_space"
	got := behind(true, mirrorBuilt, dbAgent("a1", "n1", 80*time.Hour), worst, dbAgent("a3", "n3", 100*time.Hour), dbAgent("a4", "n4", time.Hour))
	if len(got) != 1 {
		t.Fatalf("got %+v, want one item", got)
	}
	w := got[0]
	if w.Node != "n2" || w.AgentID != "a2" || w.Count != 3 || w.Severity != SeverityError || w.DBError != "no_space" ||
		!w.DBBuiltAt.Equal(worst.BuiltAt) || w.DBState != "" || w.EnvID != "env-1" || w.EnvName != "Home swarm" {
		t.Fatalf("got %+v, want n2/a2 counting 3 as an error with no_space", w)
	}

	// An absent agent counts with the dated ones, and a dated one is named before it.
	got = behind(true, mirrorBuilt, noDBAgent("a0", "n0", "failed"), dbAgent("a1", "n1", 80*time.Hour))
	if len(got) != 1 || got[0].Node != "n1" || got[0].Count != 2 || got[0].DBState != "" || got[0].Severity != SeverityWarning {
		t.Fatalf("got %+v, want n1 named with count 2", got)
	}

	// With only absent agents the first by node, then agent ID, is named.
	got = behind(true, mirrorBuilt, noDBAgent("b", "n2", "failed"), noDBAgent("z", "n1", "failed"), noDBAgent("a", "n1", "retrying"))
	if len(got) != 1 || got[0].Node != "n1" || got[0].AgentID != "a" || got[0].Count != 3 || got[0].DBState != "absent" {
		t.Fatalf("got %+v, want n1/a naming absent with count 3", got)
	}
}

// TestVulnDBBehindEmptyEdges pins what says nothing: a scan setting that is not on, no agents, an agent that does no DB sync and
// an agent whose DB is not known.
func TestVulnDBBehindEmptyEdges(t *testing.T) {
	t.Parallel()
	old := dbAgent("a1", "n1", 10*24*time.Hour)
	noSync := old
	noSync.Schema = 0
	unknown := old
	unknown.DB = "unknown"
	for name, got := range map[string][]EnvWarning{
		"scan setting not on": behind(false, mirrorBuilt, old),
		"no agents":           behind(true, mirrorBuilt),
		"no DB sync":          behind(true, mirrorBuilt, noSync),
		"DB unknown":          behind(true, mirrorBuilt, unknown),
		"no DB sync, absent":  behind(true, mirrorBuilt, VulnDBAgentFacts{AgentID: "a", Node: "n", DB: "absent"}),
	} {
		if len(got) != 0 {
			t.Errorf("%s: got %+v, want nothing", name, got)
		}
	}
}

// TestVulnDBBehindAgeIsFromTheBuildTime pins D-19: a DB with no build time has no age and cannot raise the item, and the age
// never reads as zero.
func TestVulnDBBehindAgeIsFromTheBuildTime(t *testing.T) {
	t.Parallel()
	a := dbAgent("a1", "n1", 0)
	a.BuiltAt = time.Time{}
	if got := behind(true, mirrorBuilt, a); len(got) != 0 {
		t.Fatalf("got %+v, want nothing for a DB with no build time", got)
	}
}
