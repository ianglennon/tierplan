// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"log/slog"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/backup"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/selfupdate"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/vault"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// A restore that is being applied has no job, no marker and no requested restart for the first and longest part of it,
// and the wizard's never has a job. It is one pending restore from the moment it is applied (D-19).
func TestBusyNowCountsARestoreBeingApplied(t *testing.T) {
	t.Parallel()
	hub := jobs.New(jobs.Options{})
	t.Cleanup(hub.Close)
	var applying atomic.Bool
	dir := t.TempDir()
	read := func() []selfupdate.Busy {
		return busyNow(hub, stackops.NewLocks(), nil, &agents.Updater{}, &backup.Scheduler{}, newRestarter(), &applying, dir, slog.New(slog.DiscardHandler))
	}
	if got := read(); len(got) != 0 {
		t.Fatalf("with nothing in progress: %+v, want none", got)
	}
	applying.Store(true)
	if got, want := read(), []selfupdate.Busy{{Kind: selfupdate.BusyRestore, Count: 1}}; !reflect.DeepEqual(got, want) {
		t.Errorf("while a restore is applied: %+v, want %+v", got, want)
	}
}

// A scheduled backup is no job and holds no lock, and one that an update cuts off is not made up for (B-WR-01).
func TestBusyNowCountsAScheduledBackup(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(testsupport.Context(t))
	defer cancel()
	dir := t.TempDir()
	st, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	log := slog.New(slog.DiscardHandler)
	if _, err := store.Migrate(ctx, st, store.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}
	vlt, err := vault.LoadOrCreate("", dir, log)
	if err != nil {
		t.Fatal(err)
	}
	pass := "a passphrase of a test"
	aud := audit.NewWriter(st, vlt, log, nil)
	if _, err := backup.SaveSchedule(ctx, st, vlt, aud, audit.Actor{Type: audit.ActorUser, ID: "u1", Name: "admin"}, backup.ScheduleInput{
		Enabled: true, Frequency: "daily", TimeUTC: "03:00", Keep: 7, Passphrase: &pass,
	}); err != nil {
		t.Fatal(err)
	}

	// The timer fires at once, and the run then stands still where it asks what time it is.
	var fired atomic.Bool
	begun, goOn := make(chan struct{}), make(chan struct{})
	var once sync.Once
	backups := &backup.Scheduler{
		Store: st, Vault: vlt, Audit: aud, Dir: t.TempDir(), DataDir: dir, Log: log,
		Now: func() time.Time {
			if fired.Load() {
				once.Do(func() { close(begun); <-goOn })
			}
			return time.Date(2027, 1, 2, 2, 0, 0, 0, time.UTC)
		},
		NewTimer: func(time.Duration) (<-chan time.Time, func() bool) {
			c := make(chan time.Time, 1)
			if !fired.Swap(true) {
				c <- time.Time{}
			}
			return c, func() bool { return true }
		},
	}
	hub := jobs.New(jobs.Options{})
	t.Cleanup(hub.Close)
	var applying atomic.Bool
	read := func() []selfupdate.Busy {
		return busyNow(hub, stackops.NewLocks(), nil, &agents.Updater{}, backups, newRestarter(), &applying, dir, log)
	}
	if got := read(); len(got) != 0 {
		t.Fatalf("before the run: %+v, want none", got)
	}
	ended := make(chan struct{})
	go func() { backups.Run(ctx); close(ended) }()
	<-begun
	if got, want := read(), []selfupdate.Busy{{Kind: selfupdate.BusyBackup, Count: 1}}; !reflect.DeepEqual(got, want) {
		t.Errorf("while it is made: %+v, want %+v", got, want)
	}
	cancel()
	close(goOn)
	<-ended
	if got := read(); len(got) != 0 {
		t.Errorf("after it: %+v, want none", got)
	}
}
