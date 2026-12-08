// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package envs

import (
	"reflect"
	"testing"
	"time"
)

// The findings items of the bell (Phase 33, VPOL-02, D-16): a pure function of the ledger's facts, the mutes and the clock.

var findingsNow = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

// crossed is an identity of repo that crossed age ago, fixable or not.
func crossed(repo, vuln string, tenths int, fixable bool, age time.Duration) VulnFindingIdentity {
	return VulnFindingIdentity{Repository: repo, VulnID: vuln, Pkg: "pkg", Tenths: tenths, Fixable: fixable, LastCrossedAt: findingsNow.Add(-age)}
}

func findingsOf(facts VulnFindingFacts) []EnvWarning {
	return VulnFindingsWarnings("env-1", "Home swarm", facts, findingsNow)
}

func TestVulnFindingsNewItem(t *testing.T) {
	t.Parallel()
	got := findingsOf(VulnFindingFacts{New: []VulnFindingIdentity{crossed("docker.io/library/nginx", "CVE-2026-0001", 98, false, time.Hour)}})
	if len(got) != 1 {
		t.Fatalf("items = %d, want 1: %+v", len(got), got)
	}
	w := got[0]
	if w.ID != WarnVulnFindingsNew || w.Severity != SeverityWarning || w.EnvID != "env-1" || w.EnvName != "Home swarm" || w.Count != 1 {
		t.Errorf("item = %+v", w)
	}
	if !w.Since.Equal(findingsNow.Add(-time.Hour)) {
		t.Errorf("Since = %v, want the crossing time", w.Since)
	}
	want := &VulnFindingsWarning{Repository: "docker.io/library/nginx", Repositories: 1, New: 1, NoFix: 1, WorstTenths: 98, VulnIDs: []string{"CVE-2026-0001"}}
	if !reflect.DeepEqual(w.Vuln, want) {
		t.Errorf("Vuln = %+v, want %+v", w.Vuln, want)
	}
}
