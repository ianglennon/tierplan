// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package store_test

import (
	"context"
	"testing"
)

// A schema-55 database holding an instance admin and an invited user migrates to 56 with both rows unchanged and
// every row a human (Phase 42 D-01, D-03, AM-01, AM-02).
func TestServiceAccountColumnsArriveOnA00055Database(t *testing.T) {
	ctx := context.Background()
	s, from := migrateFrom55(t, func(exec func(string, ...any)) {
		exec(`INSERT INTO users (id, username, password_hash, instance_admin, created_at, updated_at, password_changed_at) VALUES ('u-admin', 'ada', 'hash-ada', 1, 1, 1, 1)`)
		exec(`INSERT INTO users (id, username, password_hash, instance_admin, created_at, updated_at, password_changed_at) VALUES ('u-invited', 'bob', '', 0, 2, 2, 2)`)
	})
	if from != 55 {
		t.Fatalf("migrated from %d, want 55", from)
	}
	if v, err := s.SchemaVersion(ctx); err != nil || v != 56 {
		t.Fatalf("SchemaVersion = %d, %v; want 56", v, err)
	}

	type row struct {
		username, hash, kind, description, createdBy string
		admin                                        int
	}
	read := func(id string) row {
		t.Helper()
		var r row
		err := s.Write.QueryRowContext(ctx, `SELECT username, password_hash, instance_admin, kind, description, created_by FROM users WHERE id = ?`, id).
			Scan(&r.username, &r.hash, &r.admin, &r.kind, &r.description, &r.createdBy)
		if err != nil {
			t.Fatalf("read %s: %v", id, err)
		}
		return r
	}

	if got, want := read("u-admin"), (row{"ada", "hash-ada", "user", "", "", 1}); got != want {
		t.Errorf("admin row = %+v, want %+v", got, want)
	}
	if got, want := read("u-invited"), (row{"bob", "", "user", "", "", 0}); got != want {
		t.Errorf("invited row = %+v, want %+v", got, want)
	}
}
