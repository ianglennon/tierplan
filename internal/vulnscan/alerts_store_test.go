// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"testing"
	"time"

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
