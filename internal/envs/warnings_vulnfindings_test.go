// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package envs

import (
	"reflect"
	"strings"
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

func TestVulnFindingsWindowIsSevenDays(t *testing.T) {
	t.Parallel()
	if got := findingsOf(VulnFindingFacts{New: []VulnFindingIdentity{crossed("r", "CVE-1", 90, true, VulnFindingsWindow-time.Nanosecond)}}); len(got) != 1 {
		t.Errorf("7d minus 1ns: items = %d, want 1", len(got))
	}
	if got := findingsOf(VulnFindingFacts{New: []VulnFindingIdentity{crossed("r", "CVE-1", 90, true, VulnFindingsWindow)}}); len(got) != 0 {
		t.Errorf("exactly 7d: items = %d, want 0: %+v", len(got), got)
	}
}

// repos is n repositories r1..rn, each with one identity: the score of ri is 10*i and its ID CVE-i; the crossing of ri is i hours ago.
func repos(n int) []VulnFindingIdentity {
	var ids []VulnFindingIdentity
	for i := 1; i <= n; i++ {
		ids = append(ids, crossed("r"+string(rune('0'+i)), "CVE-"+string(rune('0'+i)), 10*i, i%2 == 0, time.Duration(i)*time.Hour))
	}
	return ids
}

func TestVulnFindingsCollapseAboveFive(t *testing.T) {
	t.Parallel()
	five := findingsOf(VulnFindingFacts{New: repos(5)})
	if len(five) != 5 {
		t.Fatalf("five repositories: items = %d, want 5", len(five))
	}
	for i, w := range five {
		if w.Vuln.Repository != "r"+string(rune('1'+i)) || w.Vuln.Repositories != 1 {
			t.Errorf("item %d = %+v, want one item per repository in order", i, w.Vuln)
		}
	}
	six := findingsOf(VulnFindingFacts{New: repos(6)})
	if len(six) != 1 {
		t.Fatalf("six repositories: items = %d, want 1", len(six))
	}
	w := six[0]
	want := &VulnFindingsWarning{Repositories: 6, New: 6, NoFix: 3, WorstTenths: 60, VulnIDs: []string{"CVE-6", "CVE-5", "CVE-4"}}
	if !reflect.DeepEqual(w.Vuln, want) {
		t.Errorf("Vuln = %+v, want %+v", w.Vuln, want)
	}
	if w.Vuln.Repository != "" || w.ID != WarnVulnFindingsNew || w.Count != 6 {
		t.Errorf("collapsed item = %+v", w)
	}
	if !w.Since.Equal(findingsNow.Add(-time.Hour)) {
		t.Errorf("Since = %v, want the latest crossing", w.Since)
	}
}

func TestVulnFindingsMutedRepositoryIsLeftOut(t *testing.T) {
	t.Parallel()
	a := crossed("docker.io/library/nginx", "CVE-1", 90, true, time.Hour)
	b := crossed("docker.io/library/redis", "CVE-2", 50, true, time.Hour)
	got := findingsOf(VulnFindingFacts{New: []VulnFindingIdentity{a, b}, Muted: map[string]bool{"docker.io/library/nginx": true}})
	if len(got) != 1 || got[0].Vuln.Repository != "docker.io/library/redis" {
		t.Fatalf("items = %+v, want only redis", got)
	}
	// Six repositories of which one is muted are five items, not a collapse.
	got = findingsOf(VulnFindingFacts{New: repos(6), Muted: map[string]bool{"r3": true}})
	if len(got) != 5 {
		t.Fatalf("items = %d, want 5", len(got))
	}
	for _, w := range got {
		if w.Vuln.Repository == "r3" || w.Vuln.Repositories != 1 {
			t.Errorf("item = %+v", w.Vuln)
		}
	}
}

func TestVulnFindingsGroupsAndOrdersIDs(t *testing.T) {
	t.Parallel()
	// D-20: one CVE in two packages is two identities and one listed ID.
	a := crossed("r", "CVE-2026-0001", 98, true, time.Hour)
	a.Pkg = "openssl"
	b := crossed("r", "CVE-2026-0001", 98, false, 2*time.Hour)
	b.Pkg = "libssl3"
	got := findingsOf(VulnFindingFacts{New: []VulnFindingIdentity{a, b}})
	if len(got) != 1 {
		t.Fatalf("items = %d, want 1", len(got))
	}
	want := &VulnFindingsWarning{Repository: "r", Repositories: 1, New: 2, NoFix: 1, WorstTenths: 98, VulnIDs: []string{"CVE-2026-0001"}}
	if !reflect.DeepEqual(got[0].Vuln, want) || got[0].Count != 2 {
		t.Errorf("item = %+v, Vuln = %+v, want %+v", got[0], got[0].Vuln, want)
	}

	// Four IDs: the three highest, ties by ID ascending.
	got = findingsOf(VulnFindingFacts{New: []VulnFindingIdentity{
		crossed("r", "CVE-D", 70, true, time.Hour),
		crossed("r", "CVE-C", 70, true, time.Hour),
		crossed("r", "CVE-B", 70, true, time.Hour),
		crossed("r", "CVE-A", 40, true, time.Hour),
	}})
	if ids := got[0].Vuln.VulnIDs; !reflect.DeepEqual(ids, []string{"CVE-B", "CVE-C", "CVE-D"}) {
		t.Errorf("VulnIDs = %v", ids)
	}
	if got[0].Vuln.New != 4 {
		t.Errorf("New = %d, want 4", got[0].Vuln.New)
	}
}

func TestVulnFindingsBaselineItem(t *testing.T) {
	t.Parallel()
	counts := VulnBaselineCounts{Critical: 2, High: 5, Medium: 7, Low: 11, Images: 9}
	at := func(age time.Duration, c VulnBaselineCounts) []EnvWarning {
		return findingsOf(VulnFindingFacts{BaselinedAt: findingsNow.Add(-age), Baseline: c})
	}
	got := at(time.Hour, counts)
	if len(got) != 1 {
		t.Fatalf("items = %d, want 1", len(got))
	}
	w := got[0]
	if w.ID != WarnVulnFindingsBaseline || w.Severity != SeverityWarning || w.EnvID != "env-1" || w.EnvName != "Home swarm" || !w.Since.Equal(findingsNow.Add(-time.Hour)) {
		t.Errorf("item = %+v", w)
	}
	if w.Vuln == nil || w.Vuln.Baseline != counts {
		t.Errorf("Vuln = %+v, want the baseline counts", w.Vuln)
	}
	if got := at(VulnFindingsWindow-time.Nanosecond, counts); len(got) != 1 {
		t.Errorf("7d minus 1ns: items = %d, want 1", len(got))
	}
	if got := at(VulnFindingsWindow, counts); len(got) != 0 {
		t.Errorf("exactly 7d: items = %d, want 0", len(got))
	}
	if got := at(time.Hour, VulnBaselineCounts{Images: 4}); len(got) != 0 {
		t.Errorf("all-zero counts: items = %d, want 0", len(got))
	}
	if got := findingsOf(VulnFindingFacts{Baseline: counts}); len(got) != 0 {
		t.Errorf("zero BaselinedAt: items = %d, want 0", len(got))
	}
}

func TestVulnFindingsBellCarriesNoReason(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("é", 400)
	repo := long[:200] + "\x00\x1b" + long[200:]
	id := strings.Repeat("V", 200)
	got := findingsOf(VulnFindingFacts{New: []VulnFindingIdentity{crossed(repo, id, 80, true, time.Hour)}})
	if len(got) != 1 {
		t.Fatalf("items = %d, want 1", len(got))
	}
	w := got[0]
	if n := len([]rune(w.Vuln.Repository)); n != 255 {
		t.Errorf("repository = %d runes, want 255", n)
	}
	if strings.ContainsAny(w.Vuln.Repository, "\x00\x1b") {
		t.Error("repository still holds a control rune")
	}
	if n := len(w.Vuln.VulnIDs[0]); n != 128 {
		t.Errorf("ID = %d chars, want 128", n)
	}
	if w.Reason != "" || w.ReasonDetail != "" || w.LatestError != "" {
		t.Errorf("item carries free text: Reason %q ReasonDetail %q LatestError %q", w.Reason, w.ReasonDetail, w.LatestError)
	}
	// The package never reaches an item.
	if strings.Contains(w.Service+w.Node+w.Container+w.Example, "pkg") {
		t.Error("the package reached the item")
	}
}

func TestVulnFindingsEmptyFacts(t *testing.T) {
	t.Parallel()
	if got := findingsOf(VulnFindingFacts{}); got != nil {
		t.Errorf("items = %+v, want nil", got)
	}
}

func TestVulnFindingsSortTieBreaksByRepository(t *testing.T) {
	t.Parallel()
	a := EnvWarning{ID: WarnVulnFindingsNew, EnvID: "e", Since: findingsNow, Vuln: &VulnFindingsWarning{Repository: "b"}}
	b := EnvWarning{ID: WarnVulnFindingsNew, EnvID: "e", Since: findingsNow, Vuln: &VulnFindingsWarning{Repository: "a"}}
	out := []EnvWarning{a, b}
	SortWarnings(out)
	if out[0].Vuln.Repository != "a" {
		t.Errorf("order = %s, %s, want a first", out[0].Vuln.Repository, out[1].Vuln.Repository)
	}
}
