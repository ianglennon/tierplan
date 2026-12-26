// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package helper is the run of TierPlan's update helper: a container from the image of the server that is running,
// which puts the new version in the server's place (D-20). It reads what to do from the exchange folder, claims the
// update before its first change, writes each step down before it makes it, and ends with a result.
//
// A step that fails ends the run with the result failed and changes nothing further: putting the old server back is not
// done here yet. The helper removes its own container as its last step (D-21), so that its restart policy, which is for
// a helper that was cut off, does not start it again.
package helper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/updates"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/updatehelper"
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

// shortIDLen is the length of the short form of a container ID, which is what a server knows of itself when its mounts
// do not give the whole one.
const shortIDLen = 12

var (
	// ErrNoPlan is that the folder holds no plan, so that there is nothing to do.
	ErrNoPlan = errors.New("there is no plan of an update")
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

// replace swaps the server's container for one of the new image and waits for the new server.
func (r *run) replace(ctx context.Context, old container.InspectResponse) error {
	if err := r.step(ctx, selfupdatewire.StepClaim); err != nil {
		return err
	}
	// Everything the new container is made from is read before the old server is touched (D-27).
	cfg, host, first, more := updates.RecreateSpec(old, r.plan.To.ImageID)
	image, err := r.imageConfig(ctx, old.Image)
	if err != nil {
		return r.fail(ctx, selfupdatewire.StepClaim, selfupdatewire.ReasonCreateFailed, nil, true, err)
	}
	updates.ForgetImageDefaults(cfg, image)
	if len(more) > 0 {
		return r.fail(ctx, selfupdatewire.StepClaim, selfupdatewire.ReasonConnectFailed, nil, true,
			errors.New("the server's container has more than one network, which this helper does not carry over"))
	}

	if err := r.step(ctx, selfupdatewire.StepStopped); err != nil {
		return err
	}
	if err := r.stopServer(ctx, old.ID, r.plan.Server.StopTimeoutSeconds); err != nil {
		return r.fail(ctx, selfupdatewire.StepStopped, selfupdatewire.ReasonStopFailed, nil, false, err)
	}

	if err := r.step(ctx, selfupdatewire.StepRenamed); err != nil {
		return err
	}
	err = r.change(ctx, callTimeout, func(ctx context.Context) error {
		return r.Engine.ContainerRename(ctx, old.ID, r.plan.Server.Name+"-"+r.plan.UpdateID)
	})
	if err != nil {
		return r.fail(ctx, selfupdatewire.StepRenamed, selfupdatewire.ReasonCreateFailed, nil, false, err)
	}

	if err := r.step(ctx, selfupdatewire.StepCreated); err != nil {
		return err
	}
	id, err := r.create(ctx, cfg, host, first)
	if err != nil {
		return r.fail(ctx, selfupdatewire.StepCreated, selfupdatewire.ReasonCreateFailed, nil, false, err)
	}
	if err := r.record(func(j *selfupdatewire.Journal) { j.NewContainerID = id }); err != nil {
		return err
	}

	if err := r.step(ctx, selfupdatewire.StepStarted); err != nil {
		return err
	}
	err = r.change(ctx, createTimeout, func(ctx context.Context) error {
		return r.Engine.ContainerAction(ctx, id, dockerx.VerbStart, dockerx.ActionOptions{})
	})
	if err != nil {
		return r.fail(ctx, selfupdatewire.StepStarted, selfupdatewire.ReasonStartFailed, nil, false, err)
	}

	if err := r.step(ctx, selfupdatewire.StepObserving); err != nil {
		return err
	}
	if v := r.observe(ctx, id); v != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return r.fail(ctx, selfupdatewire.StepObserving, v.reason, v.exitCode, false, v.cause)
	}

	if err := r.step(ctx, selfupdatewire.StepUpdated); err != nil {
		return err
	}
	if err := r.look(ctx); err != nil {
		return err
	}
	won, err := r.Folder.WriteFirstResult(r.result(selfupdatewire.OutcomeUpdated, selfupdatewire.StepUpdated, ""))
	if err != nil {
		return err
	}
	if !won {
		r.Log.Warn("someone else has ended the update; the helper changes nothing more")
		return r.removeSelf(ctx)
	}
	r.Log.Info("the update is final", "version", r.plan.To.Version)
	return r.finish(ctx, true)
}

// oldContainer reads the container the plan names. errNotThePlans is that it is not there under its ID and name, or
// runs another image.
func (r *run) oldContainer(ctx context.Context) (container.InspectResponse, error) {
	cctx, cancel := bounded(ctx, callTimeout)
	defer cancel()
	s := r.plan.Server
	old, err := r.Engine.ContainerInspectFull(cctx, s.ContainerID)
	switch {
	case dockerx.IsNotFound(err):
		return old, fmt.Errorf("%w: there is no container with its ID", errNotThePlans)
	case err != nil:
		return old, err
	case old.ID != s.ContainerID:
		return old, fmt.Errorf("%w: it has another ID", errNotThePlans)
	case s.Name == "" || strings.TrimPrefix(old.Name, "/") != s.Name:
		return old, fmt.Errorf("%w: it has another name", errNotThePlans)
	case r.plan.From.ImageID == "" || old.Image != r.plan.From.ImageID:
		return old, fmt.Errorf("%w: it runs another image", errNotThePlans)
	}
	return old, nil
}

// imageConfig is what the old image gives a container made from it.
func (r *run) imageConfig(ctx context.Context, ref string) (*container.Config, error) {
	cctx, cancel := bounded(ctx, callTimeout)
	defer cancel()
	_, raw, err := r.Engine.ImageDetail(cctx, ref)
	if err != nil {
		return nil, fmt.Errorf("read the configuration of the old image: %w", err)
	}
	var doc struct {
		Config *container.Config `json:"Config"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("read the configuration of the old image: %w", err)
	}
	if doc.Config == nil {
		return nil, errors.New("the old image has no configuration to read")
	}
	return doc.Config, nil
}

func (r *run) create(ctx context.Context, cfg *container.Config, host *container.HostConfig, first *network.NetworkingConfig) (string, error) {
	var id string
	var warnings []string
	err := r.change(ctx, createTimeout, func(ctx context.Context) (err error) {
		id, warnings, err = r.Engine.ContainerCreate(ctx, r.plan.Server.Name, cfg, host, first)
		return err
	})
	if err != nil {
		return "", err
	}
	for _, w := range warnings {
		r.Log.Warn("the engine warned about the new container", "warning", w)
	}
	return id, nil
}

// verdict is why the new server did not pass.
type verdict struct {
	reason   selfupdatewire.Reason
	exitCode *int
	cause    error
}

// observe waits for the new server to say in ready.json that it runs this update's target, within the plan's limit, and
// then for the plan's soak without an exit or a restart. Nil is that the new server passed. A cancelled context gives
// a verdict that the caller does not record.
func (r *run) observe(ctx context.Context, id string) *verdict {
	var startedAt string
	deadline := r.now().Add(time.Duration(r.plan.ReadyLimitSeconds) * time.Second)
	var soakEnd time.Time
	for {
		cctx, cancel := bounded(ctx, callTimeout)
		in, err := r.Engine.ContainerInspectFull(cctx, id)
		cancel()
		switch {
		case dockerx.IsNotFound(err):
			return &verdict{reason: selfupdatewire.ReasonStateChanged, cause: errors.New("the new container is gone")}
		case err != nil:
			r.Log.Warn("cannot read the new container", "error", err)
		default:
			if startedAt == "" && in.State != nil {
				startedAt = in.State.StartedAt
				at, _ := time.Parse(time.RFC3339Nano, startedAt)
				if err := r.record(func(j *selfupdatewire.Journal) { j.StartedAt, j.RestartCount = at, in.RestartCount }); err != nil {
					r.Log.Warn("cannot write when the new server was started", "error", err)
				}
				if err := r.step(ctx, selfupdatewire.StepObserving); err != nil {
					return &verdict{reason: selfupdatewire.ReasonStateChanged, cause: err}
				}
			}
			if v := fault(in, startedAt); v != nil {
				return v
			}
		}

		now := r.now()
		switch {
		case soakEnd.IsZero() && r.ready(id):
			r.Log.Info("the new server is ready; watching it", "seconds", r.plan.SoakSeconds)
			soakEnd = now.Add(time.Duration(r.plan.SoakSeconds) * time.Second)
		case soakEnd.IsZero() && !now.Before(deadline):
			return &verdict{reason: selfupdatewire.ReasonReadyTimeout, cause: errors.New("the new server did not become ready in time")}
		case !soakEnd.IsZero() && err == nil && !now.Before(soakEnd):
			return nil
		case !soakEnd.IsZero() && now.After(soakEnd.Add(callTimeout)):
			return &verdict{reason: selfupdatewire.ReasonStateChanged, cause: fmt.Errorf("the new container cannot be read: %w", err)}
		}

		select {
		case <-ctx.Done():
			return &verdict{cause: ctx.Err()}
		case <-r.Clock.After(r.Timing.Poll):
		}
	}
}

// fault is what of the new container ends the update: any exit and any restart (D-29).
func fault(in container.InspectResponse, startedAt string) *verdict {
	if in.State == nil {
		return &verdict{reason: selfupdatewire.ReasonExited, cause: errors.New("the new container has no state")}
	}
	code := in.State.ExitCode
	switch {
	case in.State.Restarting || in.RestartCount > 0 || in.State.StartedAt != startedAt:
		return &verdict{reason: selfupdatewire.ReasonRestarted, exitCode: &code, cause: errors.New("the new server was restarted")}
	case !in.State.Running:
		return &verdict{reason: selfupdatewire.ReasonExited, exitCode: &code, cause: errors.New("the new server stopped")}
	}
	return nil
}

// ready says whether ready.json is the new server's: this update, the target version and the new container, which a
// server that does not know its own ID leaves empty. A server that knows only the short ID names it that way.
func (r *run) ready(id string) bool {
	ready, there, err := r.Folder.ReadReady()
	if err != nil {
		r.Log.Warn("cannot read what the new server wrote", "error", err)
		return false
	}
	if !there || ready.UpdateID != r.plan.UpdateID || ready.Version != r.plan.To.Version {
		return false
	}
	return ready.ContainerID == "" || ready.ContainerID == id ||
		(len(ready.ContainerID) == shortIDLen && strings.HasPrefix(id, ready.ContainerID))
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

// fail ends the update as failed. nothingChanged is true only when nothing was asked of the engine that changes
// anything; no data is ever put back here. A change that was not made because a server ended the update, or because the
// helper is told to stop, is no failure of the update.
func (r *run) fail(ctx context.Context, step selfupdatewire.Step, reason selfupdatewire.Reason, exitCode *int,
	nothingChanged bool, cause error,
) error {
	if errors.Is(cause, errEnded) || (ctx.Err() != nil && errors.Is(cause, ctx.Err())) {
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

// finish does what is left after a result: after a good update the old container goes, without its volumes, and in
// every case the helper's own.
func (r *run) finish(ctx context.Context, updated bool) error {
	if updated {
		err := r.change(ctx, callTimeout, func(ctx context.Context) error {
			return r.Engine.ContainerRemove(ctx, r.plan.Server.ContainerID, dockerx.RemoveOptions{})
		})
		if errors.Is(err, errEnded) || (ctx.Err() != nil && errors.Is(err, ctx.Err())) {
			return err
		}
		if err != nil && !dockerx.IsNotFound(err) {
			r.Log.Warn("the update worked, but the old container could not be removed",
				"container", r.plan.Server.Name+"-"+r.plan.UpdateID, "error", err)
		}
	}
	return r.removeSelf(ctx)
}

// removeSelf removes the helper's own container, which is the last thing it does. Its name carries the update's ID;
// a container of that name without the helper's label is someone else's and stays.
func (r *run) removeSelf(ctx context.Context) error {
	cctx, cancel := bounded(ctx, callTimeout)
	defer cancel()
	own, err := r.Engine.ContainerOwnership(cctx, updatehelper.NamePrefix+r.plan.UpdateID)
	switch {
	case dockerx.IsNotFound(err):
		return nil
	case err != nil:
		return fmt.Errorf("remove the helper: %w", err)
	case !updatehelper.Is(own.Name, own.Labels):
		r.Log.Warn("the container with the helper's name is not a helper and stays", "container", own.Name)
		return nil
	}
	r.Log.Info("removing the helper")
	if err := r.Engine.ContainerRemove(cctx, own.ID, dockerx.RemoveOptions{Force: true}); err != nil && !dockerx.IsNotFound(err) {
		return fmt.Errorf("remove the helper: %w", err)
	}
	return nil
}

func (r *run) now() time.Time { return r.Clock.Now().UTC() }

// bounded is the context of one call of the engine. It does not end with the caller's: a step that was begun is
// finished, and a stop signal is looked at between two steps.
func bounded(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), d)
}
