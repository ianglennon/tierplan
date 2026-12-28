// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package janitor

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// A janitor run hands the request that asked to the job hub (plan 49-15, JOB-04, JOB-01, D-08, D-22), so a token's runs are
// counted as its own and a requested run never removes anything without its row. A run on schedule has no request behind it.

// cleanNow is a run a person or a token asks for, and nightly is one the schedule starts.
var (
	cleanNow = RunRequest{EnvID: "env-1", Trigger: TriggerManual, Actor: "ada", Owner: "user:u1", Ticked: ticked("c1")}
	nightly  = RunRequest{EnvID: "env-1", Trigger: TriggerSchedule, Actor: "TierPlan", Owner: "system:janitor:env-1", All: true}
)

func TestStartHandsTheRequestOn(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		req   RunRequest
		asked bool
	}{
		"a run a token asks for": {cleanNow, true},
		"a run on schedule":      {nightly, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			run, _, hub := newRunner(t, newFakeEngine(5))
			q := &jobs.Request{TokenID: "tok-1"}
			ctx, want, ids := testsupport.Context(t), "", []string(nil)
			if tc.asked {
				ctx, want = jobs.WithRequest(ctx, q), "tok-1"
			}

			started, err := run.Start(ctx, tc.req)
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			if tc.asked {
				ids = []string{started.JobID}
			}
			job, err := hub.Wait(testsupport.Context(t), started.JobID)
			if err != nil {
				t.Fatal(err)
			}
			if job.TokenID != want {
				t.Errorf("the job's token = %q, want %q", job.TokenID, want)
			}
			if got := q.JobIDs(); !slices.Equal(got, ids) {
				t.Errorf("the request's jobs = %v, want %v", got, ids)
			}
		})
	}
}

// noRecord is a Persister that can write no start.
type noRecord struct{}

func (noRecord) Started(context.Context, jobs.Job) error {
	return errors.New("the database is read-only")
}

func (noRecord) Ended(context.Context, jobs.Job) error { return nil }

// A requested run whose row cannot be written is refused, leaves no job, no lock and nothing in the run history,
// and removes nothing. A run on schedule goes on all the same (D-08).
func TestStartNotRecordedLeavesNothing(t *testing.T) {
	t.Parallel()
	unrecorded := func(t *testing.T) (*Runner, *fakeEngine, *stackops.Locks, *jobs.Hub) {
		t.Helper()
		eng := newFakeEngine(5)
		run, locks, _ := newRunner(t, eng)
		hub := jobs.New(jobs.Options{Store: noRecord{}})
		t.Cleanup(hub.Close)
		run.Jobs = hub
		return run, eng, locks, hub
	}

	t.Run("a run a token asks for", func(t *testing.T) {
		t.Parallel()
		run, eng, locks, hub := unrecorded(t)
		log := audited(run)
		q := &jobs.Request{TokenID: "tok-1"}

		started, err := run.Start(jobs.WithRequest(testsupport.Context(t), q), cleanNow)
		if !errors.Is(err, jobs.ErrNotRecorded) || started != (Started{}) {
			t.Fatalf("Start = %+v, %v; want jobs.ErrNotRecorded and no run", started, err)
		}
		if !q.NotRecorded() {
			t.Error("the request does not say its start was not recorded")
		}
		if left := hub.List(func(jobs.Job) bool { return true }); len(left) != 0 {
			t.Errorf("the hub holds %+v, want no job", left)
		}
		if held, ok := locks.Held("env-1"); ok {
			t.Errorf("the environment's lock is still held by %+v", held)
		}
		runs, err := run.Store.ListRuns(testsupport.Context(t), "env-1", 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(runs) != 0 {
			t.Errorf("runs on record = %+v, want none", runs)
		}
		if rows := log.rows(); len(rows) != 0 {
			t.Errorf("audit rows = %+v, want none", rows)
		}
		if got := eng.removedIDs(); len(got) != 0 {
			t.Errorf("removed = %v, want nothing", got)
		}
	})

	t.Run("a run on schedule", func(t *testing.T) {
		t.Parallel()
		run, eng, _, hub := unrecorded(t)

		started, err := run.Start(testsupport.Context(t), nightly)
		if err != nil {
			t.Fatalf("a scheduled run whose row cannot be written: %v, want it started", err)
		}
		job, err := hub.Wait(testsupport.Context(t), started.JobID)
		if err != nil {
			t.Fatal(err)
		}
		if job.State != jobs.JobDone || job.TokenID != "" {
			t.Errorf("job = %s of token %q, want done with no token", job.State, job.TokenID)
		}
		if got := eng.removedIDs(); !slices.Equal(got, []string{"c1", "c2", "c3"}) {
			t.Errorf("removed = %v, want c1 c2 c3", got)
		}
	})
}

// stuckStore cannot take a run off the record.
type stuckStore struct{ RunStore }

func (stuckStore) DiscardRun(context.Context, string) error { return errNoStore }

// A refused run that cannot be taken off the record is ended as failed, so it never reads as going on.
func TestStartRefusedAndNotDiscardedEndsFailed(t *testing.T) {
	t.Parallel()
	run, _, _ := newRunner(t, newFakeEngine(5))
	hub := jobs.New(jobs.Options{Store: noRecord{}})
	t.Cleanup(hub.Close)
	run.Jobs, run.Store = hub, stuckStore{run.Store}

	if _, err := run.Start(jobs.WithRequest(testsupport.Context(t), &jobs.Request{}), cleanNow); !errors.Is(err, jobs.ErrNotRecorded) {
		t.Fatalf("Start = %v, want jobs.ErrNotRecorded", err)
	}
	runs, err := run.Store.ListRuns(testsupport.Context(t), "env-1", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].State != StateFailed || runs[0].Reason != ReasonRunFailed {
		t.Errorf("runs on record = %+v, want one failed run", runs)
	}
}

// A scheduled run the hub refuses stays on record as failed: nobody was there to be told.
func TestScheduledStartRefusedStaysOnRecord(t *testing.T) {
	t.Parallel()
	run, _, hub := newRunner(t, newFakeEngine(5))
	hub.Close()

	if _, err := run.Start(testsupport.Context(t), nightly); err == nil {
		t.Fatal("a closed hub started a run")
	}
	runs, err := run.Store.ListRuns(testsupport.Context(t), "env-1", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].State != StateFailed {
		t.Errorf("runs on record = %+v, want one failed run", runs)
	}
}

// DiscardRun takes only a run that never got a job and has not ended.
func TestDiscardRunTakesOnlyARunThatNeverStarted(t *testing.T) {
	t.Parallel()
	f := newRetentionFix(t)
	ctx := testsupport.Context(t)
	f.add(t, "env-1", "ended", StatePartial, f.now)
	f.add(t, "env-1", "going", StateRunning, f.now)
	if err := f.s.SetState(ctx, "going", StateRunning, "job-1"); err != nil {
		t.Fatal(err)
	}
	f.add(t, "env-1", "refused", StateRunning, f.now)

	for _, id := range []string{"ended", "going"} {
		if err := f.s.DiscardRun(ctx, id); !errors.Is(err, ErrRunNotFound) {
			t.Errorf("DiscardRun(%s) = %v, want ErrRunNotFound", id, err)
		}
	}
	if err := f.s.DiscardRun(ctx, "refused"); err != nil {
		t.Errorf("DiscardRun of a run that never started = %v", err)
	}
	if got := f.ids(t, "env-1"); !slices.Equal(got, []string{"going", "ended"}) {
		t.Errorf("runs left = %v, want going and ended", got)
	}
}

// A run the hub refuses because job starts are held (D-10) did not happen: a scheduled one leaves no failed run, as a
// requested one leaves none, and the next one that is allowed to start works.
func TestStartWhileHeldLeavesNothing(t *testing.T) {
	t.Parallel()
	for name, req := range map[string]RunRequest{"a run on schedule": nightly, "a run a person asks for": cleanNow} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			eng := newFakeEngine(5)
			run, locks, hub := newRunner(t, eng)
			log := audited(run)
			ctx := testsupport.Context(t)
			hub.HoldStarts()

			started, err := run.Start(ctx, req)
			if !errors.Is(err, jobs.ErrHeld) || started != (Started{}) {
				t.Fatalf("Start while held = %+v, %v; want jobs.ErrHeld and no run", started, err)
			}
			runs, err := run.Store.ListRuns(ctx, "env-1", 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(runs) != 0 {
				t.Errorf("runs on record = %+v, want none", runs)
			}
			if rows := log.rows(); len(rows) != 0 {
				t.Errorf("audit rows = %+v, want none", rows)
			}
			if held, ok := locks.Held("env-1"); ok {
				t.Errorf("the environment's lock is still held by %+v", held)
			}
			if got := eng.removedIDs(); len(got) != 0 {
				t.Errorf("removed = %v, want nothing", got)
			}

			hub.ReleaseStarts()
			if rec, _ := finished(t, run, hub, req); rec.State != StateCompleted {
				t.Errorf("the run after the release = %s %s, want completed", rec.State, rec.Reason)
			}
		})
	}
}
