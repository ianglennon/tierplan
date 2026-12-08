// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// bellNew is the identities env's bell would list now, with the rules of the moment applied and over the bell's 7 days.
func (f *reconFix) bellNew(env string) []envs.VulnFindingIdentity {
	f.t.Helper()
	facts, err := f.rec.BellFacts(testsupport.Context(f.t), f.clk.Now().Add(-7*24*time.Hour))
	if err != nil {
		f.t.Fatal(err)
	}
	return facts[env].New
}

func TestBellFactsIgnoreAppliesAtOnce(t *testing.T) {
	f := newReconFix(t, "e1")
	f.closeBaseline("e1")
	f.hold("e1", storeKey(1), "nginx:1.27", findCrit98)
	f.reconcile("e1", false)
	if got := f.bellNew("e1"); len(got) != 1 || got[0].VulnID != crit98 {
		t.Fatalf("before the ignore the bell lists %+v, want the identity", got)
	}

	expiry := f.clk.Now().Add(time.Hour)
	f.createIgnore(IgnoreInput{VulnID: crit98, Repository: "docker.io/library/nginx", EnvID: "e1", ExpiresAt: expiry})
	if got := f.bellNew("e1"); len(got) != 0 {
		t.Fatalf("after the ignore, with no reconcile, the bell lists %+v, want nothing", got)
	}
	if row := f.onlyRow("e1"); !row.Active {
		t.Fatalf("ledger row = %+v, want it still active", row)
	}

	f.clk.Advance(time.Hour)
	if got := f.bellNew("e1"); len(got) != 1 {
		t.Fatalf("at the ignore's expiry the bell lists %+v, want the identity again", got)
	}
}
