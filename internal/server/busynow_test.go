// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"log/slog"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/selfupdate"
	"github.com/ianglennon/tierplan/internal/stackops"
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
		return busyNow(hub, stackops.NewLocks(), nil, &agents.Updater{}, newRestarter(), &applying, dir, slog.New(slog.DiscardHandler))
	}
	if got := read(); len(got) != 0 {
		t.Fatalf("with nothing in progress: %+v, want none", got)
	}
	applying.Store(true)
	if got, want := read(), []selfupdate.Busy{{Kind: selfupdate.BusyRestore, Count: 1}}; !reflect.DeepEqual(got, want) {
		t.Errorf("while a restore is applied: %+v, want %+v", got, want)
	}
}
