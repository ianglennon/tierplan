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
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/storetest"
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

// jobFix is the daily job over one database, with the real audit writer and a clock the test moves.
type jobFix struct {
	t       *testing.T
	st      *store.Store
	clk     *testClock
	ignores IgnoreStore
	alerts  AlertStore
	aud     *jobAudit
}

func newJobFix(t *testing.T, envIDs ...string) *jobFix {
	t.Helper()
	st := storetest.New(t)
	for _, id := range envIDs {
		if _, err := st.Write.Exec(`INSERT INTO environments (id, kind, name, socket_path, enabled, created_at, updated_at)
			VALUES (?, 'agent', ?, '', 1, 1, 1)`, id, id); err != nil {
			t.Fatal(err)
		}
	}
	v, err := vault.LoadOrCreate(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)), t.TempDir(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	clk := newTestClock(ignoreT0)
	w := audit.NewWriter(st, v, slog.New(slog.DiscardHandler), clk.Now)
	return &jobFix{
		t: t, st: st, clk: clk, ignores: IgnoreStore{Q: st.Q, W: st.Write}, alerts: AlertStore{Q: st.Q, W: st.Write},
		aud: &jobAudit{inner: w},
	}
}

// deps are the job's dependencies; a test sets the rest.
func (f *jobFix) deps() AlertSweepDeps {
	return AlertSweepDeps{
		Ignores: &f.ignores, Alerts: &f.alerts, Audit: f.aud, Clock: f.clk, Log: slog.New(slog.DiscardHandler),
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
	rows, err := f.st.Read.Query(`SELECT actor_type, actor_id, target_type, target_id, COALESCE(env_id, ''), COALESCE(details, '{}')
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
	at := ignoreT0.Add(time.Hour)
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
