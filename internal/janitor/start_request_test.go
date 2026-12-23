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

// A requested run whose row cannot be written is refused, leaves no job and no lock, is on record as failed and removes
// nothing. A run on schedule goes on all the same (D-08).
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
		if len(runs) != 1 || runs[0].State != StateFailed || runs[0].Reason != ReasonRunFailed || runs[0].JobID != "" {
			t.Errorf("runs on record = %+v, want one failed run with no job", runs)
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
