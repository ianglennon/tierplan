// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package driver

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/ianglennon/tierplan/internal/backup"
	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/selfupdate/launch"
	"github.com/ianglennon/tierplan/internal/selfupdate/quiesce"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

const (
	// claimEvery is how often the claim is looked for, and resultEvery how often the result once a helper has the
	// update.
	claimEvery  = 500 * time.Millisecond
	resultEvery = time.Second
	// launchLimit bounds the making and the start of the helper.
	launchLimit = 2 * time.Minute
)

// Drive does what follows a start that succeeded, once the server has closed and its database with it: it saves the
// database, writes the plan, starts the helper and waits. It returns nil when the server is to start again, on what the
// folder says, and ctx's error when ctx ended first, which is how the helper stops the server. In that case the next
// start ends the update.
//
// Once the helper has the update, Drive does not return before the update has ended otherwise than as updated: no
// other TierPlan may start on the data while the helper works on it (D-22).
//
// The server does not answer meanwhile, so until Drive returns it keeps the note by which the health check of its
// container still passes (D-46).
func (d *Driver) Drive(ctx context.Context) error {
	d.mu.Lock()
	plan := d.plan
	d.mu.Unlock()
	if plan == nil {
		return errors.New("no update of TierPlan was started")
	}
	log := d.log.With("update", plan.UpdateID)

	// What an earlier update left goes first: emptying the folder after the note is there would take the note with it.
	err := d.folder.Clear()
	// Before the snapshot, which for a large database takes longer than the engine gives a server that fails its check.
	end := quiesce.Keep(ctx, d.o.DataDir, d.o.SelfID, d.noteClock, log)
	defer end()
	if err == nil {
		if d.beforeSnapshot != nil {
			d.beforeSnapshot()
		}
		// Nobody writes to the database now.
		err = backup.PreUpdateSnapshot(ctx, d.o.DataDir, plan.Snapshot)
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		log.Error("the database could not be saved, so there is no update; nothing was changed", "error", err)
		d.fail(log, *plan, selfupdatewire.ReasonSnapshotFailed)
		return nil
	}
	if d.beforePlan != nil {
		d.beforePlan()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.folder.WritePlan(*plan); err != nil {
		log.Error("the plan of the update could not be written; nothing was changed", "error", err)
		d.fail(log, *plan, selfupdatewire.ReasonHelperUnclaimed)
		return nil
	}

	cli, err := d.dial()
	if err != nil {
		log.Error("the update helper could not be started; nothing was changed", "error", err)
		d.fail(log, *plan, selfupdatewire.ReasonHelperUnclaimed)
		return nil
	}
	defer func() { _ = cli.Close() }()
	sup := &launch.Supervisor{Engine: cli, Folder: d.folder, Plan: *plan, Clock: d.clock, Log: log}
	if err := d.startHelper(ctx, cli, sup); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		log.Error("the update helper could not be started", "error", err)
		if d.withdraw(ctx, log, cli, *plan) {
			return nil
		}
	}
	return d.wait(ctx, log, cli, sup, *plan)
}

// startHelper makes and starts the helper from the inspect of this server, which sup keeps to make another.
func (d *Driver) startHelper(ctx context.Context, cli *dockerx.Client, sup *launch.Supervisor) error {
	ctx, cancel := context.WithTimeout(ctx, launchLimit)
	defer cancel()
	self, err := cli.ContainerInspectFull(ctx, sup.Plan.Server.ContainerID)
	if err != nil {
		return err
	}
	sup.Self = self
	_, err = launch.Start(ctx, cli, sup.Plan, self)
	return err
}

// wait waits for the helper to take the update and then for its end, and looks after the helper meanwhile as a server
// that waits for one does.
func (d *Driver) wait(ctx context.Context, log *slog.Logger, cli *dockerx.Client, sup *launch.Supervisor,
	plan selfupdatewire.Plan,
) error {
	began := d.clock.Now()
	claimed := false
	var looked time.Time
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		res, there, err := d.folder.ReadResult()
		if err == nil && there && res.UpdateID == plan.UpdateID && res.Outcome != selfupdatewire.OutcomeUpdated {
			log.Info("the update has ended; TierPlan starts again", "outcome", res.Outcome, "reason", res.Reason)
			return nil
		}
		claimed = claimed || d.helperHas(plan)
		pause := claimEvery
		switch {
		case claimed:
			pause = resultEvery
			if now := d.clock.Now(); looked.IsZero() || now.Sub(looked) >= launch.SuperviseEvery {
				looked = now
				if err := sup.Check(ctx); err != nil && ctx.Err() == nil {
					log.Warn("could not look after the update helper", "error", err)
				}
				if sup.Lost() && d.endLost(ctx, log, sup) {
					return nil
				}
			}
		case d.clock.Now().Sub(began) >= d.o.ClaimLimit:
			log.Error("no update helper took the update in time", "limit", d.o.ClaimLimit)
			if d.withdraw(ctx, log, cli, plan) {
				return nil
			}
			claimed = true
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-d.clock.After(pause):
		}
	}
}

// helperHas says whether the helper has claimed the update of plan.
func (d *Driver) helperHas(plan selfupdatewire.Plan) bool {
	claim, there, err := d.folder.ReadClaim()
	return err == nil && there && claim.UpdateID == plan.UpdateID && claim.By == selfupdatewire.PartyHelper
}

// withdraw takes the update back from a helper that has not claimed it: the claim is the server's from here on, so no
// helper starts on the update any more. The helper's container is removed and the update ends with nothing changed. It
// is false, with nothing done, when the helper has the claim after all, or when that cannot be told.
func (d *Driver) withdraw(ctx context.Context, log *slog.Logger, cli *dockerx.Client, plan selfupdatewire.Plan) bool {
	if d.beforeWithdraw != nil {
		d.beforeWithdraw()
	}
	won, err := d.folder.Claim(selfupdatewire.Claim{
		UpdateID: plan.UpdateID, By: selfupdatewire.PartyServer, At: d.clock.Now().UTC(),
	})
	if !won {
		claim, there, readErr := d.folder.ReadClaim()
		if readErr != nil || !there || claim.By != selfupdatewire.PartyServer {
			if err := errors.Join(err, readErr); err != nil {
				log.Warn("the update cannot be taken back from the helper, so the server waits for it", "error", err)
			}
			return false
		}
	}
	ctx, cancel := context.WithTimeout(ctx, engineLimit)
	defer cancel()
	// A helper that stays finds the server's claim and removes itself.
	if err := launch.Remove(ctx, cli, plan); err != nil {
		log.Warn("the update helper's container could not be removed", "error", err)
	}
	d.fail(log, plan, selfupdatewire.ReasonHelperUnclaimed)
	return true
}

// endLost ends the update of a helper that had it and cannot be brought back. It is false when that could not be
// written, so that the next look tries again.
func (d *Driver) endLost(ctx context.Context, log *slog.Logger, sup *launch.Supervisor) bool {
	if _, _, err := d.folder.ReadResult(); err != nil {
		log.Warn("the result of the update cannot be read, so it is put aside", "error", err)
		if err := d.folder.SetAside(selfupdatewire.ResultFile); err != nil {
			log.Error("could not put the result aside", "error", err)
		}
	}
	if _, err := sup.EndLost(ctx); err != nil {
		if ctx.Err() == nil {
			log.Error("could not end the update without its helper", "error", err)
		}
		return false
	}
	return true
}

// fail writes the result of an update that this server ends before any helper had it: nothing was changed. The server
// records it when it starts again. A result that cannot be written is logged: the next start then records the update as
// one that the server's end stopped.
func (d *Driver) fail(log *slog.Logger, plan selfupdatewire.Plan, reason selfupdatewire.Reason) {
	_, err := d.folder.WriteFirstResult(selfupdatewire.Result{
		UpdateID: plan.UpdateID, Outcome: selfupdatewire.OutcomeFailed, By: selfupdatewire.PartyServer,
		Step: selfupdatewire.StepClaim, Reason: reason, From: plan.From, To: plan.To, NothingChanged: true,
		JobID: plan.JobID, Actor: plan.Actor, StartedAt: plan.CreatedAt, FinishedAt: d.clock.Now().UTC(),
		Service: plan.Server.Service != nil,
	})
	if err != nil {
		log.Error("could not write the result of the update", "reason", reason, "error", err)
	}
}
