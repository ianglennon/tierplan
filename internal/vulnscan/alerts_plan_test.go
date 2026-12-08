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
