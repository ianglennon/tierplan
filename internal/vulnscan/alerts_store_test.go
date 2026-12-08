// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// newAlertStore is an AlertStore over a migrated database with the named environments present.
func newAlertStore(t testing.TB, envs ...string) AlertStore {
	t.Helper()
	st := storetest.New(t)
	for _, id := range envs {
		if _, err := st.Write.Exec(`INSERT INTO environments (id, kind, name, socket_path, enabled, created_at, updated_at)
			VALUES (?, 'agent', ?, '', 1, 1, 1)`, id, id); err != nil {
			t.Fatal(err)
		}
	}
	return AlertStore{Q: st.Q, W: st.Write}
}

func TestAlertStoreApplyAndBellFacts(t *testing.T) {
	t.Parallel()
	s := newAlertStore(t, "e1")
	ctx := testsupport.Context(t)
	id := ident("docker.io/library/nginx", "CVE-2026-0001", "openssl")
	plan := PlanLedger([]Counting{{Identity: id, Tenths: 98, Fixable: true}}, nil, Evidence{}, false, alertT0)
	if err := s.Apply(ctx, "e1", plan); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Ledger(ctx, "e1")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Identity != id || !rows[0].Active || rows[0].Tenths != 98 || !rows[0].LastCrossedAt.Equal(alertT0) {
		t.Fatalf("Ledger(e1) = %+v, want the one inserted row", rows)
	}

	facts, err := s.BellFacts(ctx, alertT0.Add(-7*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	f, ok := facts["e1"]
	if !ok || len(facts) != 1 {
		t.Fatalf("BellFacts = %+v, want only e1", facts)
	}
	if len(f.New) != 1 {
		t.Fatalf("BellFacts[e1].New = %+v, want one identity", f.New)
	}
	if g := f.New[0]; g.Repository != id.Repository || g.VulnID != id.VulnID || g.Pkg != id.Pkg || g.Tenths != 98 ||
		!g.Fixable || !g.LastCrossedAt.Equal(alertT0) {
		t.Fatalf("BellFacts[e1].New[0] = %+v, want the identity with last crossed at now", g)
	}
	if len(f.Muted) != 0 || !f.BaselinedAt.IsZero() {
		t.Fatalf("BellFacts[e1] = %+v, want no mutes and a zero baseline time", f)
	}
}

// inTx runs fn on one write transaction and commits it.
func (s AlertStore) inTx(t testing.TB, fn func(q *sqlc.Queries) error) {
	t.Helper()
	tx, err := s.W.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := fn(s.Q.WithTx(tx)); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func countNotified(t testing.TB, s AlertStore, envID string) int {
	t.Helper()
	var n int
	if err := s.W.QueryRow(`SELECT count(*) FROM vuln_notified WHERE env_id = ?`, envID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func manyInserts(n int) []LedgerRow {
	rows := make([]LedgerRow, 0, n)
	for i := 0; i < n; i++ {
		rows = append(rows, LedgerRow{
			Identity:       ident("repo", fmt.Sprintf("CVE-2026-%05d", i), "p"),
			FirstCrossedAt: alertT0, LastCrossedAt: alertT0, Active: true, Tenths: 70,
		})
	}
	return rows
}

func TestAlertStoreApplyBatches(t *testing.T) {
	t.Parallel()
	s := newAlertStore(t, "e1")
	ctx := testsupport.Context(t)

	if err := s.Apply(ctx, "e1", LedgerPlan{Insert: manyInserts(1050)}); err != nil {
		t.Fatal(err)
	}
	if n := countNotified(t, s, "e1"); n != 1050 {
		t.Fatalf("after one Apply of 1,050 inserts there are %d rows, want 1050", n)
	}

	// A duplicate in the last batch fails the whole plan: nothing of it is stored.
	bad := manyInserts(450)
	for i := range bad {
		bad[i].Repository = "other"
	}
	bad = append(bad, bad[0])
	if err := s.Apply(ctx, "e1", LedgerPlan{Insert: bad}); err == nil {
		t.Fatal("Apply of a plan with a duplicate identity = nil, want an error")
	}
	if n := countNotified(t, s, "e1"); n != 1050 {
		t.Fatalf("after a failed Apply there are %d rows, want the 1050 from before (rolled back whole)", n)
	}
}

func TestAlertStoreApplyUpdates(t *testing.T) {
	t.Parallel()
	s := newAlertStore(t, "e1")
	ctx := testsupport.Context(t)
	a, b, c := ident("r", "CVE-1", "p"), ident("r", "CVE-2", "p"), ident("r", "CVE-3", "p")
	first := alertT0.Add(-48 * time.Hour)
	seed := LedgerPlan{Insert: []LedgerRow{
		{Identity: a, FirstCrossedAt: first, LastCrossedAt: first, Baseline: true, Active: false, Tenths: 70},
		{Identity: b, FirstCrossedAt: first, LastCrossedAt: first, Active: true, Tenths: 70},
		{Identity: c, FirstCrossedAt: first, LastCrossedAt: first, Active: true, Tenths: 70},
	}}
	if err := s.Apply(ctx, "e1", seed); err != nil {
		t.Fatal(err)
	}
	ledger, err := s.Ledger(ctx, "e1")
	if err != nil {
		t.Fatal(err)
	}
	plan := PlanLedger([]Counting{{Identity: a, Tenths: 90, Fixable: true}, {Identity: b, Tenths: 95}}, ledger, Evidence{Complete: true}, false, alertT0)
	if err := s.Apply(ctx, "e1", plan); err != nil {
		t.Fatal(err)
	}
	got, err := s.Ledger(ctx, "e1")
	if err != nil {
		t.Fatal(err)
	}
	want := []LedgerRow{
		{Identity: a, FirstCrossedAt: first, LastCrossedAt: alertT0, Baseline: false, Active: true, Tenths: 90, Fixable: true},
		{Identity: b, FirstCrossedAt: first, LastCrossedAt: first, Active: true, Tenths: 95},
		{Identity: c, FirstCrossedAt: first, LastCrossedAt: first, Active: false, Tenths: 70},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Ledger after reactivate, refresh and deactivate = %+v, want %+v", got, want)
	}
}

func TestAlertStoreMarker(t *testing.T) {
	t.Parallel()
	s := newAlertStore(t, "e1", "e2")
	ctx := testsupport.Context(t)

	m, err := s.EnsureMarker(ctx, "e1", alertT0)
	if err != nil {
		t.Fatal(err)
	}
	if !m.CreatedAt.Equal(alertT0) || m.Upgrade || !m.BaselinedAt.IsZero() {
		t.Fatalf("EnsureMarker = %+v, want created now, not an upgrade, not baselined", m)
	}
	m, err = s.EnsureMarker(ctx, "e1", alertT0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if !m.CreatedAt.Equal(alertT0) {
		t.Fatalf("a second EnsureMarker moved CreatedAt to %v, want %v", m.CreatedAt, alertT0)
	}
	if _, ok, err := s.Marker(ctx, "e2"); err != nil || ok {
		t.Fatalf("Marker(e2) = ok %v, err %v, want no marker", ok, err)
	}

	// A marker the migration wrote.
	if _, err := s.W.Exec(`INSERT INTO vuln_alert_env (env_id, upgrade) VALUES ('e2', 1)`); err != nil {
		t.Fatal(err)
	}
	m, ok, err := s.Marker(ctx, "e2")
	if err != nil || !ok {
		t.Fatalf("Marker(e2) = ok %v, err %v, want the upgrade marker", ok, err)
	}
	if !m.Upgrade || !m.CreatedAt.IsZero() || !m.BaselinedAt.IsZero() {
		t.Fatalf("upgrade marker = %+v, want Upgrade with zero CreatedAt and BaselinedAt", m)
	}
	if m, err = s.EnsureMarker(ctx, "e2", alertT0); err != nil || !m.Upgrade || !m.CreatedAt.IsZero() {
		t.Fatalf("EnsureMarker on an upgrade marker = %+v, %v, want Upgrade kept and CreatedAt unchanged", m, err)
	}

	counts := envs.VulnBaselineCounts{Critical: 1, High: 2, Medium: 3, Low: 4, Images: 5}
	closed, err := s.CloseBaseline(ctx, "e1", alertT0, counts)
	if err != nil || !closed {
		t.Fatalf("CloseBaseline = %v, %v, want true", closed, err)
	}
	closed, err = s.CloseBaseline(ctx, "e1", alertT0.Add(time.Hour), envs.VulnBaselineCounts{Critical: 9})
	if err != nil || closed {
		t.Fatalf("a second CloseBaseline = %v, %v, want false", closed, err)
	}
	m, _, _ = s.Marker(ctx, "e1")
	if !m.BaselinedAt.Equal(alertT0) || m.Baseline != counts {
		t.Fatalf("marker after two closes = %+v, want the first close's time and counts", m)
	}

	if err := s.MarkScanningOff(ctx, "e1", alertT0.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkScanningOff(ctx, "e1", alertT0.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	m, _, _ = s.Marker(ctx, "e1")
	if !m.ScanningOffSince.Equal(alertT0.Add(2 * time.Hour)) {
		t.Fatalf("ScanningOffSince = %v, want the first time it was seen off", m.ScanningOffSince)
	}
	if m, err = s.EnsureMarker(ctx, "e1", alertT0.Add(4*time.Hour)); err != nil || !m.ScanningOffSince.IsZero() {
		t.Fatalf("EnsureMarker = %+v, %v, want the scanning-off time cleared", m, err)
	}

	all, err := s.Markers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || all[0].EnvID != "e1" || all[1].EnvID != "e2" {
		t.Fatalf("Markers = %+v, want e1 and e2 in order", all)
	}
}

func TestAlertStoreMutes(t *testing.T) {
	t.Parallel()
	s := newAlertStore(t, "e1")
	ctx := testsupport.Context(t)
	const repo = "docker.io/library/nginx"

	for i, want := range []bool{true, false} {
		s.inTx(t, func(q *sqlc.Queries) error {
			got, err := s.Mute(ctx, q, "e1", repo, "alice", alertT0)
			if err == nil && got != want {
				err = fmt.Errorf("Mute #%d = %v, want %v", i+1, got, want)
			}
			return err
		})
	}
	mutes, err := s.Mutes(ctx, "e1")
	if err != nil || !mutes[repo] || len(mutes) != 1 {
		t.Fatalf("Mutes(e1) = %v, %v, want nginx", mutes, err)
	}
	recs, err := s.MuteRecords(ctx, "e1")
	if err != nil || len(recs) != 1 || recs[0].Repository != repo || recs[0].MutedBy != "alice" || !recs[0].MutedAt.Equal(alertT0) {
		t.Fatalf("MuteRecords(e1) = %+v, %v, want nginx muted by alice at the first mute", recs, err)
	}
	facts, err := s.BellFacts(ctx, alertT0.Add(-7*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if !facts["e1"].Muted[repo] {
		t.Fatalf("BellFacts[e1].Muted = %v, want nginx", facts["e1"].Muted)
	}
	for i, want := range []bool{true, false} {
		s.inTx(t, func(q *sqlc.Queries) error {
			got, err := s.Unmute(ctx, q, "e1", repo)
			if err == nil && got != want {
				err = fmt.Errorf("Unmute #%d = %v, want %v", i+1, got, want)
			}
			return err
		})
	}
	facts, err = s.BellFacts(ctx, alertT0.Add(-7*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 0 {
		t.Fatalf("BellFacts after the unmute = %+v, want none", facts)
	}
}

func TestAlertStoreDeleteEnvAlerts(t *testing.T) {
	t.Parallel()
	s := newAlertStore(t, "e1", "e2")
	ctx := testsupport.Context(t)
	for _, env := range []string{"e1", "e2"} {
		if err := s.Apply(ctx, env, LedgerPlan{Insert: manyInserts(2)}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.EnsureMarker(ctx, env, alertT0); err != nil {
			t.Fatal(err)
		}
	}
	s.inTx(t, func(q *sqlc.Queries) error {
		_, err := s.Mute(ctx, q, "e1", "nginx", "alice", alertT0)
		return err
	})
	if err := s.DeleteEnvAlerts(ctx, "e1"); err != nil {
		t.Fatal(err)
	}
	if n := countNotified(t, s, "e1"); n != 0 {
		t.Fatalf("e1 has %d ledger rows after DeleteEnvAlerts, want 0", n)
	}
	if _, ok, _ := s.Marker(ctx, "e1"); ok {
		t.Fatal("e1 still has a marker after DeleteEnvAlerts")
	}
	if n := countNotified(t, s, "e2"); n != 2 {
		t.Fatalf("e2 has %d ledger rows, want 2 untouched", n)
	}
	if _, ok, _ := s.Marker(ctx, "e2"); !ok {
		t.Fatal("e2's marker went with e1's")
	}
	if mutes, _ := s.Mutes(ctx, "e1"); !mutes["nginx"] {
		t.Fatalf("e1's mutes = %v, want nginx kept", mutes)
	}
}

func TestAlertStoreBaselinedSince(t *testing.T) {
	t.Parallel()
	s := newAlertStore(t, "e1", "e2")
	ctx := testsupport.Context(t)
	counts := envs.VulnBaselineCounts{Critical: 2, High: 1, Images: 3}
	for env, at := range map[string]time.Time{"e1": alertT0.Add(-24 * time.Hour), "e2": alertT0.Add(-10 * 24 * time.Hour)} {
		if _, err := s.EnsureMarker(ctx, env, at); err != nil {
			t.Fatal(err)
		}
		if _, err := s.CloseBaseline(ctx, env, at, counts); err != nil {
			t.Fatal(err)
		}
	}
	facts, err := s.BellFacts(ctx, alertT0.Add(-7*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	f, ok := facts["e1"]
	if !ok || !f.BaselinedAt.Equal(alertT0.Add(-24*time.Hour)) || f.Baseline != counts {
		t.Fatalf("BellFacts[e1] = %+v, want the baseline time and counts", f)
	}
	if _, ok := facts["e2"]; ok {
		t.Fatalf("BellFacts has e2 = %+v, want none for a baseline older than the window", facts["e2"])
	}
}

func TestAlertStoreEmptyEnvironment(t *testing.T) {
	t.Parallel()
	s := newAlertStore(t, "e1")
	ctx := testsupport.Context(t)
	facts, err := s.BellFacts(ctx, alertT0)
	if err != nil || len(facts) != 0 {
		t.Fatalf("BellFacts of an empty store = %+v, %v, want none", facts, err)
	}
	rows, err := s.Ledger(ctx, "e1")
	if err != nil || len(rows) != 0 {
		t.Fatalf("Ledger = %+v, %v, want none", rows, err)
	}
	if err := s.Apply(ctx, "e1", PlanLedger(nil, nil, Evidence{}, false, alertT0)); err != nil {
		t.Fatalf("Apply of an empty plan = %v", err)
	}
}
