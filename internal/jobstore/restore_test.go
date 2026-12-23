// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package jobstore_test

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
)

// The record of a restore of a backup (D-30): the restoring process starts the job, and the start after it writes the end.

// restoreStarted is when the swap of these tests happened, a while before the start that writes the end.
var restoreStarted = clock.Add(-time.Minute)

// restoreRunning is the job of a restore as the process that accepted it recorded it.
func restoreRunning(id string) jobs.Job {
	return jobs.Job{
		ID: id, Kind: "backup_restore", State: jobs.JobRunning, CreatedAt: restoreStarted,
		Items: []jobs.Item{{ID: jobstore.RestoreItemID, Label: "Restore the backup", State: jobs.ItemWaiting}},
	}
}

// checkRestoreJob fails unless the record reads the job of a restore ended in that state, with its one item.
func checkRestoreJob(t *testing.T, s *jobstore.Store, id, state, itemState, code string) jobs.Job {
	t.Helper()
	job := get(t, s, id)
	if job.Kind != "backup_restore" || job.State != state || job.EnvID != "" || job.Owner != "" || job.TokenID != "" {
		t.Errorf("job = kind %q state %q env %q owner %q token %q, want a %s restore that is nobody's", job.Kind, job.State, job.EnvID, job.Owner, job.TokenID, state)
	}
	if !job.CreatedAt.Equal(restoreStarted) || !job.FinishedAt.Equal(clock) {
		t.Errorf("created %v, finished %v; want the restore's start and the time of the write", job.CreatedAt, job.FinishedAt)
	}
	if len(job.Items) != 1 {
		t.Fatalf("items = %+v, want one", job.Items)
	}
	it := job.Items[0]
	if it.ID != jobstore.RestoreItemID || it.Label != "Restore the backup" || it.State != itemState || it.Code != code {
		t.Errorf("item = %+v, want %s with the code %q", it, itemState, code)
	}
	return job
}

// After a good start the restored database holds no row, so done is inserted. A row that is there means the database is the
// one from before the restore, and it keeps what it says: done would be a lie.
func TestRestoreDoneOnlyInserts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("no row", func(t *testing.T) {
		t.Parallel()
		s, st := newStore(t)
		if err := s.RestoreDone(ctx, "job-1", "backup_restore", "Restore the backup", restoreStarted); err != nil {
			t.Fatal(err)
		}
		checkRestoreJob(t, s, "job-1", jobs.JobDone, jobs.ItemDone, "")
		before := columns(t, st)
		if err := s.RestoreDone(ctx, "job-1", "backup_restore", "Restore the backup", restoreStarted.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if after := columns(t, st); !reflect.DeepEqual(after, before) {
			t.Errorf("a second write changed the row:\n%v\nwant\n%v", after, before)
		}
	})

	for name, end := range map[string]func(*testing.T, *jobstore.Store){
		"a row still running": func(*testing.T, *jobstore.Store) {},
		"a row marked interrupted": func(t *testing.T, s *jobstore.Store) {
			if _, err := s.MarkInterrupted(ctx); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, st := newStore(t)
			record(t, s, restoreRunning("job-1"))
			end(t, s)
			before := columns(t, st)
			if err := s.RestoreDone(ctx, "job-1", "backup_restore", "Restore the backup", restoreStarted); err != nil {
				t.Fatal(err)
			}
			if after := columns(t, st); !reflect.DeepEqual(after, before) {
				t.Errorf("done changed a row that was there:\n%v\nwant\n%v", after, before)
			}
		})
	}
}

// After a rollback the database is the one from before the restore, whose row reads running or interrupted: it must read
// failed, whatever it said (D-30).
func TestRestoreRolledBackOverwrites(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, prepare := range map[string]func(*testing.T, *jobstore.Store){
		"no row":              func(*testing.T, *jobstore.Store) {},
		"a row still running": func(t *testing.T, s *jobstore.Store) { record(t, s, restoreRunning("job-1")) },
		"a row marked interrupted": func(t *testing.T, s *jobstore.Store) {
			record(t, s, restoreRunning("job-1"))
			if _, err := s.MarkInterrupted(ctx); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, _ := newStore(t)
			prepare(t, s)
			if err := s.RestoreRolledBack(ctx, "job-1", "backup_restore", "Restore the backup", restoreStarted); err != nil {
				t.Fatal(err)
			}
			job := checkRestoreJob(t, s, "job-1", jobs.JobFailed, jobs.ItemFailed, "restore_rolled_back")
			want := "The restored database could not start, so TierPlan went back to the snapshot it took before the restore. The previous state is running."
			if job.Items[0].Message != want {
				t.Errorf("message = %q, want %q", job.Items[0].Message, want)
			}
			// What comes after, a marking of interrupted rows included, leaves it.
			if n, err := s.MarkInterrupted(ctx); err != nil || n != 0 {
				t.Errorf("MarkInterrupted = %d, %v; want nothing left running", n, err)
			}
		})
	}
}

// A database that cannot be written is an error for the caller to log.
func TestRestoreOutcomeThatCannotBeWritten(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, st := newStore(t)
	exec(t, st, `CREATE TRIGGER no_jobs BEFORE INSERT ON jobs BEGIN SELECT RAISE(ABORT, 'test: no jobs'); END`)
	if err := s.RestoreDone(ctx, "job-1", "backup_restore", "Restore the backup", restoreStarted); err == nil {
		t.Error("RestoreDone = nil, want the database's error")
	}
	if err := s.RestoreRolledBack(ctx, "job-1", "backup_restore", "Restore the backup", restoreStarted); err == nil {
		t.Error("RestoreRolledBack = nil, want the database's error")
	}
}
