// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package storetest_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/storetest"
)

// BenchmarkNew measures what every test that needs a store pays to get one.
func BenchmarkNew(b *testing.B) {
	for b.Loop() {
		storetest.New(b)
	}
}

func TestEveryStoreFromNewIsIndependent(t *testing.T) {
	ctx := context.Background()
	a, b := storetest.New(t), storetest.New(t)

	if _, err := a.Write.ExecContext(ctx,
		`INSERT INTO app_meta (key, value, updated_at) VALUES ('storetest_marker', 'a', 1)`); err != nil {
		t.Fatalf("write to the first store: %v", err)
	}

	var inA, inB int
	if err := a.Read.QueryRowContext(ctx, `SELECT count(*) FROM app_meta WHERE key = 'storetest_marker'`).Scan(&inA); err != nil {
		t.Fatalf("read the first store: %v", err)
	}
	if err := b.Read.QueryRowContext(ctx, `SELECT count(*) FROM app_meta WHERE key = 'storetest_marker'`).Scan(&inB); err != nil {
		t.Fatalf("read the second store: %v", err)
	}
	if inA != 1 || inB != 0 {
		t.Fatalf("marker rows: first store %d (want 1), second store %d (want 0)", inA, inB)
	}
	if a.Path == b.Path {
		t.Fatalf("both stores use %s", a.Path)
	}
}

func TestAStoreFromNewIsFullyMigrated(t *testing.T) {
	ctx := context.Background()
	s := storetest.New(t)

	target, err := store.TargetSchema()
	if err != nil {
		t.Fatalf("target schema: %v", err)
	}
	got, err := s.SchemaVersion(ctx)
	if err != nil {
		t.Fatalf("schema version: %v", err)
	}
	if got != target {
		t.Fatalf("schema version = %d, want the highest migration %d", got, target)
	}

	res, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "test", DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	if res.From != target || res.To != target || res.SnapshotPath != "" {
		t.Fatalf("second migrate = %+v, want nothing applied at version %d", res, target)
	}
}

func TestTheDatabaseFileOfANewStoreIsReadableOnlyByItsOwner(t *testing.T) {
	s := storetest.New(t)

	info, err := os.Stat(s.Path)
	if err != nil {
		t.Fatalf("stat the database: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("database mode = %o, want 600", mode)
	}
}

func TestNewIsSafeFromParallelTests(t *testing.T) {
	for i := range 8 {
		t.Run(fmt.Sprintf("writer %d", i), func(t *testing.T) {
			t.Parallel()
			s := storetest.New(t)
			if _, err := s.Write.ExecContext(context.Background(),
				`INSERT INTO app_meta (key, value, updated_at) VALUES ('storetest_marker', ?, 1)`, i); err != nil {
				t.Fatalf("write: %v", err)
			}
		})
	}
}

// ExecUnchecked forces one row the CHECK constraints would refuse, and switches the checks on again: a plain write
// straight after still fails, so nothing leaks to later statements on the single writer connection (Phase 42 D-08).
func TestExecUnchecked(t *testing.T) {
	ctx := context.Background()
	s := storetest.New(t)
	const ins = `INSERT INTO users (id, username, password_hash, instance_admin, kind, created_at, updated_at, password_changed_at) VALUES (?, ?, '', 0, 'service', 1, 1, 1)`
	for _, id := range []string{"svc-1", "svc-2"} {
		if _, err := s.Write.ExecContext(ctx, ins, id, "name-"+id); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}

	storetest.ExecUnchecked(t, s, `UPDATE users SET instance_admin = 1 WHERE id = ?`, "svc-1")

	var admin int
	if err := s.Write.QueryRowContext(ctx, `SELECT instance_admin FROM users WHERE id = 'svc-1'`).Scan(&admin); err != nil {
		t.Fatal(err)
	}
	if admin != 1 {
		t.Fatalf("instance_admin on svc-1 = %d, want 1 (the CHECK was ignored)", admin)
	}

	_, err := s.Write.ExecContext(ctx, `UPDATE users SET instance_admin = 1 WHERE id = 'svc-2'`)
	if err == nil || !strings.Contains(err.Error(), "CHECK constraint failed") {
		t.Fatalf("a plain update after ExecUnchecked = %v, want a CHECK constraint failure (the pragma must be off again)", err)
	}
}
