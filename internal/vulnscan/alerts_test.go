// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// reconFix is a Reconciler over the package rig: the environments scan, the clock is the rig's testClock and the loop is
// not running.
type reconFix struct {
	*rig
	as  AlertStore
	rec *Reconciler
	// firstPass records the environments FirstPass was asked for.
	firstPass []string
}

func newReconFix(t *testing.T, envIDs ...string) *reconFix {
	t.Helper()
	r := newRig(t, envIDs...)
	for _, env := range envIDs {
		r.setPolicy(env, Overrides{Enabled: ptr(true)})
	}
	f := &reconFix{rig: r, as: AlertStore{Q: r.ps.Q, W: r.ps.W}}
	f.rec = &Reconciler{
		Viewer: r.viewer(), Store: &f.as, Policy: r.cache, Clock: r.clk,
		FirstPass: func(env string) { f.firstPass = append(f.firstPass, env) },
	}
	return f
}

// closeBaseline gives env a marker that has already closed its baseline, as an environment that has been scanning for a
// while has.
func (f *reconFix) closeBaseline(env string) {
	f.t.Helper()
	ctx := testsupport.Context(f.t)
	if _, err := f.as.EnsureMarker(ctx, env, f.clk.Now().Add(-48*time.Hour)); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.as.CloseBaseline(ctx, env, f.clk.Now().Add(-47*time.Hour), envs.VulnBaselineCounts{}); err != nil {
		f.t.Fatal(err)
	}
}

// reconcile runs one reconcile of env and fails the test on an error.
func (f *reconFix) reconcile(env string, passComplete bool) {
	f.t.Helper()
	if err := f.rec.ReconcileEnv(testsupport.Context(f.t), env, passComplete); err != nil {
		f.t.Fatalf("ReconcileEnv(%q, %v) = %v", env, passComplete, err)
	}
}

func (f *reconFix) ledger(env string) []LedgerRow {
	f.t.Helper()
	rows, err := f.as.Ledger(testsupport.Context(f.t), env)
	if err != nil {
		f.t.Fatal(err)
	}
	return rows
}

// bell is what the bell reads for env now, over its 7 days.
func (f *reconFix) bell(env string) envs.VulnFindingFacts {
	f.t.Helper()
	facts, err := f.as.BellFacts(testsupport.Context(f.t), f.clk.Now().Add(-7*24*time.Hour))
	if err != nil {
		f.t.Fatal(err)
	}
	return facts[env]
}

func TestAlertReconcileRaisesACrossing(t *testing.T) {
	f := newReconFix(t, "e1")
	f.closeBaseline("e1")
	f.holdScanned("e1", storeKey(1), []string{"nginx:1.27"}, scoredFinding("CVE-2026-0001", "CRITICAL", 9.8, "3.0.2"))

	f.reconcile("e1", false)

	want := Identity{Repository: "docker.io/library/nginx", VulnID: "CVE-2026-0001", Pkg: "openssl"}
	rows := f.ledger("e1")
	if len(rows) != 1 || rows[0].Identity != want || !rows[0].Active || rows[0].Baseline || rows[0].Tenths != 98 || !rows[0].Fixable ||
		!rows[0].LastCrossedAt.Equal(f.clk.Now()) {
		t.Fatalf("ledger = %+v, want one active non-baseline identity %+v crossed now", rows, want)
	}
	nw := f.bell("e1").New
	if len(nw) != 1 || nw[0].Repository != want.Repository || nw[0].VulnID != want.VulnID || nw[0].Pkg != want.Pkg || nw[0].Tenths != 98 {
		t.Fatalf("bell New = %+v, want the identity", nw)
	}
}
