// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/proto/scanwire"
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

const (
	crit98 = "CVE-2026-0001"
	crit91 = "CVE-2026-0002"
	high75 = "CVE-2026-0003"
)

var (
	findCrit98 = scoredFinding(crit98, "CRITICAL", 9.8, "3.0.2")
	findCrit91 = scoredFinding(crit91, "CRITICAL", 9.1, "")
	findHigh75 = scoredFinding(high75, "HIGH", 7.5, "")
	findLow31  = scoredFinding("CVE-2026-0004", "LOW", 3.1, "")
)

// agentOf is the agent holdScanned gives the holder of k in env.
func holderAgent(env string, k Key) string { return "agent-" + env + "-" + k.Digest[len(k.Digest)-4:] }

// resave stores a result of k again, as a later scan does, produced by the agent that holds it.
func (f *reconFix) resave(env string, k Key, at time.Time, fs ...scanwire.Finding) {
	f.t.Helper()
	in := saveInput(k, ScopeShared, at, fs...)
	in.Source.AgentID = holderAgent(env, k)
	if err := f.store.Save(testsupport.Context(f.t), in); err != nil {
		f.t.Fatal(err)
	}
}

// insertUpgradeMarker writes the marker migration 00052 writes for an environment that was already scanning.
func (f *reconFix) insertUpgradeMarker(env string) {
	f.t.Helper()
	if _, err := f.as.W.Exec(`INSERT INTO vuln_alert_env (env_id, upgrade) VALUES (?, 1)`, env); err != nil {
		f.t.Fatal(err)
	}
}

func (f *reconFix) marker(env string) AlertMarker {
	f.t.Helper()
	m, ok, err := f.as.Marker(testsupport.Context(f.t), env)
	if err != nil || !ok {
		f.t.Fatalf("Marker(%q) = ok %v, err %v, want a marker", env, ok, err)
	}
	return m
}

// onlyRow is the one ledger row of env.
func (f *reconFix) onlyRow(env string) LedgerRow {
	f.t.Helper()
	rows := f.ledger(env)
	if len(rows) != 1 {
		f.t.Fatalf("ledger of %q = %+v, want one row", env, rows)
	}
	return rows[0]
}

func (f *reconFix) hold(env string, k Key, name string, fs ...scanwire.Finding) {
	f.t.Helper()
	f.holdScanned(env, k, []string{name}, fs...)
}

func TestAlertRescanRaisesNothing(t *testing.T) {
	f := newReconFix(t, "e1")
	f.closeBaseline("e1")
	k := storeKey(1)
	f.hold("e1", k, "nginx:1.27", findCrit98)
	t0 := f.clk.Now()
	f.reconcile("e1", false)

	f.clk.Advance(time.Hour)
	f.resave("e1", k, f.clk.Now(), findCrit98)
	f.reconcile("e1", false)

	if row := f.onlyRow("e1"); !row.Active || !row.LastCrossedAt.Equal(t0) || !row.FirstCrossedAt.Equal(t0) {
		t.Fatalf("after a rescan the row = %+v, want it active and crossed at %v only", row, t0)
	}
}

func TestAlertNewDBRaisesNothing(t *testing.T) {
	f := newReconFix(t, "e1")
	f.closeBaseline("e1")
	k := storeKey(1)
	f.hold("e1", k, "nginx:1.27", scoredFinding(crit98, "CRITICAL", 9.8, "3.0.2"))
	t0 := f.clk.Now()
	f.reconcile("e1", false)

	// A re-match against a newer DB moves the score to 9.9.
	f.clk.Advance(time.Hour)
	in := saveInput(k, ScopeShared, f.clk.Now(), scoredFinding(crit98, "CRITICAL", 9.9, "3.0.2"))
	in.Via, in.KeepInventory, in.DBBuiltAt = ViaRematch, true, t0
	in.Source.AgentID = holderAgent("e1", k)
	if err := f.store.Save(testsupport.Context(t), in); err != nil {
		t.Fatal(err)
	}
	f.reconcile("e1", false)

	if row := f.onlyRow("e1"); !row.Active || row.Tenths != 99 || !row.LastCrossedAt.Equal(t0) {
		t.Fatalf("after a re-match the row = %+v, want tenths 99 and still crossed at %v", row, t0)
	}
}

func TestAlertSecondNodeRaisesNothing(t *testing.T) {
	f := newReconFix(t, "e1")
	f.closeBaseline("e1")
	k := storeKey(1)
	f.hold("e1", k, "nginx:1.27", findCrit98)
	t0 := f.clk.Now()
	f.reconcile("e1", false)

	f.clk.Advance(time.Hour)
	f.addNamed("e1", "agent-second", k, "nginx:1.27")
	f.reconcile("e1", false)

	if row := f.onlyRow("e1"); !row.Active || !row.LastCrossedAt.Equal(t0) {
		t.Fatalf("with a second holder the row = %+v, want it untouched, crossed at %v", row, t0)
	}
}

func TestAlertDegradedDeactivatesNothing(t *testing.T) {
	f := newReconFix(t, "e1", "e2")
	f.closeBaseline("e1")
	k := storeKey(1)
	f.hold("e1", k, "nginx:1.27", findCrit98)
	t0 := f.clk.Now()
	f.reconcile("e1", false)
	stays := func(why string) {
		t.Helper()
		if row := f.onlyRow("e1"); !row.Active || !row.LastCrossedAt.Equal(t0) {
			t.Fatalf("%s: row = %+v, want it active and crossed at %v", why, row, t0)
		}
	}

	// The only holder is missing from an incomplete holder set.
	f.holders.set("e1")
	f.holders.markIncomplete("e1", true)
	f.clk.Advance(time.Hour)
	f.reconcile("e1", false)
	stays("with the holder missing and the set incomplete")

	// Another image of the repository whose result is missing, on a complete set and on an incomplete one.
	f.addNamed("e1", "agent-new", storeKey(2), "nginx:1.28")
	f.reconcile("e1", false)
	stays("with a held image of the repository that has no result, the set incomplete")
	f.holders.markIncomplete("e1", false)
	f.reconcile("e1", false)
	stays("with a held image of the repository that has no result, the set complete")

	// A snapshot error writes nothing, not even the marker of an environment that has none.
	f.holders.mu.Lock()
	f.holders.errs["e1"], f.holders.errs["e2"] = errBoom, errBoom
	f.holders.mu.Unlock()
	if err := f.rec.ReconcileEnv(testsupport.Context(t), "e1", true); err == nil {
		t.Fatal("ReconcileEnv with a failing snapshot = nil, want the error")
	}
	if err := f.rec.ReconcileEnv(testsupport.Context(t), "e2", true); err == nil {
		t.Fatal("ReconcileEnv of e2 with a failing snapshot = nil, want the error")
	}
	stays("after a failed snapshot")
	if _, ok, err := f.as.Marker(testsupport.Context(t), "e2"); err != nil || ok {
		t.Fatalf("Marker(e2) after a failed snapshot = ok %v, err %v, want none", ok, err)
	}
}

func TestAlertDegradedFixedHolderDeactivatesNothing(t *testing.T) {
	f := newReconFix(t, "e1")
	f.closeBaseline("e1")
	vulnerable, fixed := storeKey(1), storeKey(2)
	f.hold("e1", vulnerable, "nginx:1.27", findCrit98) // node B
	nodeB := f.holdersOf("e1")
	t0 := f.clk.Now()
	f.reconcile("e1", false)

	// Node B stops answering and node A holds the fixed image, whose result is usable and has no such finding.
	f.holders.set("e1")
	f.hold("e1", fixed, "nginx:1.28", findLow31)
	f.holders.markIncomplete("e1", true)
	f.clk.Advance(time.Hour)
	f.reconcile("e1", false)
	if row := f.onlyRow("e1"); !row.Active || !row.LastCrossedAt.Equal(t0) {
		t.Fatalf("with a fixed holder visible and the set incomplete the row = %+v, want it active, crossed at %v", row, t0)
	}

	// Node B answers again with the vulnerable image: no second raise.
	f.holders.set("e1", append(f.holdersOf("e1"), nodeB...)...)
	f.holders.markIncomplete("e1", false)
	f.clk.Advance(time.Hour)
	f.reconcile("e1", false)
	if row := f.onlyRow("e1"); !row.Active || !row.LastCrossedAt.Equal(t0) {
		t.Fatalf("after node B returned the row = %+v, want it active, crossed at %v", row, t0)
	}
	facts, err := f.as.BellFacts(testsupport.Context(t), t0.Add(time.Nanosecond))
	if err != nil || len(facts["e1"].New) != 0 {
		t.Fatalf("BellFacts(t0+1ns) = %+v, %v, want nothing for e1", facts["e1"], err)
	}
}

func TestAlertUnnamedImageEvidence(t *testing.T) {
	f := newReconFix(t, "e1")
	f.closeBaseline("e1")
	k := storeKey(1)
	f.holdScanned("e1", k, nil, findCrit98)
	t0 := f.clk.Now()
	f.reconcile("e1", false)
	if row := f.onlyRow("e1"); row.Repository != "" || !row.Active || row.Baseline {
		t.Fatalf("row = %+v, want an active crossing under the repository \"\"", row)
	}

	// The source of the result is revoked, so the image is held but not usable: the identity stays.
	if _, err := f.store.MarkSourceRevoked(testsupport.Context(t), []string{holderAgent("e1", k)}); err != nil {
		t.Fatal(err)
	}
	f.clk.Advance(time.Hour)
	f.reconcile("e1", false)
	if row := f.onlyRow("e1"); !row.Active || !row.LastCrossedAt.Equal(t0) {
		t.Fatalf("with the result's source revoked the row = %+v, want it active, crossed at %v", row, t0)
	}

	// The image is no longer held at all, on a complete holder set: the identity goes.
	f.holders.set("e1")
	f.reconcile("e1", false)
	if row := f.onlyRow("e1"); row.Active {
		t.Fatalf("with the image gone the row = %+v, want it inactive", row)
	}
}

func TestAlertFixedThenBackRaisesAgain(t *testing.T) {
	f := newReconFix(t, "e1")
	f.closeBaseline("e1")
	old, fixed := storeKey(1), storeKey(2)
	f.hold("e1", old, "nginx:1.27", findCrit98)
	oldHolder := f.holdersOf("e1")
	f.reconcile("e1", false)

	f.holders.set("e1")
	f.hold("e1", fixed, "nginx:1.28", findLow31)
	f.clk.Advance(time.Hour)
	f.reconcile("e1", false)
	if row := f.onlyRow("e1"); row.Active {
		t.Fatalf("with a fixed image rolled out the row = %+v, want it inactive", row)
	}

	f.holders.set("e1", oldHolder...)
	f.clk.Advance(time.Hour)
	back := f.clk.Now()
	f.reconcile("e1", false)
	row := f.onlyRow("e1")
	if !row.Active || row.Baseline || !row.LastCrossedAt.Equal(back) {
		t.Fatalf("with the old image back the row = %+v, want it active and crossed again at %v", row, back)
	}
	if nw := f.bell("e1").New; len(nw) != 1 {
		t.Fatalf("bell New = %+v, want the identity again", nw)
	}
}

// setUsed marks every holder of env used or not, as containers starting on or leaving its images do.
func (f *reconFix) setUsed(env string, used bool) {
	f.t.Helper()
	hs := f.holdersOf(env)
	for i := range hs {
		hs[i].Used = used
	}
	f.holders.set(env, hs...)
}

// An image no container uses counts toward nothing (D-24): its findings raise when a container starts using it, and an
// identity it alone still carries goes inactive when its last container goes.
func TestAlertUnusedImageCountsOnlyWhenUsed(t *testing.T) {
	f := newReconFix(t, "e1")
	f.closeBaseline("e1")
	f.holdScanned("e1", storeKey(1), []string{"nginx:1.27"}, findCrit98)
	f.setUsed("e1", false)

	f.reconcile("e1", false)
	if rows := f.ledger("e1"); len(rows) != 0 {
		t.Fatalf("an unused image left the ledger %+v, want it empty", rows)
	}
	if nw := f.bell("e1").New; len(nw) != 0 {
		t.Fatalf("bell New = %+v for an unused image, want nothing", nw)
	}

	f.setUsed("e1", true)
	f.clk.Advance(time.Hour)
	used := f.clk.Now()
	f.reconcile("e1", false)
	if row := f.onlyRow("e1"); !row.Active || row.Baseline || !row.LastCrossedAt.Equal(used) {
		t.Fatalf("once used the row = %+v, want it active and crossed at %v", row, used)
	}

	f.setUsed("e1", false)
	f.clk.Advance(time.Hour)
	f.reconcile("e1", false)
	if row := f.onlyRow("e1"); row.Active {
		t.Fatalf("with its last container gone the row = %+v, want it inactive", row)
	}
}

// An unused image with no result left behind by a roll-out is evidence enough: it counts toward nothing, so it does not
// keep the identities of its repository active.
func TestAlertUnusedUnscannedImageDoesNotHoldIdentities(t *testing.T) {
	f := newReconFix(t, "e1")
	f.closeBaseline("e1")
	f.holdScanned("e1", storeKey(1), []string{"nginx:1.27"}, findCrit98)
	f.reconcile("e1", false)
	if row := f.onlyRow("e1"); !row.Active {
		t.Fatalf("row = %+v, want it active", row)
	}

	f.holders.set("e1")
	h := f.addNamed("e1", "agent-new", storeKey(2), "nginx:1.28")
	h.Used = false
	f.holders.set("e1", h)
	f.clk.Advance(time.Hour)
	f.reconcile("e1", false)
	if row := f.onlyRow("e1"); row.Active {
		t.Fatalf("with only an unused, unscanned nginx left the row = %+v, want it inactive", row)
	}
}

func TestAlertIgnoreAndThresholdFollow(t *testing.T) {
	f := newReconFix(t, "e1")
	f.closeBaseline("e1")
	f.hold("e1", storeKey(1), "nginx:1.27", findCrit98)
	f.reconcile("e1", false)

	expiry := f.clk.Now().Add(time.Hour)
	f.createIgnore(IgnoreInput{VulnID: crit98, EnvID: "e1", ExpiresAt: expiry})
	f.reconcile("e1", false)
	if row := f.onlyRow("e1"); row.Active {
		t.Fatalf("with an ignore the row = %+v, want it inactive", row)
	}

	f.clk.Advance(time.Hour) // now == expiry: the ignore no longer applies
	f.reconcile("e1", false)
	if row := f.onlyRow("e1"); !row.Active || !row.LastCrossedAt.Equal(expiry) {
		t.Fatalf("with the ignore expired the row = %+v, want it active and crossed again at %v", row, expiry)
	}

	// A raised notify threshold stops it counting, and lowering it again raises it.
	f.setPolicy("e1", Overrides{Enabled: ptr(true), NotifyMin: ptr(99)})
	f.reconcile("e1", false)
	if row := f.onlyRow("e1"); row.Active {
		t.Fatalf("with NotifyMin 99 the row = %+v, want it inactive", row)
	}
	f.clk.Advance(time.Hour)
	f.setPolicy("e1", Overrides{Enabled: ptr(true)})
	f.reconcile("e1", false)
	back := f.clk.Now()
	if row := f.onlyRow("e1"); !row.Active || !row.LastCrossedAt.Equal(back) {
		t.Fatalf("with NotifyMin back to the default the row = %+v, want it active, crossed at %v", row, back)
	}

	// With the holder set incomplete an ignore deactivates nothing.
	f.holders.markIncomplete("e1", true)
	f.createIgnore(IgnoreInput{VulnID: crit98, Pkg: "openssl", EnvID: "e1"})
	f.clk.Advance(time.Hour)
	f.reconcile("e1", false)
	if row := f.onlyRow("e1"); !row.Active || !row.LastCrossedAt.Equal(back) {
		t.Fatalf("with an ignore and an incomplete holder set the row = %+v, want it active, crossed at %v", row, back)
	}
}

// baselineRig holds two scanned images: nginx with a 9.8 and a 7.5 finding, redis with a 9.1 one.
func (f *reconFix) baselineRig() {
	f.hold("e1", storeKey(1), "nginx:1.27", findCrit98, findHigh75)
	f.hold("e1", storeKey(2), "redis:7", findCrit91)
}

func TestBaselineSilentWithOneSummary(t *testing.T) {
	f := newReconFix(t, "e1")
	f.baselineRig()

	f.reconcile("e1", false)
	rows := f.ledger("e1")
	if len(rows) != 3 || slices.ContainsFunc(rows, func(r LedgerRow) bool { return !r.Baseline || !r.Active }) {
		t.Fatalf("ledger = %+v, want three active baseline rows", rows)
	}
	if nw := f.bell("e1").New; len(nw) != 0 {
		t.Fatalf("bell New = %+v during the baseline, want nothing", nw)
	}
	if m := f.marker("e1"); !m.BaselinedAt.IsZero() {
		t.Fatalf("marker = %+v after a reconcile that was no pass end, want it baselining", m)
	}

	f.reconcile("e1", true)
	m := f.marker("e1")
	want := envs.VulnBaselineCounts{Critical: 2, High: 1, Images: 2}
	if !m.BaselinedAt.Equal(f.clk.Now()) || m.Baseline != want {
		t.Fatalf("marker = %+v, want the baseline closed now with %+v", m, want)
	}
	if facts := f.bell("e1"); len(facts.New) != 0 || facts.Baseline != want || !facts.BaselinedAt.Equal(f.clk.Now()) {
		t.Fatalf("bell = %+v, want one baseline summary and no new items", facts)
	}
}

func TestBaselineClosesWithUnreachableNode(t *testing.T) {
	f := newReconFix(t, "e1")
	f.holders.markIncomplete("e1", true) // a node that never answers
	f.hold("e1", storeKey(1), "redis:7", findCrit91)

	f.reconcile("e1", true)
	if m, want := f.marker("e1"), (envs.VulnBaselineCounts{Critical: 1, Images: 1}); m.BaselinedAt.IsZero() || m.Baseline != want {
		t.Fatalf("marker = %+v, want the baseline closed with %+v although the holder set is incomplete", m, want)
	}

	f.clk.Advance(time.Hour)
	f.hold("e1", storeKey(2), "nginx:1.27", findCrit98)
	f.reconcile("e1", false)
	var nginx *LedgerRow
	for _, r := range f.ledger("e1") {
		if r.Repository == "docker.io/library/nginx" {
			nginx = &r
		}
	}
	if nginx == nil || nginx.Baseline || !nginx.Active {
		t.Fatalf("nginx row = %+v, want an active non-baseline crossing", nginx)
	}
	if nw := f.bell("e1").New; len(nw) != 1 || nw[0].Repository != "docker.io/library/nginx" {
		t.Fatalf("bell New = %+v, want the nginx identity", nw)
	}
}

func TestBaselineUnreachableNodeReturnRaises(t *testing.T) {
	f := newReconFix(t, "e1")
	// First pass: node B is not in the holder list, node A holds redis.
	f.holders.markIncomplete("e1", true)
	f.hold("e1", storeKey(1), "redis:7", findCrit91)
	f.reconcile("e1", true)
	closed := envs.VulnBaselineCounts{Critical: 1, Images: 1}
	if m := f.marker("e1"); m.BaselinedAt.IsZero() || m.Baseline != closed {
		t.Fatalf("marker = %+v, want the baseline closed with %+v", m, closed)
	}
	for _, r := range f.ledger("e1") {
		if !r.Baseline {
			t.Fatalf("row %+v of the first pass is not baseline", r)
		}
	}

	// Node B returns with nginx, and the scan after its return finds a 9.8 finding.
	f.clk.Advance(time.Hour)
	f.hold("e1", storeKey(2), "nginx:1.27", findCrit98)
	f.holders.markIncomplete("e1", false)
	f.reconcile("e1", false)

	for _, r := range f.ledger("e1") {
		switch r.Repository {
		case "docker.io/library/nginx":
			if !r.Active || r.Baseline || !r.LastCrossedAt.Equal(f.clk.Now()) {
				t.Fatalf("nginx row = %+v, want active, not baseline, crossed now", r)
			}
		default:
			if !r.Baseline {
				t.Fatalf("row %+v, want the redis row to stay baseline", r)
			}
		}
	}
	nw := f.bell("e1").New
	if len(nw) != 1 || nw[0].Repository != "docker.io/library/nginx" {
		t.Fatalf("bell New = %+v, want the nginx identity only", nw)
	}
	if m := f.marker("e1"); m.Baseline != closed {
		t.Fatalf("marker counts = %+v after the return, want them unchanged at %+v", m.Baseline, closed)
	}
}

func TestBaselineNotClosedWithoutPassEnd(t *testing.T) {
	f := newReconFix(t, "e1")
	f.hold("e1", storeKey(1), "nginx:1.27", findCrit98)

	f.reconcile("e1", false)
	f.reconcile("e1", false)
	if m := f.marker("e1"); m.Upgrade || !m.BaselinedAt.IsZero() {
		t.Fatalf("marker = %+v, want a reconciler-created marker still baselining", m)
	}
	if row := f.onlyRow("e1"); !row.Baseline {
		t.Fatalf("row = %+v, want a baseline row", row)
	}
	// The pass end may have been lost with a restart, so a baseline that stays open asks for a pass, once per process.
	if !slices.Equal(f.firstPass, []string{"e1"}) {
		t.Fatalf("FirstPass was asked for %v, want e1 exactly once across two reconciles", f.firstPass)
	}

	// The pass it asked for ended: the baseline closes and nothing more is asked.
	f.reconcile("e1", true)
	if m := f.marker("e1"); m.BaselinedAt.IsZero() {
		t.Fatalf("marker = %+v, want the baseline closed by the pass that ended", m)
	}
	if !slices.Equal(f.firstPass, []string{"e1"}) {
		t.Fatalf("FirstPass was asked for %v after the baseline closed, want still e1 once", f.firstPass)
	}
}

func TestBaselineUpgradeClosesAtFirstCompleteReconcile(t *testing.T) {
	f := newReconFix(t, "e1")
	f.insertUpgradeMarker("e1")
	f.hold("e1", storeKey(1), "nginx:1.27", findCrit98)

	f.reconcile("e1", false)
	if row := f.onlyRow("e1"); !row.Baseline || !row.Active {
		t.Fatalf("row = %+v, want an active baseline row", row)
	}
	m, want := f.marker("e1"), envs.VulnBaselineCounts{Critical: 1, Images: 1}
	if !m.BaselinedAt.Equal(f.clk.Now()) || m.Baseline != want {
		t.Fatalf("marker = %+v, want the baseline closed now with %+v", m, want)
	}
	if nw := f.bell("e1").New; len(nw) != 0 {
		t.Fatalf("bell New = %+v, want nothing", nw)
	}

	// A crossing after the close is raised although no pass has run since the upgrade.
	f.clk.Advance(time.Hour)
	f.hold("e1", storeKey(2), "redis:7", findCrit91)
	f.reconcile("e1", false)
	nw := f.bell("e1").New
	if len(nw) != 1 || nw[0].Repository != "docker.io/library/redis" || !nw[0].LastCrossedAt.Equal(f.clk.Now()) {
		t.Fatalf("bell New = %+v, want the redis identity crossed now", nw)
	}
	for _, r := range f.ledger("e1") {
		if r.Repository == "docker.io/library/redis" && r.Baseline {
			t.Fatalf("redis row %+v is baseline, want a normal crossing", r)
		}
	}
	if len(f.firstPass) != 0 {
		t.Fatalf("FirstPass was asked for %v, want it never called", f.firstPass)
	}
}

func TestBaselineUpgradeWaitsForCompleteHolders(t *testing.T) {
	f := newReconFix(t, "e1")
	f.insertUpgradeMarker("e1")
	f.holders.markIncomplete("e1", true)
	f.hold("e1", storeKey(1), "nginx:1.27", findCrit98)

	f.reconcile("e1", false)
	f.reconcile("e1", false)
	if m := f.marker("e1"); !m.BaselinedAt.IsZero() {
		t.Fatalf("marker = %+v, want it still baselining with an incomplete holder set", m)
	}
	if row := f.onlyRow("e1"); !row.Baseline {
		t.Fatalf("row = %+v, want a baseline row", row)
	}
	if !slices.Equal(f.firstPass, []string{"e1"}) {
		t.Fatalf("FirstPass asked for %v, want e1 exactly once", f.firstPass)
	}

	// The pass it asked for ended.
	f.reconcile("e1", true)
	if m := f.marker("e1"); m.BaselinedAt.IsZero() {
		t.Fatalf("marker = %+v, want the baseline closed by the pass that ended", m)
	}

	// On a fresh rig, the holder set becoming complete closes it at the next reconcile.
	g := newReconFix(t, "e1")
	g.insertUpgradeMarker("e1")
	g.holders.markIncomplete("e1", true)
	g.hold("e1", storeKey(1), "nginx:1.27", findCrit98)
	g.reconcile("e1", false)
	g.holders.markIncomplete("e1", false)
	g.reconcile("e1", false)
	if m := g.marker("e1"); m.BaselinedAt.IsZero() {
		t.Fatalf("marker = %+v, want the baseline closed once the holder set was complete", m)
	}
}

func TestBaselineCleanThenVulnerableRaises(t *testing.T) {
	f := newReconFix(t, "e1")
	f.hold("e1", storeKey(1), "nginx:1.27", findLow31)

	f.reconcile("e1", true)
	if m := f.marker("e1"); m.BaselinedAt.IsZero() || m.Baseline != (envs.VulnBaselineCounts{}) {
		t.Fatalf("marker = %+v, want a closed baseline with zero counts", m)
	}

	f.clk.Advance(time.Hour)
	f.hold("e1", storeKey(2), "redis:7", findCrit91)
	f.reconcile("e1", false)
	row := f.onlyRow("e1")
	if row.Baseline || !row.Active || !row.LastCrossedAt.Equal(f.clk.Now()) {
		t.Fatalf("row = %+v, want a normal crossing now", row)
	}
	if nw := f.bell("e1").New; len(nw) != 1 {
		t.Fatalf("bell New = %+v, want the one crossing", nw)
	}
}

// reconcileReport is what the loop told the Reconciled seam.
type reconcileReport struct {
	env string
	err error
}

// runLoop starts the loop and lets the opening KickAll's round finish: it advances the clock by Coalesce once the timer is
// armed and waits for the reports of the environments that scan, so the test sees only the reconciles its own kicks cause.
// It returns the channel the later reports arrive on.
func (f *reconFix) runLoop(opening ...string) <-chan reconcileReport {
	f.t.Helper()
	reports := make(chan reconcileReport, 256)
	f.rec.Reconciled = func(env string, err error) { reports <- reconcileReport{env, err} }
	f.rec.Coalesce = DefaultAlertCoalesce
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.rec.Run(ctx)
	}()
	f.t.Cleanup(func() {
		cancel()
		testsupport.Await(f.t, "the reconciler to stop", done)
	})
	f.clk.Tick(f.t, DefaultAlertCoalesce)
	for _, env := range opening {
		if got := testsupport.Await(f.t, "the opening reconcile of "+env, reports); got.env != env || got.err != nil {
			f.t.Fatalf("opening report = %+v, want %q reconciled without error", got, env)
		}
	}
	return reports
}

// await takes the next report and fails unless it is for env.
func awaitReport(t *testing.T, reports <-chan reconcileReport, env string) {
	t.Helper()
	if got := testsupport.Await(t, "the reconcile of "+env, reports); got.env != env || got.err != nil {
		t.Fatalf("report = %+v, want %q reconciled without error", got, env)
	}
}

func TestAlertScanningOffWritesNothing(t *testing.T) {
	f := newReconFix(t, "e1", "e2")
	f.closeBaseline("e1")
	f.hold("e1", storeKey(1), "nginx:1.27", findCrit98)
	f.reconcile("e1", false)
	before := f.ledger("e1")

	f.setPolicy("e1", Overrides{Enabled: ptr(false)})
	f.setPolicy("e2", Overrides{Enabled: ptr(false)})
	off := f.clk.Now().Add(time.Hour)
	f.clk.Advance(time.Hour)
	f.reconcile("e1", false)
	f.clk.Advance(time.Hour)
	f.reconcile("e1", false)
	f.reconcile("e2", true)
	if got := f.ledger("e1"); !slices.Equal(got, before) {
		t.Fatalf("ledger = %+v with scanning off, want it as it was, %+v", got, before)
	}
	if m := f.marker("e1"); !m.ScanningOffSince.Equal(off) {
		t.Fatalf("ScanningOffSince = %v, want the first time scanning was seen off, %v", m.ScanningOffSince, off)
	}
	if _, ok, err := f.as.Marker(testsupport.Context(t), "e2"); err != nil || ok {
		t.Fatalf("Marker(e2) = ok %v, err %v, want none for an environment that never scanned", ok, err)
	}
	if rows := f.ledger("e2"); len(rows) != 0 {
		t.Fatalf("ledger of e2 = %+v, want none", rows)
	}

	f.setPolicy("e1", Overrides{Enabled: ptr(true)})
	f.reconcile("e1", false)
	if m := f.marker("e1"); !m.ScanningOffSince.IsZero() {
		t.Fatalf("ScanningOffSince = %v after scanning came back, want it cleared", m.ScanningOffSince)
	}
	if got := f.ledger("e1"); !slices.Equal(got, before) {
		t.Fatalf("ledger = %+v after scanning came back, want it kept, %+v", got, before)
	}
}

func TestReconcilerCoalescesKicks(t *testing.T) {
	f := newReconFix(t, "e1", "e2")
	reports := f.runLoop("e1", "e2")

	f.rec.Kick("e1")
	f.rec.Kick("e1")
	f.rec.Kick("e2")
	f.rec.Kick("e1")
	f.clk.Tick(t, DefaultAlertCoalesce)
	awaitReport(t, reports, "e1")
	awaitReport(t, reports, "e2")

	// Nothing else was pending: the next round reports only what it is kicked for.
	f.rec.Kick("e2")
	f.clk.Tick(t, DefaultAlertCoalesce)
	awaitReport(t, reports, "e2")
}

func TestReconcilerPassDoneClosesBaseline(t *testing.T) {
	f := newReconFix(t, "e1")
	f.hold("e1", storeKey(1), "nginx:1.27", findCrit98)
	reports := f.runLoop("e1")
	if m := f.marker("e1"); !m.BaselinedAt.IsZero() {
		t.Fatalf("marker = %+v after the opening reconcile, want it baselining", m)
	}

	f.rec.PassDone("e1", true)
	f.rec.Kick("e1") // a kick in the same window keeps the pass end
	f.clk.Tick(t, DefaultAlertCoalesce)
	awaitReport(t, reports, "e1")
	if m, want := f.marker("e1"), (envs.VulnBaselineCounts{Critical: 1, Images: 1}); m.BaselinedAt.IsZero() || m.Baseline != want {
		t.Fatalf("marker = %+v, want the baseline closed with %+v", m, want)
	}
}

// A reconcile that carried the pass end and then failed must not lose it: the environment is queued again with the flag,
// and the next round closes the baseline.
func TestReconcilerFailedReconcileKeepsPassEnd(t *testing.T) {
	f := newReconFix(t, "e1")
	f.hold("e1", storeKey(1), "nginx:1.27", findCrit98)
	reports := f.runLoop("e1")
	if m := f.marker("e1"); !m.BaselinedAt.IsZero() {
		t.Fatalf("marker = %+v after the opening reconcile, want it baselining", m)
	}

	boom := errors.New("snapshot failed")
	f.holders.mu.Lock()
	f.holders.errs["e1"] = boom
	f.holders.mu.Unlock()
	f.rec.PassDone("e1", true)
	f.clk.Tick(t, DefaultAlertCoalesce)
	if got := testsupport.Await(t, "the failing reconcile of e1", reports); got.env != "e1" || !errors.Is(got.err, boom) {
		t.Fatalf("report = %+v, want e1 failed with %v", got, boom)
	}
	if m := f.marker("e1"); !m.BaselinedAt.IsZero() {
		t.Fatalf("marker = %+v after a failed reconcile, want it still baselining", m)
	}

	// Nothing kicks the environment again: the retry is the loop's own.
	f.holders.mu.Lock()
	delete(f.holders.errs, "e1")
	f.holders.mu.Unlock()
	f.clk.Tick(t, DefaultAlertCoalesce)
	awaitReport(t, reports, "e1")
	if m, want := f.marker("e1"), (envs.VulnBaselineCounts{Critical: 1, Images: 1}); m.BaselinedAt.IsZero() || m.Baseline != want {
		t.Fatalf("marker = %+v, want the baseline closed on the retry with %+v", m, want)
	}
}

func TestReconcilerKickAll(t *testing.T) {
	f := newReconFix(t, "e1", "e2", "e3")
	f.setPolicy("e3", Overrides{Enabled: ptr(false)})
	reports := f.runLoop("e1", "e2")

	f.rec.KickAll()
	f.clk.Tick(t, DefaultAlertCoalesce)
	awaitReport(t, reports, "e1")
	awaitReport(t, reports, "e2")

	// e3 was not reconciled by either round: its report is the next one only because it is kicked now.
	f.rec.Kick("e3")
	f.clk.Tick(t, DefaultAlertCoalesce)
	awaitReport(t, reports, "e3")
}

func TestReconcilerRunStartsWithKickAll(t *testing.T) {
	f := newReconFix(t, "e1", "e2", "e3")
	f.setPolicy("e3", Overrides{Enabled: ptr(false)})
	f.insertUpgradeMarker("e1")
	f.hold("e1", storeKey(1), "nginx:1.27", findCrit98)

	// With no Kick at all, the first round reconciles every scanning environment.
	reports := f.runLoop("e1", "e2")
	if m := f.marker("e1"); m.BaselinedAt.IsZero() {
		t.Fatalf("marker = %+v, want the upgrade baseline taken by the opening reconcile", m)
	}
	f.rec.Kick("e3")
	f.clk.Tick(t, DefaultAlertCoalesce)
	awaitReport(t, reports, "e3")
}

func TestReconcilerNeverBlocks(t *testing.T) {
	f := newReconFix(t, "e1", "e2")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 10_000; i++ {
			switch i % 3 {
			case 0:
				f.rec.Kick("e1")
			case 1:
				f.rec.PassDone("e2", i%2 == 0)
			default:
				f.rec.KickAll()
			}
		}
	}()
	testsupport.Await(t, "10,000 kicks to return with the loop not running", done)
}
