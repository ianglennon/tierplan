// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package store_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/internal/store/storetest"
)

// A schema-55 database holding an instance admin and an invited user migrates to the latest schema with both rows
// unchanged and every row a human (Phase 42 D-01, D-03, AM-01, AM-02).
func TestServiceAccountColumnsArriveOnA00055Database(t *testing.T) {
	ctx := context.Background()
	s, from := migrateFrom55(t, func(exec func(string, ...any)) {
		exec(`INSERT INTO users (id, username, password_hash, instance_admin, created_at, updated_at, password_changed_at) VALUES ('u-admin', 'ada', 'hash-ada', 1, 1, 1, 1)`)
		exec(`INSERT INTO users (id, username, password_hash, instance_admin, created_at, updated_at, password_changed_at) VALUES ('u-invited', 'bob', '', 0, 2, 2, 2)`)
	})
	if from != 55 {
		t.Fatalf("migrated from %d, want 55", from)
	}
	if v, err := s.SchemaVersion(ctx); err != nil || v != 58 {
		t.Fatalf("SchemaVersion = %d, %v; want 58", v, err)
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

// Each human-only rule of a service account is a fact of the database, so a handler that writes the wrong row is
// refused by raw SQL (Phase 42 D-02, AM-01; threats T-42-02, T-42-03, T-42-04). The errors are matched by substring:
// the CHECK reports "CHECK constraint failed", the triggers their own text, and a BEFORE trigger wins over the CHECK.
func TestServiceAccountInvariantsAreDatabaseFacts(t *testing.T) {
	const (
		checkFailed = "CHECK constraint failed"
		kindFixed   = "users.kind never changes"
		linkRefused = "a service account takes no invite or reset link"
	)
	ctx := context.Background()
	s := storetest.New(t)
	exec := func(q string, args ...any) error {
		_, err := s.Write.ExecContext(ctx, q, args...)
		return err
	}
	mustExec := func(q string, args ...any) {
		t.Helper()
		if err := exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	wantErr := func(t *testing.T, err error, substr string) {
		t.Helper()
		if err == nil {
			t.Fatalf("the write succeeded, want an error containing %q", substr)
		}
		if !strings.Contains(err.Error(), substr) {
			t.Fatalf("error = %v, want it to contain %q", err, substr)
		}
	}

	const insService = `INSERT INTO users (id, username, password_hash, instance_admin, kind, created_at, updated_at, password_changed_at) VALUES (?, ?, ?, ?, 'service', 1, 1, 1)`
	const insHuman = `INSERT INTO users (id, username, password_hash, instance_admin, created_at, updated_at, password_changed_at) VALUES (?, ?, ?, ?, 1, 1, 1)`

	mustExec(insHuman, "admin-1", "root", "argon-hash", 1)
	mustExec(insHuman, "invited-1", "invitee", "", 0)
	mustExec(insService, "svc-1", "ci-bot", "", 0)

	t.Run("a service row with no password and not admin inserts", func(t *testing.T) {
		if err := exec(insService, "svc-ok", "deploy-bot", "", 0); err != nil {
			t.Fatalf("insert: %v", err)
		}
	})
	t.Run("a service row with a password is refused", func(t *testing.T) {
		wantErr(t, exec(insService, "svc-pw", "pw-bot", "x", 0), checkFailed)
	})
	t.Run("a service row as instance admin is refused", func(t *testing.T) {
		wantErr(t, exec(insService, "svc-admin", "admin-bot", "", 1), checkFailed)
	})
	t.Run("an unknown kind is refused", func(t *testing.T) {
		wantErr(t, exec(`INSERT INTO users (id, username, password_hash, kind, created_at, updated_at, password_changed_at) VALUES ('k-1', 'robot', '', 'robot', 1, 1, 1)`), checkFailed)
	})
	t.Run("an update that makes a service row an instance admin is refused", func(t *testing.T) {
		wantErr(t, exec(`UPDATE users SET instance_admin = 1 WHERE id = 'svc-1'`), checkFailed)
	})
	t.Run("an update that gives a service row a password is refused", func(t *testing.T) {
		wantErr(t, exec(`UPDATE users SET password_hash = 'x' WHERE id = 'svc-1'`), checkFailed)
	})
	t.Run("a kind change on an invited human is refused by the trigger", func(t *testing.T) {
		wantErr(t, exec(`UPDATE users SET kind = 'service' WHERE id = 'invited-1'`), kindFixed)
	})
	t.Run("a kind change on an instance admin is refused by the trigger, which fires before the CHECK", func(t *testing.T) {
		wantErr(t, exec(`UPDATE users SET kind = 'service' WHERE id = 'admin-1'`), kindFixed)
	})
	t.Run("a kind change from service to user is refused", func(t *testing.T) {
		wantErr(t, exec(`UPDATE users SET kind = 'user' WHERE id = 'svc-1'`), kindFixed)
	})
	t.Run("writing the same kind again is allowed", func(t *testing.T) {
		if err := exec(`UPDATE users SET kind = 'service', description = 'ci' WHERE id = 'svc-1'`); err != nil {
			t.Fatalf("update: %v", err)
		}
	})

	const insLink = `INSERT INTO user_links (id, user_id, kind, token_hash, created_at, expires_at, created_by) VALUES (?, ?, 'reset', ?, 1, 2, 'admin-1')`
	t.Run("a link for a service account is refused", func(t *testing.T) {
		wantErr(t, exec(insLink, "link-svc", "svc-1", []byte{1}), linkRefused)
	})
	t.Run("a link for a human is allowed", func(t *testing.T) {
		if err := exec(insLink, "link-human", "invited-1", []byte{2}); err != nil {
			t.Fatalf("insert: %v", err)
		}
	})

	t.Run("TombstoneUser on a service account succeeds", func(t *testing.T) {
		n, err := sqlc.New(s.Write).TombstoneUser(ctx, sqlc.TombstoneUserParams{
			DeletedAt: sql.NullInt64{Int64: 9, Valid: true}, UpdatedAt: 9, ID: "svc-1",
		})
		if err != nil || n != 1 {
			t.Fatalf("TombstoneUser = %d, %v; want 1 row", n, err)
		}
		var hash string
		var admin int
		var deleted sql.NullInt64
		if err := s.Write.QueryRowContext(ctx, `SELECT password_hash, instance_admin, deleted_at FROM users WHERE id = 'svc-1'`).Scan(&hash, &admin, &deleted); err != nil {
			t.Fatal(err)
		}
		if hash != "" || admin != 0 || !deleted.Valid {
			t.Errorf("tombstone row = hash %q admin %d deleted %v, want empty, 0 and set", hash, admin, deleted)
		}
	})
}
