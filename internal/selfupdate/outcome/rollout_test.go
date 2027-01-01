// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package outcome_test

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/selfupdate/outcome"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// toldClock stands at the time the outcomes are told at.
type toldClock struct{}

func (toldClock) Now() time.Time                       { return toldAt }
func (toldClock) After(time.Duration) <-chan time.Time { return nil }

// follower is the rollout behind the record of an update: the real store of the rollouts, when it has one, with what it
// was told of kept and, when fail is set, an error after the store has written.
type follower struct {
	t     *testing.T
	f     *fixture
	store *rollout.Store
	fail  error

	begun []rollout.Start
	ended []ended
}

type ended struct {
	updateID string
	outcome  selfupdatewire.Outcome
	at       time.Time
}

func (w *follower) Begin(ctx context.Context, tx *sql.Tx, st rollout.Start) error {
	w.begun = append(w.begun, st)
	if w.store != nil {
		if err := w.store.Begin(ctx, tx, st); err != nil {
			return err
		}
	}
	return w.fail
}

func (w *follower) ServerEnded(
	ctx context.Context, tx *sql.Tx, updateID string, o selfupdatewire.Outcome, at time.Time,
) error {
	w.ended = append(w.ended, ended{updateID, o, at})
	// What is told of is written in the same transaction: seen by it, and by nobody else before it is committed.
	const told = `SELECT count(*) FROM audit_log WHERE action <> 'update.started' AND action LIKE 'update.%'`
	var inside, outside int
	if err := tx.QueryRowContext(ctx, told).Scan(&inside); err != nil {
		return err
	}
	if err := w.f.deps.Store.Read.QueryRowContext(ctx, told).Scan(&outside); err != nil {
		return err
	}
	if inside != outside+1 {
		w.t.Errorf("the transaction sees %d outcomes and others %d: the rollout is not told in the outcome's own", inside, outside)
	}
	if w.store != nil {
		if err := w.store.ServerEnded(ctx, tx, updateID, o, at); err != nil {
			return err
		}
	}
	return w.fail
}

// follow puts a rollout behind the fixture's records.
func (f *fixture) follow(t *testing.T) *follower {
	t.Helper()
	w := &follower{t: t, f: f, store: rollout.NewStore(f.deps.Store).WithAudit(f.deps.Audit).WithClock(toldClock{})}
	f.deps.Rollout = w
	return w
}

// startWithRollout is start with a list of one proxy to update behind it.
func startWithRollout(updateID string) outcome.Start {
	s := start(updateID)
	s.RolloutJobID = "rollout-" + updateID
	s.Rows = &[]rollout.Row{{
		EnvID: "env-1", EnvName: "canary-environment", Kind: rollout.KindProxy, NodeID: "node-1", ToVersion: toRelease.Version,
	}}
	return s
}

// run is the rollout of the update, and false when there is none.
func (w *follower) run(t *testing.T, updateID string) (rollout.Run, bool) {
	t.Helper()
	run, found, err := w.store.RunByUpdate(context.Background(), nil, updateID)
	if err != nil {
		t.Fatal(err)
	}
	return run, found
}

func (w *follower) wantState(t *testing.T, updateID string, want rollout.RunState) {
	t.Helper()
	if run, found := w.run(t, updateID); !found || run.State != want {
		t.Errorf("the rollout of %s is %q (found %t), want %q", updateID, run.State, found, want)
	}
}

var errHook = errors.New("the rollout could not be written")

// The run and its rows are written in the transaction that records the start of the server's update: both or neither.
func TestBeginIsAllOrNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("a rollout that cannot be recorded leaves no update", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		w := f.follow(t)
		w.fail = errHook // after the run and its rows are written
		if err := outcome.Begin(ctx, f.deps, startWithRollout("up-1")); !errors.Is(err, errHook) {
			t.Fatalf("Begin = %v, want the rollout's error", err)
		}
		f.wantActions(t)
		f.wantPending(t, "")
		for _, id := range []string{"job-up-1", "rollout-up-1"} {
			if job, there := f.job(t, id); there {
				t.Errorf("there is the job %+v", job)
			}
		}
		if run, found := w.run(t, "up-1"); found {
			t.Errorf("there is the run %+v", run)
		}
	})

	t.Run("one that runs refuses the update", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		w := f.follow(t)
		if err := outcome.Begin(ctx, f.deps, startWithRollout("up-1")); err != nil {
			t.Fatalf("Begin: %v", err)
		}
		if err := outcome.Begin(ctx, f.deps, startWithRollout("up-2")); !errors.Is(err, rollout.ErrRunning) {
			t.Fatalf("Begin = %v, want ErrRunning", err)
		}
		f.wantActions(t, audit.ActionUpdateStarted)
		f.wantPending(t, "up-1")
		if _, there := f.job(t, "job-up-2"); there {
			t.Error("the refused update has a job")
		}
		if _, found := w.run(t, "up-2"); found {
			t.Error("the refused update has a run")
		}
	})

	t.Run("with a good one all is there", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		w := f.follow(t)
		if err := outcome.Begin(ctx, f.deps, startWithRollout("up-1")); err != nil {
			t.Fatalf("Begin: %v", err)
		}
		f.wantActions(t, audit.ActionUpdateStarted)
		f.wantPending(t, "up-1")
		f.wantJob(t, "up-1", jobs.JobRunning, "")
		job, there := f.job(t, "rollout-up-1")
		if !there || job.Kind != jobstore.RolloutJobKind || job.State != jobs.JobRunning || job.Owner != "user:u-1" {
			t.Errorf("the rollout's job is %+v (there %t)", job, there)
		}
		run, found := w.run(t, "up-1")
		if !found || run.State != rollout.RunServer || run.JobID != "rollout-up-1" || run.ActorID != starter.ID ||
			run.ActorName != starter.Name || run.FromVersion != fromRelease.Version || run.ToVersion != toRelease.Version {
			t.Fatalf("the run is %+v (found %t)", run, found)
		}
		rows, err := w.store.Rows(ctx, nil, run.ID)
		if err != nil || len(rows) != 1 || rows[0].EnvName != "canary-environment" || rows[0].State != rollout.StateQueued {
			t.Fatalf("the rows are %+v, %v", rows, err)
		}
		// The list is in the rollout's tables, which are the truth of it, and not also in the note of the update.
		note := f.meta(t)["selfupdate_pending"]
		if strings.Contains(note, "canary-environment") || strings.Contains(note, "rollout-up-1") {
			t.Errorf("the note holds the rollout: %s", note)
		}
	})

	t.Run("without a rollout the list is not written", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		if err := outcome.Begin(ctx, f.deps, startWithRollout("up-1")); err != nil {
			t.Fatalf("Begin: %v", err)
		}
		var runs int
		if err := f.deps.Store.Read.QueryRowContext(ctx, `SELECT count(*) FROM rollout_runs`).Scan(&runs); err != nil || runs != 0 {
			t.Errorf("%d runs, %v", runs, err)
		}
		if _, there := f.job(t, "rollout-up-1"); there {
			t.Error("there is a job of a rollout")
		}
	})
}

// The end of the server stage is written in the transaction that tells the outcome, on every way an outcome is told.
func TestOutcomeReachesTheRollout(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	withdrawn := result("up-1", selfupdatewire.OutcomeFailed, selfupdatewire.ReasonHelperUnclaimed)
	withdrawn.By, withdrawn.Step, withdrawn.NothingChanged = selfupdatewire.PartyServer, selfupdatewire.StepClaim, true
	outcomes := []struct {
		name string
		res  selfupdatewire.Result
		run  rollout.RunState
	}{
		{"updated", result("up-1", selfupdatewire.OutcomeUpdated, ""), rollout.RunRunning},
		{"rolled back", result("up-1", selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited), rollout.RunFailed},
		{"failed", result("up-1", selfupdatewire.OutcomeFailed, selfupdatewire.ReasonSnapshotFailed), rollout.RunFailed},
		{"withdrawn", withdrawn, rollout.RunFailed},
	}
	ways := []struct {
		name string
		tell func(t *testing.T, f *fixture, res selfupdatewire.Result)
	}{
		{"delivered", func(t *testing.T, f *fixture, res selfupdatewire.Result) {
			f.write(t, res)
			f.deliver(t, res)
			f.deliver(t, res) // there already
		}},
		{"settled", func(t *testing.T, f *fixture, res selfupdatewire.Result) {
			f.write(t, res)
			for range 2 {
				if err := outcome.SettleUnfinished(ctx, f.deps); err != nil {
					t.Fatalf("SettleUnfinished: %v", err)
				}
			}
		}},
	}
	for _, o := range outcomes {
		for _, way := range ways {
			t.Run(o.name+" "+way.name, func(t *testing.T) {
				t.Parallel()
				f := newFixture(t)
				w := f.follow(t)
				if err := outcome.Begin(ctx, f.deps, startWithRollout("up-1")); err != nil {
					t.Fatalf("Begin: %v", err)
				}
				way.tell(t, f, o.res)
				want := []ended{{"up-1", o.res.Outcome, finishedAt}}
				if !slices.Equal(w.ended, want) {
					t.Errorf("the rollout was told %+v, want %+v", w.ended, want)
				}
				w.wantState(t, "up-1", o.run)
			})
		}
	}

	t.Run("an update that no plan was written of", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		w := f.follow(t)
		if err := outcome.Begin(ctx, f.deps, startWithRollout("up-1")); err != nil {
			t.Fatalf("Begin: %v", err)
		}
		if err := outcome.SettleUnfinished(ctx, f.deps); err != nil {
			t.Fatalf("SettleUnfinished: %v", err)
		}
		if want := []ended{{"up-1", selfupdatewire.OutcomeFailed, toldAt}}; !slices.Equal(w.ended, want) {
			t.Errorf("the rollout was told %+v, want %+v", w.ended, want)
		}
		w.wantState(t, "up-1", rollout.RunFailed)
	})

	t.Run("a rolled back that is followed by a failed", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		w := f.follow(t)
		if err := outcome.Begin(ctx, f.deps, startWithRollout("up-1")); err != nil {
			t.Fatalf("Begin: %v", err)
		}
		f.deliver(t, result("up-1", selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited))
		f.deliver(t, result("up-1", selfupdatewire.OutcomeFailed, selfupdatewire.ReasonOldUnhealthy))
		var told []selfupdatewire.Outcome
		for _, e := range w.ended {
			told = append(told, e.outcome)
		}
		if want := []selfupdatewire.Outcome{selfupdatewire.OutcomeRolledBack, selfupdatewire.OutcomeFailed}; !slices.Equal(told, want) {
			t.Errorf("the rollout was told %q, want %q", told, want)
		}
		w.wantState(t, "up-1", rollout.RunFailed)
	})

	// Someone who went back by hand runs another version: the bell has nothing to say, and the rollout still learns how the
	// server stage ended. Its start then judges it by the version that runs.
	t.Run("the version that runs is not the one the update was to", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.deps.Version = fromRelease.Version
		w := f.follow(t)
		if err := outcome.Begin(ctx, f.deps, startWithRollout("up-1")); err != nil {
			t.Fatalf("Begin: %v", err)
		}
		f.deliver(t, result("up-1", selfupdatewire.OutcomeUpdated, ""))
		if want := []ended{{"up-1", selfupdatewire.OutcomeUpdated, finishedAt}}; !slices.Equal(w.ended, want) {
			t.Errorf("the rollout was told %+v, want %+v", w.ended, want)
		}
		if _, there := f.last(t); there {
			t.Error("the bell tells of the update")
		}
	})

	// An older backup does not know the update and is not told of it, so neither is its rollout.
	t.Run("an outcome that the database is not told", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		w := f.follow(t)
		res := result("up-1", selfupdatewire.OutcomeUpdated, "")
		res.DeliveredAt = toldAt
		f.deliver(t, res)
		if len(w.ended) != 0 {
			t.Errorf("the rollout was told %+v", w.ended)
		}
	})

	t.Run("a rollout that cannot be written leaves the outcome untold", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		w := f.follow(t)
		if err := outcome.Begin(ctx, f.deps, startWithRollout("up-1")); err != nil {
			t.Fatalf("Begin: %v", err)
		}
		res := result("up-1", selfupdatewire.OutcomeUpdated, "")
		f.write(t, res)
		w.fail = errHook
		if err := outcome.Deliver(ctx, f.deps, res); !errors.Is(err, errHook) {
			t.Fatalf("Deliver = %v, want the rollout's error", err)
		}
		f.wantActions(t, audit.ActionUpdateStarted)
		f.wantPending(t, "up-1")
		f.wantJob(t, "up-1", jobs.JobRunning, "")
		w.wantState(t, "up-1", rollout.RunServer)
		if got := f.file(t); !got.DeliveredAt.IsZero() {
			t.Errorf("the result is marked as recorded: %+v", got)
		}

		w.fail = nil
		f.deliver(t, res)
		f.wantActions(t, audit.ActionUpdateStarted, audit.ActionUpdateCompleted, audit.ActionRolloutStarted)
		w.wantState(t, "up-1", rollout.RunRunning)
		f.verify(t)
	})
}

// A run that closed a halted one and then failed at the server stage halts the older one again, in the transaction that
// tells the failure (D-48).
func TestReopenedInTheSameTransaction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	w := f.follow(t)
	if err := outcome.Begin(ctx, f.deps, startWithRollout("up-1")); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	f.deliver(t, result("up-1", selfupdatewire.OutcomeUpdated, ""))
	older, _ := w.run(t, "up-1")
	if err := w.store.InTx(ctx, func(tx *sql.Tx) error {
		_, err := w.store.MoveRun(ctx, tx, older.ID, rollout.RunRunning, rollout.RunMove{To: rollout.RunHalted, At: toldAt})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if err := outcome.Begin(ctx, f.deps, startWithRollout("up-2")); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	newer, _ := w.run(t, "up-2")
	if got, _ := w.run(t, "up-1"); got.State != rollout.RunSuperseded || got.SupersededBy != newer.ID {
		t.Fatalf("the halted run is %q, superseded by %q, want the one of the new start %q", got.State, got.SupersededBy, newer.ID)
	}

	res := result("up-2", selfupdatewire.OutcomeRolledBack, selfupdatewire.ReasonExited)
	w.fail = errHook
	if err := outcome.Deliver(ctx, f.deps, res); !errors.Is(err, errHook) {
		t.Fatalf("Deliver = %v, want the rollout's error", err)
	}
	w.wantState(t, "up-1", rollout.RunSuperseded)
	w.wantState(t, "up-2", rollout.RunServer)

	w.fail = nil
	f.deliver(t, res)
	w.wantState(t, "up-1", rollout.RunHalted)
	w.wantState(t, "up-2", rollout.RunFailed)
	f.verify(t)
}
