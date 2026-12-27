// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package helper is the run of TierPlan's update helper: a container from the image of the server that is running,
// which puts the new version in the server's place (D-20). It reads what to do from the exchange folder, claims the
// update before its first change, writes each step down before it makes it, and ends with a result.
//
// Whatever fails once the old server is stopped, and whatever the new server does not pass, leads back: the old server
// runs again on the database from just before the update (rollback.go). The helper removes its own container as its
// last step (D-21), so that its restart policy, which is for a helper that was cut off, does not start it again.
package helper

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// Options are what Run works with.
type Options struct {
	// Engine is the Docker engine of the server's own host, reached through the server's socket.
	Engine *dockerx.Client
	// Folder is the exchange folder of the server's data directory.
	Folder *exchange.Folder
	// Clock is what the helper waits by. Nil means the wall clock.
	Clock stackops.Clock
	// Timing is how often the helper looks.
	Timing Timing
	// Log receives one line per step. Nil means slog.Default().
	Log *slog.Logger
	// beforeLook, when set, runs right before the helper asks whether a change is still its own. It is for the tests.
	beforeLook func()
	// beforeResult, when set, runs between that question and the writing of the result updated. It is for the tests.
	beforeResult func()
	// After, when set, is called after each write of the journal and before and after each change of a container or of
	// the data. An error from it ends the run there, with nothing more done or written, as a crash would. It is for the
	// tests.
	After func(step string) error
	// BootID names the run of the host that the helper is in. Empty means the kernel's own.
	BootID string
}

// Timing is the helper's intervals. A field that is zero has the value named with it.
type Timing struct {
	// Poll is how often the helper looks for a file or a state: 1 second.
	Poll time.Duration
	// CheckEvery is the pause between two checks of the new server's health: 5 seconds.
	CheckEvery time.Duration
	// BeatEvery is the pause between two signs of the helper in the journal: 10 seconds.
	BeatEvery time.Duration
}

func (t Timing) withDefaults() Timing {
	if t.Poll <= 0 {
		t.Poll = time.Second
	}
	if t.CheckEvery <= 0 {
		t.CheckEvery = 5 * time.Second
	}
	if t.BeatEvery <= 0 {
		t.BeatEvery = 10 * time.Second
	}
	return t
}

// The bounds of one call of the engine, so that a call that never answers does not look like a helper at work. A stop
// has the server's stop time and stopMargin.
const (
	callTimeout   = time.Minute
	createTimeout = 5 * time.Minute
	stopMargin    = 30 * time.Second
)

var (
	// ErrNoPlan is that the folder holds no plan, so that there is nothing to do.
	ErrNoPlan = errors.New("there is no plan of an update")
	// ErrAnotherHelper is that another run of the helper is at work on this data directory.
	ErrAnotherHelper = errors.New("another update helper is at work")
	// errNotThePlans is that the container the plan names is not there as the plan describes it.
	errNotThePlans = errors.New("the server's container is not the one the plan names")
)

type run struct {
	Options
	plan selfupdatewire.Plan
	// mu guards journal, which only record writes.
	mu      sync.Mutex
	journal selfupdatewire.Journal
}

// Run carries out the update the folder's plan describes. It returns nil when the helper has done its part, and an
// error when the update failed or the helper could not go on. A cancelled context ends it between two steps, with the
// journal as it is.
func Run(ctx context.Context, o Options) error {
	if o.Clock == nil {
		o.Clock = stackops.RealClock()
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	o.Timing = o.Timing.withDefaults()
	r := &run{Options: o}

	plan, there, err := o.Folder.ReadPlan()
	if err != nil {
		return err
	}
	if !there {
		return ErrNoPlan
	}
	r.plan = plan
	r.Log = o.Log.With("update", plan.UpdateID)

	err = r.carryOut(ctx)
	if errors.Is(err, errEnded) {
		// Whoever ended it has said what became of the update. The helper's own removal is all that is left.
		r.Log.Info("a server ended this update; the helper removes itself and changes nothing more")
		return r.removeSelf(ctx)
	}
	return err
}

// carryOut goes on with the update from where the folder says it is.
func (r *run) carryOut(ctx context.Context) error {
	plan, o := r.plan, r.Options
	res, there, err := o.Folder.ReadResult()
	if err != nil {
		return err
	}
	if there && res.UpdateID == plan.UpdateID {
		r.Log.Info("the update has ended already", "outcome", res.Outcome)
		// The journal goes on from where it stood, so that the helper's signs do not empty it.
		if j, there, err := o.Folder.ReadJournal(); err == nil && there && j.UpdateID == plan.UpdateID {
			r.journal = j
		}
		return r.finish(ctx, res.Outcome == selfupdatewire.OutcomeUpdated)
	}

	claim, claimed, err := o.Folder.ReadClaim()
	if err != nil {
		return err
	}
	if claimed && claim.By != selfupdatewire.PartyHelper {
		r.Log.Info("the server has taken the update back; there is nothing to do")
		return r.removeSelf(ctx)
	}
	if claimed {
		// This helper was started again. Nothing was changed while the journal says no more than claim.
		j, there, err := o.Folder.ReadJournal()
		if err != nil {
			return err
		}
		if there && j.UpdateID == plan.UpdateID && j.Step != selfupdatewire.StepClaim {
			r.journal = j
			return r.fail(ctx, j.Step, selfupdatewire.ReasonStateChanged, nil, false,
				errors.New("the helper was stopped part-way and does not resume"))
		}
	}

	old, err := r.oldContainer(ctx)
	if errors.Is(err, errNotThePlans) {
		if claimed {
			// The server cannot take a claimed update back, so only a result ends it.
			return r.fail(ctx, selfupdatewire.StepClaim, selfupdatewire.ReasonStateChanged, nil, false, err)
		}
		// Nothing was claimed, so the server takes the update back.
		r.Log.Error("refusing the update", "error", err)
		return errors.Join(err, r.removeSelf(ctx))
	}
	if err != nil {
		return err
	}
	if !claimed {
		won, err := o.Folder.Claim(selfupdatewire.Claim{UpdateID: plan.UpdateID, By: selfupdatewire.PartyHelper, At: r.now()})
		if err != nil {
			return err
		}
		if !won {
			return errors.New("the update was claimed by someone else in this moment")
		}
	}
	return r.replace(ctx, old)
}

// step writes down what the helper does next, before it does it. A cancelled context makes no step.
func (r *run) step(ctx context.Context, s selfupdatewire.Step) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.record(func(j *selfupdatewire.Journal) { j.Step = s }); err != nil {
		return fmt.Errorf("write the step %s: %w", s, err)
	}
	r.Log.Info("update step", "step", s)
	return nil
}

// result is the result of this helper's update.
func (r *run) result(outcome selfupdatewire.Outcome, step selfupdatewire.Step, reason selfupdatewire.Reason) selfupdatewire.Result {
	return selfupdatewire.Result{
		UpdateID: r.plan.UpdateID, Outcome: outcome, By: selfupdatewire.PartyHelper, Step: step, Reason: reason,
		From: r.plan.From, To: r.plan.To, JobID: r.plan.JobID, Actor: r.plan.Actor,
		StartedAt: r.plan.CreatedAt, FinishedAt: r.now(),
	}
}

// fail ends the update as failed, with nothing put back. nothingChanged is true only when the server, its container and
// its data are as before. A change that was not made because a server ended the update, or because the helper is told
// to stop, is no failure of the update.
func (r *run) fail(ctx context.Context, step selfupdatewire.Step, reason selfupdatewire.Reason, exitCode *int,
	nothingChanged bool, cause error,
) error {
	if passes(ctx, cause) {
		return cause
	}
	r.Log.Error("the update failed", "step", step, "reason", reason, "error", cause)
	// No result is written into a folder that is no longer this update's.
	if err := r.look(ctx); err != nil {
		return err
	}
	if err := r.record(func(j *selfupdatewire.Journal) { j.Reason, j.ExitCode = reason, exitCode }); err != nil {
		r.Log.Warn("cannot write why the update failed into the journal", "error", err)
	}
	res := r.result(selfupdatewire.OutcomeFailed, step, reason)
	res.ExitCode, res.NothingChanged = exitCode, nothingChanged
	if _, err := r.Folder.WriteFirstResult(res); err != nil {
		return fmt.Errorf("write the result of the failed update: %w", err)
	}
	return errors.Join(fmt.Errorf("the update failed at %s (%s): %w", step, reason, cause), r.removeSelf(ctx))
}

func (r *run) now() time.Time { return r.Clock.Now().UTC() }

// bounded is the context of one call of the engine. It does not end with the caller's: a step that was begun is
// finished, and a stop signal is looked at between two steps.
func bounded(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), d)
}
