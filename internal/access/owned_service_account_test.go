// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package access_test

import (
	"database/sql"
	"errors"
	"slices"
	"testing"

	"github.com/ianglennon/tierplan/internal/access"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// addServiceAccount inserts a users row of kind 'service'.
func (f *ownedFixture) addServiceAccount(t *testing.T, id string) {
	t.Helper()
	f.exec(t, `INSERT INTO users (id, username, password_hash, kind, created_at, updated_at, password_changed_at) VALUES (?, ?, '', 'service', 1, 1, 1)`, id, id)
}

// TestServiceAccountNeverOwnsAnAutomation proves D-12 at the points that decide: the eligibility list, the transfer and
// the register call each refuse a service account that holds the environment Admin role, so the rule does not rest on
// the picker hiding it.
func TestServiceAccountNeverOwnsAnAutomation(t *testing.T) {
	f := eligibilityFixture(t)
	f.addServiceAccount(t, "deploy-bot")
	f.assign(t, "deploy-bot", "admin", "env-a")

	// The picker lists the qualifying humans and not the service account that would otherwise qualify.
	got, err := f.svc.EligibleOwners(f.ctx, kindTestSync, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if g := usernames(got); !slices.Equal(g, []string{"bob", "grace", "heidi"}) {
		t.Fatalf("eligible = %v, want the three humans only", g)
	}

	// A direct transfer to the service account's ID is refused and the owner is unchanged.
	if err := f.svc.TransferOwned(f.ctx, testAdmin, kindTestSync, "r1", "deploy-bot"); !errors.Is(err, access.ErrNotEligible) {
		t.Fatalf("transfer to a service account = %v, want ErrNotEligible", err)
	}
	if o := f.ownerOf(t, kindTestSync, "r1"); o != "alice" {
		t.Fatalf("owner = %s after a refused transfer, want alice", o)
	}
	if n := f.auditCount(t, "owner.transferred"); n != 0 {
		t.Fatalf("owner.transferred entries = %d after a refused transfer, want none", n)
	}

	// Registering an automation with the service account as owner writes nothing.
	res := access.OwnedResource{Kind: kindTestSync, ResourceID: "r2", EnvID: "env-a", Name: "Sync r2", OwnerID: "deploy-bot"}
	tx, err := f.st.Write.BeginTx(f.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	q := f.st.Q.WithTx(tx)
	if err := f.svc.RegisterOwnedTx(f.ctx, tx, q, res); !errors.Is(err, access.ErrOwnerLacksPermission) {
		t.Fatalf("register with a service owner = %v, want ErrOwnerLacksPermission", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM owned_resources WHERE resource_id = 'r2'`); n != 0 {
		t.Fatalf("%d owned rows written for a refused register, want 0", n)
	}

	// A human with the same grant is still accepted, so the refusal is about the kind and not the setup.
	f.inTx(t, func(tx *sql.Tx, q *sqlc.Queries) error {
		return f.svc.RegisterOwnedTx(f.ctx, tx, q, access.OwnedResource{Kind: kindTestSync, ResourceID: "r3", EnvID: "env-a", Name: "Sync r3", OwnerID: "heidi"})
	})
	if o := f.ownerOf(t, kindTestSync, "r3"); o != "heidi" {
		t.Fatalf("owner of r3 = %s, want heidi", o)
	}
}
