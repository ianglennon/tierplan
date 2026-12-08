// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

var ignoreT0 = time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

// newIgnoreStore is an IgnoreStore over a migrated database with the named environments present.
func newIgnoreStore(t testing.TB, envs ...string) (IgnoreStore, *testClock) {
	t.Helper()
	st := storetest.New(t)
	for _, id := range envs {
		if _, err := st.Write.Exec(`INSERT INTO environments (id, kind, name, socket_path, enabled, created_at, updated_at)
			VALUES (?, 'agent', ?, '', 1, 1, 1)`, id, id); err != nil {
			t.Fatal(err)
		}
	}
	return IgnoreStore{Q: st.Q, W: st.Write}, newTestClock(ignoreT0)
}

// inTx runs fn on one write transaction and commits it.
func (s IgnoreStore) inTx(t testing.TB, fn func(q *sqlc.Queries) error) error {
	t.Helper()
	tx, err := s.W.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := fn(s.Q.WithTx(tx)); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return nil
}

func (s IgnoreStore) mustCreate(t testing.TB, in IgnoreInput, now time.Time) IgnoreRecord {
	t.Helper()
	var rec IgnoreRecord
	err := s.inTx(t, func(q *sqlc.Queries) (err error) {
		rec, err = s.Create(context.Background(), q, in, "alice", now)
		return err
	})
	if err != nil {
		t.Fatalf("Create(%+v) = %v", in, err)
	}
	return rec
}

func TestIgnoreStoreCreateAndActive(t *testing.T) {
	t.Parallel()
	s, clk := newIgnoreStore(t, "e1", "e2")
	ctx := testsupport.Context(t)
	rec := s.mustCreate(t, IgnoreInput{
		VulnID: "CVE-2026-0001", EnvID: "e1", Category: "not_affected", Reason: "not reachable",
	}, clk.Now())

	got, err := s.ActiveForEnv(ctx, "e1", clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("ActiveForEnv(e1) = %d ignores, want 1", len(got))
	}
	if g := got[0]; g.ID != rec.ID || g.VulnID != "CVE-2026-0001" || g.EnvID != "e1" || g.Repository != "" || g.Pkg != "" {
		t.Fatalf("ActiveForEnv(e1)[0] = %+v, want the created ignore with an empty package and repository", g)
	}
	other, err := s.ActiveForEnv(ctx, "e2", clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(other) != 0 {
		t.Fatalf("ActiveForEnv(e2) = %+v, want none", other)
	}
}
