// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package backup_test

import (
	"context"
	"testing"

	"github.com/ianglennon/tierplan/internal/store"
)

// A service account travels in a backup with its kind, description and creator, and its API tokens do not: users is
// an Included table and api_tokens an Excluded one (Phase 39 CP-9), so a restored instance holds the account and
// the admin makes new tokens for it (Phase 42 D-01, research A4).
func TestBackupCarriesServiceAccountsWithoutTokens(t *testing.T) {
	f := newExportFixture(t)
	f.exec(t, `INSERT INTO users (id, username, password_hash, instance_admin, created_at, updated_at, password_changed_at) VALUES ('admin-1', 'root', 'x', 1, 1, 1, 1)`)
	f.exec(t, `INSERT INTO users (id, username, password_hash, instance_admin, kind, description, created_by, created_at, updated_at, password_changed_at)
		VALUES ('svc-1', 'ci-bot', '', 0, 'service', 'ci', 'admin-1', 1, 1, 1)`)
	f.exec(t, `INSERT INTO api_tokens (id, owner_id, name, hash, hint, mode, env_scope, created_at, created_by)
		VALUES ('tok-svc', 'svc-1', 'pipeline', ?, 'h', 'write', 'all', 1, 'admin-1')`, []byte("service-token-hash-32-bytes-long"))

	_, file, err := f.export(t, exportPass, testOptions)
	if err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	if _, err := restoreInto(t, file, dataDir, targetVault(t)); err != nil {
		t.Fatalf("restore: %v", err)
	}

	st, err := store.Open(context.Background(), dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	var kind, description, createdBy, hash string
	var admin int
	err = st.Read.QueryRow(`SELECT kind, description, created_by, password_hash, instance_admin FROM users WHERE id = 'svc-1'`).
		Scan(&kind, &description, &createdBy, &hash, &admin)
	if err != nil {
		t.Fatalf("the service account did not survive the restore: %v", err)
	}
	if kind != "service" || description != "ci" || createdBy != "admin-1" || hash != "" || admin != 0 {
		t.Errorf("restored service account = kind %q description %q created_by %q hash %q admin %d, want service, ci, admin-1, empty, 0",
			kind, description, createdBy, hash, admin)
	}
	var human string
	if err := st.Read.QueryRow(`SELECT kind FROM users WHERE id = 'admin-1'`).Scan(&human); err != nil || human != "user" {
		t.Errorf("restored admin kind = %q, %v; want user", human, err)
	}
	var tokens int
	if err := st.Read.QueryRow(`SELECT count(*) FROM api_tokens`).Scan(&tokens); err != nil {
		t.Fatal(err)
	}
	if tokens != 0 {
		t.Errorf("api_tokens holds %d rows after the restore, want 0", tokens)
	}
}
