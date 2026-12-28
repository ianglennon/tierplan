// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

//go:build selfupdatetest

// The faults are variables of the whole test binary, so these tests do not run in parallel.

package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/selfupdate/faults"
	"github.com/ianglennon/tierplan/internal/store"
)

func TestFaultExitAfterOneMoreMigration(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	s := open(t, dir)
	before, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v0.5.0", DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { faults.ExitsAfterMigration = false })
	faults.ExitsAfterMigration = true
	// The first start applies the migration and ends, and so does every start after it.
	for range 2 {
		_, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v0.5.1", DataDir: dir})
		if err == nil || !strings.Contains(err.Error(), "test fault") {
			t.Fatalf("error = %v, want the test fault", err)
		}
		if got, err := s.SchemaVersion(ctx); err != nil || got != faults.ExtraVersion {
			t.Fatalf("schema version %d %v, want %d", got, err, faults.ExtraVersion)
		}
		var rows int
		if err := s.Read.QueryRowContext(ctx, "SELECT count(*) FROM selfupdate_test_fault").Scan(&rows); err != nil || rows == 0 {
			t.Fatalf("rows of the fault's table: %d %v", rows, err)
		}
	}
	if len(snapshots(t, dir)) != 1 {
		t.Errorf("snapshots %v, want the one from before the migration", snapshots(t, dir))
	}

	// The version before refuses the database, unless it is put back.
	faults.ExitsAfterMigration = false
	_, err = store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v0.5.0", DataDir: dir})
	if !errors.Is(err, store.ErrDowngrade) {
		t.Fatalf("error = %v, want ErrDowngrade from schema %d", err, before.To)
	}
}

func TestFaultSlowMigration(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	s := open(t, dir)
	if _, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v0.5.0", DataDir: dir}); err != nil {
		t.Fatal(err)
	}

	waits := 0
	old := faults.Timer
	t.Cleanup(func() { faults.SlowMigration, faults.Timer = false, old })
	faults.SlowMigration = true
	faults.Timer = func(time.Duration) <-chan time.Time {
		waits++
		ch := make(chan time.Time, 1)
		ch <- time.Time{}
		return ch
	}
	for range 2 {
		res, err := store.Migrate(ctx, s, store.MigrateOptions{AppVersion: "v0.5.1", DataDir: dir})
		if err != nil || res.To != faults.ExtraVersion {
			t.Fatalf("Migrate: %+v %v", res, err)
		}
		// The server that applied it takes its own database for ready.
		if err := s.Ready(ctx); err != nil {
			t.Fatalf("Ready: %v", err)
		}
	}
	if waits != 1 {
		t.Errorf("waited %d times, want once: only a pending migration is slow", waits)
	}
}
