// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"fmt"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/selfupdate/launch"
	"github.com/ianglennon/tierplan/internal/selfupdate/outcome"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
	"github.com/ianglennon/tierplan/proto/updatehelper"
)

// updatePart is what a server that starts has to do about an update, which the files of the update folder alone say.
type updatePart int

const (
	// partNormal is a start with nothing to wait for and nothing new to tell.
	partNormal updatePart = iota
	// partTell is a start with an outcome to write into the database.
	partTell
	// partHeld is a start in the middle of an update, or beside files that cannot be read: the server holds every change
	// until there is a result (D-10, D-34).
	partHeld
)

// updateStart is what a server found in the update folder.
type updateStart struct {
	part updatePart
	// plan is plan.json, when planRead.
	plan     selfupdatewire.Plan
	planRead bool
	// result is what result.json holds, nil when there is none or it cannot be read.
	result *selfupdatewire.Result
	// withdrawn is the outcome of a plan that no helper claimed. The server holds the claim on it; the result is still to
	// be written.
	withdrawn *selfupdatewire.Result
	// reports says that the helper watches this server and waits for it to say that it is ready.
	reports bool
	// why is what kept the folder from being read or the plan from being withdrawn, nil when all is as it should be.
	why error
}

func (st updateStart) held(why error) updateStart {
	st.part, st.why = partHeld, why
	return st
}

// finished is the start beside an update that has ended, or beside none.
func (st updateStart) finished(version string) updateStart {
	// The helper watches the old server too, after it has rolled the update back (D-37).
	st.reports = st.planRead && st.result != nil && st.result.UpdateID == st.plan.UpdateID &&
		st.result.Outcome == selfupdatewire.OutcomeRolledBack && st.result.By == selfupdatewire.PartyHelper &&
		version == st.plan.From.Version
	if st.result != nil && st.result.DeliveredAt.IsZero() {
		st.part = partTell
	}
	return st
}

// starter reads the update folder for a server of the version that starts or waits.
type starter struct {
	folder  *exchange.Folder
	version string
	// beforeClaim lets a test claim the plan between the server's look and its claim.
	beforeClaim func()
}

// startRole reads folder for a server of ownVersion. It writes one thing only: the claim on a plan that nobody has
// claimed, so that no helper starts on it any more (D-23).
func startRole(folder *exchange.Folder, ownVersion string) updateStart {
	return starter{folder: folder, version: ownVersion}.role()
}

func (s starter) role() updateStart {
	var st updateStart
	res, there, resErr := s.folder.ReadResult()
	if there && resErr == nil {
		st.result = &res
	}
	plan, there, err := s.folder.ReadPlan()
	switch {
	case err != nil:
		return st.held(err)
	case !there:
		st.why = resErr
		return st.finished(s.version)
	}
	st.plan, st.planRead = plan, true
	switch {
	case resErr != nil:
		return st.held(resErr)
	case st.result != nil && st.result.UpdateID == plan.UpdateID:
		return st.finished(s.version)
	}
	// The plan has no result yet.
	if _, _, err := s.folder.ReadJournal(); err != nil {
		return st.held(err)
	}
	claim, claimed, err := s.folder.ReadClaim()
	if err != nil {
		return st.held(err)
	}
	if !claimed {
		if s.beforeClaim != nil {
			s.beforeClaim()
		}
		claim = selfupdatewire.Claim{UpdateID: plan.UpdateID, By: selfupdatewire.PartyServer, At: time.Now().UTC()}
		won, err := s.folder.Claim(claim)
		if err != nil {
			return st.held(err)
		}
		if !won {
			if claim, claimed, err = s.folder.ReadClaim(); err != nil || !claimed {
				return st.held(err)
			}
		}
	}
	if claim.By != selfupdatewire.PartyServer || claim.UpdateID != plan.UpdateID {
		st.reports = claim.By == selfupdatewire.PartyHelper && claim.UpdateID == plan.UpdateID &&
			(s.version == plan.From.Version || s.version == plan.To.Version)
		return st.held(nil)
	}
	// The server's claim: the helper will not start, and nothing was changed (D-23).
	st.part = partTell
	st.withdrawn = &selfupdatewire.Result{
		UpdateID: plan.UpdateID, Outcome: selfupdatewire.OutcomeFailed, By: selfupdatewire.PartyServer,
		Step: selfupdatewire.StepClaim, Reason: selfupdatewire.ReasonHelperUnclaimed, From: plan.From, To: plan.To,
		NothingChanged: true, JobID: plan.JobID, Actor: plan.Actor, StartedAt: plan.CreatedAt, FinishedAt: time.Now().UTC(),
		Service: plan.Server.Service != nil,
	}
	return st
}

// tell writes into the database what a start found, once there is nothing left to wait for. What cannot be written is
// logged and told at the next start; it never stops the server. It reports false when how an update ended could not be
// read or written.
func (w *updateWatch) tell(ctx context.Context, st updateStart) bool {
	if res := st.result; res != nil && res.UpdateID != "" {
		// The helper takes the restart policy before it stops a server. One that it left that way, and that started
		// again, gives it back to itself.
		if res.Outcome != selfupdatewire.OutcomeUpdated && res.DeliveredAt.IsZero() && st.planRead && res.UpdateID == st.plan.UpdateID {
			w.givePolicyBack(ctx, st.plan)
		}
		if err := outcome.Deliver(ctx, w.deps, *res); err != nil {
			w.log.Error("could not record how the update ended; the next start tries again", "update", res.UpdateID, "error", err)
			// What follows would write over the result that is not told.
			return false
		}
	}
	if st.withdrawn != nil {
		if err := w.withdraw(ctx, st.plan, *st.withdrawn); err != nil {
			w.log.Error("could not record that no update helper started; the next start tries again",
				"update", st.withdrawn.UpdateID, "error", err)
			return false
		}
	}
	if err := w.settle(ctx, st); err != nil {
		w.log.Error("could not record an update that was started and never carried out", "error", err)
		return false
	}
	return st.why == nil
}

// withdraw writes the result of a plan that no helper claimed, and tells it. A result of an earlier update in its place
// has been told before this. A helper that was made and never started is removed; one that runs finds the server's claim.
func (w *updateWatch) withdraw(ctx context.Context, plan selfupdatewire.Plan, res selfupdatewire.Result) error {
	f := w.starter.folder
	won, err := f.WriteFirstResult(res)
	if err != nil {
		return err
	}
	stands, there, err := f.ReadResult()
	if err != nil {
		return err
	}
	if !won && (!there || stands.UpdateID != res.UpdateID) {
		if err := f.WriteResult(res); err != nil {
			return err
		}
		stands = res
	}
	w.log.Warn("no update helper started, so the update is withdrawn: nothing was changed", "update", res.UpdateID)
	if err := w.removeHelper(ctx, plan); err != nil {
		w.log.Warn("the update helper's container could not be removed", "container", updatehelper.NamePrefix+plan.UpdateID, "error", err)
	}
	return outcome.Deliver(ctx, w.deps, stands)
}

func (w *updateWatch) removeHelper(ctx context.Context, plan selfupdatewire.Plan) error {
	engine, err := w.docker()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, lookTimeout)
	defer cancel()
	return launch.Remove(ctx, engine, plan)
}

// settle ends an update whose process ended before its plan was written (D-69).
func (w *updateWatch) settle(ctx context.Context, st updateStart) error {
	note, there, err := outcome.Pending(ctx, w.deps)
	if err != nil || !there {
		return err
	}
	if st.planRead {
		if note.UpdateID == st.plan.UpdateID {
			return nil
		}
		// No update begins before the last one has ended. So with a later one in the folder the update of the note has long
		// ended, and someone put the database from before it back by hand.
		if note.StartedAt.Before(st.plan.CreatedAt) {
			w.log.Warn("the database is from before an update that has ended, so how that update went is not recorded in it", "update", note.UpdateID)
			return outcome.Forget(ctx, w.deps)
		}
		// The folder still holds an earlier update, which has ended and been told. The note is of one that began after it.
		if err := w.starter.folder.Clear(); err != nil {
			return fmt.Errorf("remove the files of the earlier update: %w", err)
		}
	}
	return outcome.SettleUnfinished(ctx, w.deps)
}

// givePolicyBack gives this server's container its restart policy again when it is one of the update's two. A task of a
// service has none to give back: a server's part is told by its version and the claim, never by its container's ID,
// which under swarm no plan can name (D-48).
func (w *updateWatch) givePolicyBack(ctx context.Context, plan selfupdatewire.Plan) {
	if w.containerID == "" {
		return
	}
	engine, err := w.docker()
	if err != nil {
		w.log.Error("the restart policy of the server's container could not be set back", "error", err)
		return
	}
	s := &launch.Supervisor{
		Engine: engine, Folder: w.starter.folder, Plan: plan, Self: container.InspectResponse{ID: w.containerID}, Log: w.log,
	}
	s.GivePolicyBack(ctx)
}
