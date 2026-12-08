// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/vault"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// jobAudit is a sink over the real audit writer that can be made to fail, either before the row is written or after it,
// so a test sees that the row and the mark of an expiry stand or fall together.
type jobAudit struct {
	inner *audit.Writer
	// failBefore and failAfter count the calls that fail without writing and that write and then fail.
	failBefore, failAfter int
}

func (a *jobAudit) RecordTx(ctx context.Context, tx *sql.Tx, e audit.Entry) error {
	if a.failBefore > 0 {
		a.failBefore--
		return errors.New("the audit write failed")
	}
	if err := a.inner.RecordTx(ctx, tx, e); err != nil {
		return err
	}
	if a.failAfter > 0 {
		a.failAfter--
		return errors.New("the audit write failed after the row")
	}
	return nil
}

// jobFix is the daily job over the reconciler's rig, with the real audit writer and the rig's clock, which the test moves.
type jobFix struct {
	*reconFix
	ignores IgnoreStore
	aud     *jobAudit
}

func newJobFix(t *testing.T, envIDs ...string) *jobFix {
	t.Helper()
	r := newReconFix(t, envIDs...)
	v, err := vault.LoadOrCreate(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)), t.TempDir(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	w := audit.NewWriter(r.store.St, v, slog.New(slog.DiscardHandler), r.clk.Now)
	return &jobFix{reconFix: r, ignores: IgnoreStore{Q: r.ps.Q, W: r.ps.W}, aud: &jobAudit{inner: w}}
}

// deps are the job's dependencies; a test sets the rest.
func (f *jobFix) deps() AlertSweepDeps {
	return AlertSweepDeps{
		Ignores: &f.ignores, Alerts: &f.as, Reconciler: f.rec, Policy: f.cache, Audit: f.aud, Clock: f.clk,
		Log: slog.New(slog.DiscardHandler),
	}
}

func (f *jobFix) sweep() AlertSweepCounts {
	f.t.Helper()
	c, err := SweepAlerts(testsupport.Context(f.t), f.deps())
	if err != nil {
		f.t.Fatalf("SweepAlerts = %v", err)
	}
	return c
}

// expiring stores an ignore that expires at the given instant.
func (f *jobFix) expiring(in IgnoreInput, at time.Time) IgnoreRecord {
	f.t.Helper()
	in.ExpiresAt = at
	if in.Category == "" {
		in.Category = "not_affected"
	}
	if in.Reason == "" {
		in.Reason = "tracked elsewhere"
	}
	return f.ignores.mustCreate(f.t, in, f.clk.Now())
}

type expiryRow struct {
	Actor, ActorID, TargetType, TargetID, EnvID string
	Details                                     map[string]string
}

// expiryRows are the vuln.ignore_expired rows, oldest first.
func (f *jobFix) expiryRows() []expiryRow {
	f.t.Helper()
	rows, err := f.store.St.Read.Query(`SELECT actor_type, actor_id, target_type, target_id, COALESCE(env_id, ''), COALESCE(details, '{}')
		FROM audit_log WHERE action = ? ORDER BY seq`, audit.ActionVulnIgnoreExpired)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []expiryRow
	for rows.Next() {
		var r expiryRow
		var details string
		if err := rows.Scan(&r.Actor, &r.ActorID, &r.TargetType, &r.TargetID, &r.EnvID, &details); err != nil {
			f.t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(details), &r.Details); err != nil {
			f.t.Fatalf("details %q: %v", details, err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	return out
}

func TestAlertSweepAuditsExpiryOnce(t *testing.T) {
	t.Parallel()
	f := newJobFix(t, "e1")
	at := f.clk.Now().Add(time.Hour)
	envIgnore := f.expiring(IgnoreInput{VulnID: "CVE-2026-0001", Pkg: "openssl", Repository: "nginx", EnvID: "e1"}, at)
	allIgnore := f.expiring(IgnoreInput{VulnID: "CVE-2026-0002"}, at)

	f.clk.Advance(time.Hour)
	if c := f.sweep(); c.Expired != 2 {
		t.Fatalf("SweepAlerts at the expiry = %+v, want Expired 2", c)
	}
	rows := f.expiryRows()
	if len(rows) != 2 {
		t.Fatalf("vuln.ignore_expired rows = %+v, want 2", rows)
	}
	byID := map[string]expiryRow{}
	for _, r := range rows {
		byID[r.TargetID] = r
	}
	e := byID[envIgnore.ID]
	if e.ActorID != audit.SystemVulnScan.ID || e.Actor != string(audit.SystemVulnScan.Type) || e.TargetType != "vuln_ignore" || e.EnvID != "e1" {
		t.Errorf("environment ignore row = %+v, want the system actor, target vuln_ignore and EnvID e1", e)
	}
	want := map[string]string{
		"ignore_id": envIgnore.ID, "scope": "environment", "vuln_id": "CVE-2026-0001", "pkg": "openssl",
		"repository": "docker.io/library/nginx", "expired_at": at.Format(time.RFC3339Nano),
	}
	for k, v := range want {
		if e.Details[k] != v {
			t.Errorf("details[%q] = %q, want %q", k, e.Details[k], v)
		}
	}
	if a := byID[allIgnore.ID]; a.EnvID != "" || a.Details["scope"] != "all" {
		t.Errorf("all-environment row = %+v, want no EnvID and scope all", a)
	}

	if c := f.sweep(); c != (AlertSweepCounts{}) {
		t.Fatalf("a second SweepAlerts = %+v, want nothing", c)
	}
	if n := len(f.expiryRows()); n != 2 {
		t.Fatalf("%d vuln.ignore_expired rows after a second sweep, want 2", n)
	}
}

func TestIgnoreExpiredAtTheInstant(t *testing.T) {
	t.Parallel()
	f := newJobFix(t, "e1")
	f.expiring(IgnoreInput{VulnID: "CVE-2026-0001", EnvID: "e1"}, f.clk.Now().Add(time.Hour))

	f.clk.Advance(time.Hour - time.Nanosecond)
	if c := f.sweep(); c.Expired != 0 || len(f.expiryRows()) != 0 {
		t.Fatalf("SweepAlerts 1ns before the expiry = %+v with %d rows, want nothing audited", c, len(f.expiryRows()))
	}
	f.clk.Advance(time.Nanosecond)
	if c := f.sweep(); c.Expired != 1 || len(f.expiryRows()) != 1 {
		t.Fatalf("SweepAlerts at the expiry = %+v with %d rows, want one audited", c, len(f.expiryRows()))
	}
}

func TestAlertSweepPrunesAfter90Days(t *testing.T) {
	t.Parallel()
	f := newJobFix(t, "e1")
	start := f.clk.Now()
	at := start.Add(time.Hour)
	old := f.expiring(IgnoreInput{VulnID: "CVE-2026-0001", EnvID: "e1"}, at)
	young := f.expiring(IgnoreInput{VulnID: "CVE-2026-0002", EnvID: "e1"}, at.Add(time.Nanosecond))
	forever := f.ignores.mustCreate(t, IgnoreInput{VulnID: "CVE-2026-0003", EnvID: "e1", Category: "not_affected", Reason: "kept"}, start)

	f.clk.Advance(time.Hour + IgnorePruneAfter)
	if c := f.sweep(); c.Pruned != 1 {
		t.Fatalf("SweepAlerts = %+v, want one pruned (the ignore that expired 90 days ago)", c)
	}
	recs, err := f.ignores.ListForEnv(testsupport.Context(t), "e1")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range recs {
		ids = append(ids, r.ID)
	}
	if slices.Contains(ids, old.ID) || !slices.Contains(ids, young.ID) || !slices.Contains(ids, forever.ID) {
		t.Fatalf("listed ignores %v, want the 90-days-minus-1ns and the never-expiring one but not the 90-day one", ids)
	}
}

// holdAndRaise gives env a closed baseline and one active ledger row.
func (f *jobFix) holdAndRaise(env string, n int) {
	f.t.Helper()
	f.closeBaseline(env)
	f.hold(env, storeKey(n), "nginx:1.27", findCrit98)
	f.reconcile(env, false)
	if len(f.ledger(env)) == 0 {
		f.t.Fatalf("%s has no ledger rows to keep or drop", env)
	}
}

func (f *jobFix) hasMarker(env string) bool {
	f.t.Helper()
	_, ok, err := f.as.Marker(testsupport.Context(f.t), env)
	if err != nil {
		f.t.Fatal(err)
	}
	return ok
}

func TestAlertSweepDeletesLedgerAfter30DaysOff(t *testing.T) {
	t.Parallel()
	f := newJobFix(t, "e1", "e2", "e3")
	f.holdAndRaise("e1", 1)
	f.holdAndRaise("e2", 2)
	f.closeBaseline("e3")
	for _, env := range []string{"e1", "e2", "e3"} {
		f.setPolicy(env, Overrides{Enabled: ptr(false)})
	}
	ctx := testsupport.Context(t)
	now := f.clk.Now()
	if err := f.as.MarkScanningOff(ctx, "e1", now.Add(-ScanningOffRetention)); err != nil {
		t.Fatal(err)
	}
	if err := f.as.MarkScanningOff(ctx, "e2", now.Add(-ScanningOffRetention+time.Nanosecond)); err != nil {
		t.Fatal(err)
	}

	c := f.sweep()
	if c.LedgersDropped != 1 || c.OffMarked != 1 {
		t.Fatalf("SweepAlerts = %+v, want one ledger dropped (e1) and one scanning-off time set (e3)", c)
	}
	if f.hasMarker("e1") || len(f.ledger("e1")) != 0 {
		t.Errorf("e1, off for 30 days, still has a marker or ledger rows")
	}
	if !f.hasMarker("e2") || len(f.ledger("e2")) == 0 {
		t.Errorf("e2, off for 30 days minus 1ns, lost its marker or ledger rows")
	}
	if m := f.marker("e3"); !m.ScanningOffSince.Equal(now) {
		t.Errorf("e3 ScanningOffSince = %v, want %v", m.ScanningOffSince, now)
	}
}

func TestAlertSweepKeepsLedgerOfAScanningEnvironment(t *testing.T) {
	t.Parallel()
	f := newJobFix(t, "e1")
	f.holdAndRaise("e1", 1)
	// A stale scanning-off time on an environment that scans again is the reconciler's to clear, never the sweep's to act on.
	if err := f.as.MarkScanningOff(testsupport.Context(t), "e1", f.clk.Now().Add(-2*ScanningOffRetention)); err != nil {
		t.Fatal(err)
	}
	if c := f.sweep(); c != (AlertSweepCounts{}) || !f.hasMarker("e1") || len(f.ledger("e1")) == 0 {
		t.Fatalf("SweepAlerts = %+v, marker %v, want nothing dropped for a scanning environment", c, f.hasMarker("e1"))
	}
}

func TestAlertSweepRebaselinesAfterRetention(t *testing.T) {
	t.Parallel()
	f := newJobFix(t, "e1")
	f.holdAndRaise("e1", 1)
	f.setPolicy("e1", Overrides{Enabled: ptr(false)})
	if c := f.sweep(); c.OffMarked != 1 {
		t.Fatalf("first sweep = %+v, want the scanning-off time set", c)
	}
	f.clk.Advance(ScanningOffRetention)
	if c := f.sweep(); c.LedgersDropped != 1 {
		t.Fatalf("sweep after the retention = %+v, want the ledger dropped", c)
	}

	f.setPolicy("e1", Overrides{Enabled: ptr(true)})
	f.reconcile("e1", false)
	m := f.marker("e1")
	if !m.BaselinedAt.IsZero() || m.Upgrade {
		t.Fatalf("marker after turning scanning on again = %+v, want a new one that is baselining", m)
	}
	if facts := f.bell("e1"); len(facts.New) != 0 {
		t.Fatalf("bell after the re-baseline = %+v, want nothing raised as new", facts)
	}
	for _, row := range f.ledger("e1") {
		if !row.Baseline {
			t.Errorf("ledger row %+v after the re-baseline, want it written as baseline", row)
		}
	}
}

func TestAlertSweepKicksAll(t *testing.T) {
	t.Parallel()
	f := newJobFix(t, "e1", "e2", "e3")
	f.setPolicy("e2", Overrides{Enabled: ptr(false)})
	f.sweep()
	got := f.rec.take()
	var ids []string
	for id := range got {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	if want := f.cache.EnabledEnvs(); !slices.Equal(ids, want) || len(ids) != 2 {
		t.Fatalf("environments kicked by the sweep = %v, want %v (the two that scan)", ids, want)
	}
}

// A server built without an audit writer must not crash the sweep: the expiry audit is skipped and the ignore stays unmarked,
// so a sweep that has a writer audits it later.
func TestAlertSweepWithoutAuditWriter(t *testing.T) {
	t.Parallel()
	f := newJobFix(t, "e1")
	f.expiring(IgnoreInput{VulnID: "CVE-2026-0001", EnvID: "e1"}, f.clk.Now().Add(time.Hour))
	f.clk.Advance(time.Hour)

	d := f.deps()
	d.Audit = nil
	c, err := SweepAlerts(testsupport.Context(t), d)
	if err != nil || c.Expired != 0 {
		t.Fatalf("SweepAlerts with no audit writer = %+v, %v, want no error and nothing audited", c, err)
	}
	if n := len(f.expiryRows()); n != 0 {
		t.Fatalf("%d audit rows with no audit writer, want none", n)
	}
	pending, err := f.ignores.ExpiredUnaudited(testsupport.Context(t), f.clk.Now())
	if err != nil || len(pending) != 1 {
		t.Fatalf("ExpiredUnaudited = %d, %v, want the ignore still unmarked", len(pending), err)
	}
	if c := f.sweep(); c.Expired != 1 || len(f.expiryRows()) != 1 {
		t.Fatalf("a sweep with a writer = %+v with %d rows, want it audited once", c, len(f.expiryRows()))
	}
}

func TestAlertSweepAuditFailureRetries(t *testing.T) {
	t.Parallel()
	f := newJobFix(t, "e1")
	f.expiring(IgnoreInput{VulnID: "CVE-2026-0001", EnvID: "e1"}, f.clk.Now().Add(time.Hour))
	f.clk.Advance(time.Hour)

	for _, mode := range []string{"before the row", "after the row"} {
		if mode == "before the row" {
			f.aud.failBefore = 1
		} else {
			f.aud.failAfter = 1
		}
		c, err := SweepAlerts(testsupport.Context(t), f.deps())
		if err == nil || c.Expired != 0 {
			t.Fatalf("SweepAlerts with a sink that fails %s = %+v, %v, want an error and nothing audited", mode, c, err)
		}
		if n := len(f.expiryRows()); n != 0 {
			t.Fatalf("%d audit rows after a sink that fails %s, want none: the row and the mark commit together", n, mode)
		}
		pending, err := f.ignores.ExpiredUnaudited(testsupport.Context(t), f.clk.Now())
		if err != nil || len(pending) != 1 {
			t.Fatalf("ExpiredUnaudited after a sink that fails %s = %d, %v, want the ignore still unmarked", mode, len(pending), err)
		}
	}
	if c := f.sweep(); c.Expired != 1 || len(f.expiryRows()) != 1 {
		t.Fatalf("the next sweep = %+v with %d rows, want it audited once", c, len(f.expiryRows()))
	}
}

func TestAlertSweepLoop(t *testing.T) {
	t.Parallel()
	f := newJobFix(t, "e1")
	swept := make(chan AlertSweepCounts, 8)
	d := f.deps()
	d.Swept = func(c AlertSweepCounts) { swept <- c }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunAlertSweep(ctx, d)
	}()
	stopped := false
	stop := func() {
		if !stopped {
			stopped = true
			cancel()
			testsupport.Await(t, "the sweep loop to stop", done)
		}
	}
	t.Cleanup(stop)

	if c := testsupport.Await(t, "the sweep at start", swept); c != (AlertSweepCounts{}) {
		t.Fatalf("sweep at start = %+v, want nothing to do", c)
	}
	f.expiring(IgnoreInput{VulnID: "CVE-2026-0001", EnvID: "e1"}, f.clk.Now().Add(time.Hour))
	f.clk.Tick(t, DefaultAlertSweepEvery)
	if c := testsupport.Await(t, "the sweep after a day", swept); c.Expired != 1 {
		t.Fatalf("sweep after a day = %+v, want the expiry audited", c)
	}
	stop()
}
