// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package jobstore_test

import (
	"context"
	"database/sql"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// The record of an update of TierPlan (Phase 52, D-15, D-39): the old server writes the job before the snapshot, and
// whichever server runs afterwards writes its end into whichever database is live.

// updateFinished is when the update of these tests ended, which is before the write of it.
var updateFinished = clock.Add(-10 * time.Second)

func updateJob() jobstore.UpdateJob {
	return jobstore.UpdateJob{ID: "job-u", Owner: "user:u-1", StartedAt: restoreStarted}
}

// inTx runs f in a write transaction, which it commits or rolls back.
func inTx(t *testing.T, st *store.Store, commit bool, f func(*sql.Tx) error) {
	t.Helper()
	tx, err := st.Write.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := f(tx); err != nil {
		t.Fatal(err)
	}
	if commit {
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
}

func startUpdate(t *testing.T, s *jobstore.Store, st *store.Store, commit bool) {
	t.Helper()
	inTx(t, st, commit, func(tx *sql.Tx) error { return s.UpdateStarted(context.Background(), tx, updateJob()) })
}

func endUpdate(t *testing.T, s *jobstore.Store, st *store.Store, res selfupdatewire.Result) {
	t.Helper()
	inTx(t, st, true, func(tx *sql.Tx) error { return s.UpdateEnded(context.Background(), tx, updateJob(), res) })
}

func TestUpdateStarted(t *testing.T) {
	t.Parallel()

	t.Run("committed", func(t *testing.T) {
		t.Parallel()
		s, st := newStore(t)
		startUpdate(t, s, st, true)
		job := get(t, s, "job-u")
		if job.Kind != "self_update" || job.State != jobs.JobRunning || job.EnvID != "" || job.Owner != "user:u-1" || job.TokenID != "" {
			t.Errorf("job = kind %q state %q env %q owner %q token %q, want a running self_update of user:u-1 without an environment",
				job.Kind, job.State, job.EnvID, job.Owner, job.TokenID)
		}
		if !job.CreatedAt.Equal(restoreStarted) || !job.FinishedAt.IsZero() {
			t.Errorf("created %v, finished %v; want the start of the update and no end", job.CreatedAt, job.FinishedAt)
		}
		if len(job.Items) != 1 {
			t.Fatalf("items = %+v, want one", job.Items)
		}
		if it := job.Items[0]; it.ID != jobstore.SelfUpdateItemID || it.Label != jobstore.SelfUpdateItemLabel || it.State != jobs.ItemRunning {
			t.Errorf("item = %+v, want the running item of an update", it)
		}
	})

	t.Run("rolled back with the transaction", func(t *testing.T) {
		t.Parallel()
		s, st := newStore(t)
		startUpdate(t, s, st, false)
		if _, ok, err := s.Get(context.Background(), "job-u"); ok || err != nil {
			t.Errorf("Get = %v, %v; want no job", ok, err)
		}
	})
}

func TestUpdateEnded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	ends := []struct {
		name             string
		outcome          selfupdatewire.Outcome
		reason           selfupdatewire.Reason
		state, itemState string
		code             string
	}{
		{"updated", selfupdatewire.OutcomeUpdated, "", jobs.JobDone, jobs.ItemDone, ""},
		{"rolled back", selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited, jobs.JobFailed, jobs.ItemFailed, "exited"},
		{"failed", selfupdatewire.OutcomeFailed, selfupdatewire.ReasonServerStopped, jobs.JobFailed, jobs.ItemFailed, "server_stopped"},
		{"unknown reason", selfupdatewire.OutcomeFailed, "canary: engine said no", jobs.JobFailed, jobs.ItemFailed, "unknown"},
		{"no reason", selfupdatewire.OutcomeFailed, "", jobs.JobFailed, jobs.ItemFailed, "unknown"},
	}
	before := map[string]func(*testing.T, *jobstore.Store, *store.Store){
		"no row":        func(*testing.T, *jobstore.Store, *store.Store) {},
		"a row running": func(t *testing.T, s *jobstore.Store, st *store.Store) { startUpdate(t, s, st, true) },
		"a row interrupted": func(t *testing.T, s *jobstore.Store, st *store.Store) {
			startUpdate(t, s, st, true)
			if n, err := s.MarkInterrupted(ctx); err != nil || n != 1 {
				t.Fatalf("MarkInterrupted = %d, %v; want the one job", n, err)
			}
		},
	}
	for _, end := range ends {
		for name, prepare := range before {
			t.Run(end.name+" over "+name, func(t *testing.T) {
				t.Parallel()
				s, st := newStore(t)
				prepare(t, s, st)
				res := selfupdatewire.Result{Outcome: end.outcome, Reason: end.reason, FinishedAt: updateFinished}
				endUpdate(t, s, st, res)

				job := get(t, s, "job-u")
				if job.Kind != "self_update" || job.State != end.state || job.EnvID != "" || job.Owner != "user:u-1" {
					t.Errorf("job = kind %q state %q env %q owner %q, want a %s self_update of user:u-1", job.Kind, job.State, job.EnvID, job.Owner, end.state)
				}
				if !job.CreatedAt.Equal(restoreStarted) || !job.FinishedAt.Equal(updateFinished) {
					t.Errorf("created %v, finished %v; want the start and the end of the update", job.CreatedAt, job.FinishedAt)
				}
				if len(job.Items) != 1 {
					t.Fatalf("items = %+v, want one", job.Items)
				}
				it := job.Items[0]
				if it.ID != jobstore.SelfUpdateItemID || it.Label != jobstore.SelfUpdateItemLabel || it.State != end.itemState || it.Code != end.code {
					t.Errorf("item = %+v, want %s with the code %q", it, end.itemState, end.code)
				}
				if (end.itemState == jobs.ItemFailed) != (it.Message != "") {
					t.Errorf("message = %q; want one for a failed item only", it.Message)
				}

				row := columns(t, st)
				if strings.Contains(strings.Join(row, "\n"), "canary") {
					t.Errorf("the row holds the text of an unknown reason: %v", row)
				}
				endUpdate(t, s, st, res)
				if again := columns(t, st); !reflect.DeepEqual(again, row) {
					t.Errorf("a second write changed the row:\n%v\nwant\n%v", again, row)
				}
			})
		}
	}

	t.Run("no end time", func(t *testing.T) {
		t.Parallel()
		s, st := newStore(t)
		endUpdate(t, s, st, selfupdatewire.Result{Outcome: selfupdatewire.OutcomeUpdated})
		if job := get(t, s, "job-u"); !job.FinishedAt.Equal(clock) {
			t.Errorf("finished %v, want the time of the write %v", job.FinishedAt, clock)
		}
	})

	t.Run("a job of another kind is left alone", func(t *testing.T) {
		t.Parallel()
		s, st := newStore(t)
		other := restoreRunning("job-u")
		other.CreatedAt = restoreStarted.Add(-time.Hour)
		record(t, s, other)
		row := columns(t, st)
		endUpdate(t, s, st, selfupdatewire.Result{Outcome: selfupdatewire.OutcomeFailed, FinishedAt: updateFinished})
		if after := columns(t, st); !reflect.DeepEqual(after, row) {
			t.Errorf("the job of a restore changed:\n%v\nwant\n%v", after, row)
		}
	})
}
