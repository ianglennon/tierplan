// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"reflect"
	"testing"
	"time"
)

var alertT0 = time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

func ident(repo, vuln, pkg string) Identity {
	return Identity{Repository: repo, VulnID: vuln, Pkg: pkg}
}

func TestLedgerPlanFirstCrossing(t *testing.T) {
	t.Parallel()
	id := ident("docker.io/library/nginx", "CVE-2026-0001", "openssl")
	p := PlanLedger([]Counting{{Identity: id, Tenths: 98, Fixable: true}}, nil, Evidence{}, false, alertT0)
	want := []LedgerRow{{
		Identity: id, FirstCrossedAt: alertT0, LastCrossedAt: alertT0, Baseline: false, Active: true, Tenths: 98, Fixable: true,
	}}
	if !reflect.DeepEqual(p.Insert, want) {
		t.Fatalf("Insert = %+v, want %+v", p.Insert, want)
	}
	if len(p.Reactivate)+len(p.Refresh)+len(p.Deactivate) != 0 {
		t.Fatalf("plan = %+v, want inserts only", p)
	}
}

func activeRow(id Identity, tenths int, fixable bool, first, last time.Time) LedgerRow {
	return LedgerRow{Identity: id, FirstCrossedAt: first, LastCrossedAt: last, Active: true, Tenths: tenths, Fixable: fixable}
}

func TestLedgerPlanStayingActiveIsNotACrossing(t *testing.T) {
	t.Parallel()
	id := ident("r", "CVE-1", "p")
	first := alertT0.Add(-48 * time.Hour)
	last := alertT0.Add(-24 * time.Hour)
	row := activeRow(id, 80, false, first, last)

	p := PlanLedger([]Counting{{Identity: id, Tenths: 80}}, []LedgerRow{row}, Evidence{Complete: true}, false, alertT0)
	if !p.Empty() {
		t.Fatalf("a rescan of an active identity gave %+v, want an empty plan", p)
	}

	p = PlanLedger([]Counting{{Identity: id, Tenths: 95}}, []LedgerRow{row}, Evidence{Complete: true}, false, alertT0)
	want := []LedgerRow{activeRow(id, 95, false, first, last)}
	if !reflect.DeepEqual(p.Refresh, want) || len(p.Insert)+len(p.Reactivate)+len(p.Deactivate) != 0 {
		t.Fatalf("a higher score gave %+v, want one Refresh %+v keeping the old crossing time", p, want)
	}
}

func TestLedgerPlanReactivation(t *testing.T) {
	t.Parallel()
	id := ident("r", "CVE-1", "p")
	first := alertT0.Add(-72 * time.Hour)
	row := LedgerRow{Identity: id, FirstCrossedAt: first, LastCrossedAt: first, Baseline: true, Active: false, Tenths: 75}
	p := PlanLedger([]Counting{{Identity: id, Tenths: 91, Fixable: true}}, []LedgerRow{row}, Evidence{}, false, alertT0)
	want := []LedgerRow{{Identity: id, FirstCrossedAt: first, LastCrossedAt: alertT0, Baseline: false, Active: true, Tenths: 91, Fixable: true}}
	if !reflect.DeepEqual(p.Reactivate, want) || len(p.Insert) != 0 {
		t.Fatalf("Reactivate = %+v, want %+v (baseline false after the baseline closed)", p.Reactivate, want)
	}
}

func TestLedgerPlanDeactivateNeedsEvidence(t *testing.T) {
	t.Parallel()
	const R = "docker.io/library/app"
	cases := []struct {
		name  string
		repo  string
		ev    Evidence
		gone  bool
		leave string
	}{
		{"complete and evidenced", R, Evidence{Complete: true, Held: map[string]bool{R: true}, Evidenced: map[string]bool{R: true}}, true, ""},
		{"complete and not held", R, Evidence{Complete: true}, true, ""},
		{"complete, held, no usable result", R, Evidence{Complete: true, Held: map[string]bool{R: true}}, false, "a held image of R has no usable result"},
		{"incomplete and not held", R, Evidence{}, false, "a node may hold R"},
		{"incomplete and evidenced", R, Evidence{Held: map[string]bool{R: true}, Evidenced: map[string]bool{R: true}}, false, "an unreachable node may hold the vulnerable image"},
		{"unnamed, held, no usable result", "", Evidence{Complete: true, Held: map[string]bool{"": true}}, false, "an unnamed image has no usable result"},
		{"unnamed, evidenced", "", Evidence{Complete: true, Held: map[string]bool{"": true}, Evidenced: map[string]bool{"": true}}, true, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			id := ident(c.repo, "CVE-1", "p")
			row := activeRow(id, 80, false, alertT0.Add(-time.Hour), alertT0.Add(-time.Hour))
			p := PlanLedger(nil, []LedgerRow{row}, c.ev, false, alertT0)
			if c.gone {
				if !reflect.DeepEqual(p.Deactivate, []Identity{id}) {
					t.Fatalf("Deactivate = %+v, want %+v", p.Deactivate, id)
				}
				return
			}
			if !p.Empty() {
				t.Fatalf("plan = %+v, want it untouched (%s)", p, c.leave)
			}
		})
	}
}

func TestLedgerPlanBaseline(t *testing.T) {
	t.Parallel()
	counting := []Counting{
		{Identity: ident("a", "CVE-1", "p"), Tenths: 70},
		{Identity: ident("a", "CVE-2", "p"), Tenths: 80},
		{Identity: ident("b", "CVE-1", "p"), Tenths: 90},
	}
	p := PlanLedger(counting, nil, Evidence{}, true, alertT0)
	if len(p.Insert) != 3 {
		t.Fatalf("Insert = %d rows, want 3", len(p.Insert))
	}
	for _, r := range p.Insert {
		if !r.Baseline {
			t.Fatalf("row %+v written while baselining has Baseline false, want true", r)
		}
	}
}

func TestLedgerPlanMergesDuplicates(t *testing.T) {
	t.Parallel()
	id := ident("r", "CVE-1", "p")
	p := PlanLedger([]Counting{{Identity: id, Tenths: 70}, {Identity: id, Tenths: 98, Fixable: true}}, nil, Evidence{}, false, alertT0)
	if len(p.Insert) != 1 || p.Insert[0].Tenths != 98 || !p.Insert[0].Fixable {
		t.Fatalf("Insert = %+v, want one row with 98 and fixable", p.Insert)
	}
	// Order of the duplicates does not matter.
	p = PlanLedger([]Counting{{Identity: id, Tenths: 98}, {Identity: id, Tenths: 70, Fixable: true}}, nil, Evidence{}, false, alertT0)
	if len(p.Insert) != 1 || p.Insert[0].Tenths != 98 || !p.Insert[0].Fixable {
		t.Fatalf("Insert (reversed) = %+v, want one row with 98 and fixable", p.Insert)
	}
}

func TestLedgerPlanSorted(t *testing.T) {
	t.Parallel()
	ids := []Identity{ident("b", "CVE-2", "q"), ident("b", "CVE-1", "z"), ident("b", "CVE-1", "a"), ident("a", "CVE-9", "p")}
	want := []Identity{ident("a", "CVE-9", "p"), ident("b", "CVE-1", "a"), ident("b", "CVE-1", "z"), ident("b", "CVE-2", "q")}

	var counting []Counting
	var ledger []LedgerRow
	var gone []LedgerRow
	for _, id := range ids {
		counting = append(counting, Counting{Identity: id, Tenths: 70})
		ledger = append(ledger, LedgerRow{Identity: id, Tenths: 50, Active: false, FirstCrossedAt: alertT0, LastCrossedAt: alertT0})
		gone = append(gone, activeRow(id, 70, false, alertT0, alertT0))
	}
	idsOf := func(rows []LedgerRow) []Identity {
		var out []Identity
		for _, r := range rows {
			out = append(out, r.Identity)
		}
		return out
	}
	ins := PlanLedger(counting, nil, Evidence{}, false, alertT0)
	if got := idsOf(ins.Insert); !reflect.DeepEqual(got, want) {
		t.Fatalf("Insert order = %+v, want %+v", got, want)
	}
	re := PlanLedger(counting, ledger, Evidence{}, false, alertT0)
	if got := idsOf(re.Reactivate); !reflect.DeepEqual(got, want) {
		t.Fatalf("Reactivate order = %+v, want %+v", got, want)
	}
	for i := range gone {
		gone[i].Tenths = 10
	}
	rf := PlanLedger(counting, gone, Evidence{}, false, alertT0)
	if got := idsOf(rf.Refresh); !reflect.DeepEqual(got, want) {
		t.Fatalf("Refresh order = %+v, want %+v", got, want)
	}
	de := PlanLedger(nil, gone, Evidence{Complete: true}, false, alertT0)
	if !reflect.DeepEqual(de.Deactivate, want) {
		t.Fatalf("Deactivate order = %+v, want %+v", de.Deactivate, want)
	}
}

func TestLedgerPlanEmpty(t *testing.T) {
	t.Parallel()
	if p := PlanLedger(nil, nil, Evidence{Complete: true}, false, alertT0); !p.Empty() {
		t.Fatalf("plan = %+v, want empty", p)
	}
}
