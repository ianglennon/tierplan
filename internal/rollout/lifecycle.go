// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// How a rollout begins with the server's update, leaves the server stage and is judged at a start (D-17, D-27, D-48). Every
// change of a run's state is written with its audit entry in one transaction, except that a run which failed at the server
// stage has none of its own: it never started, and the update's entries tell of it.

// ErrRunning says that a rollout is under way, so no other one can begin (D-45).
var ErrRunning = errors.New("rollout: a rollout is running")

// Start is an update of the server that is about to begin, with what is to follow it.
type Start struct {
	UpdateID, JobID string
	// Actor is who started the update, empty when that is not known.
	Actor    selfupdatewire.Actor
	From, To string // the versions, each with its v
	// Rows are the parts to update, in the order they are shown in. A row without a state is queued.
	Rows []Row
}

// Begin records the rollout of st, at the server stage, in the transaction of its caller: the one that records the start
// of the server's update, so that both are there or neither (D-27). A halted rollout is closed as superseded in it and
// names the new one. While one is at the server stage or running, Begin writes nothing and answers ErrRunning (D-45).
//
// The rows are written by the old release and carried out by the new one. So they keep only what the old one knows: no
// digest of a target and no pin of the scanner, and no claim, attempt or time of a row that has been worked on (D-47).
func (s *Store) Begin(ctx context.Context, tx *sql.Tx, st Start) error {
	if st.UpdateID == "" {
		return errors.New("rollout: the update to begin with has no ID")
	}
	id, err := newID()
	if err != nil {
		return err
	}
	now := s.clock.Now()
	run := Run{
		ID: id, UpdateID: st.UpdateID, JobID: st.JobID, ActorID: st.Actor.ID, ActorName: st.Actor.Name,
		FromVersion: st.From, ToVersion: st.To, State: RunServer, CreatedAt: now, UpdatedAt: now,
	}
	open, found, err := s.OpenRun(ctx, tx)
	switch {
	case err != nil:
		return err
	case found && open.State != RunHalted:
		return ErrRunning
	case found:
		if err := s.supersede(ctx, tx, open, id, starter(run), now); err != nil {
			return err
		}
	}
	if err := s.InsertRun(ctx, tx, run); err != nil {
		return err
	}
	for i, r := range st.Rows {
		rowID, err := newID()
		if err != nil {
			return err
		}
		err = s.InsertRow(ctx, tx, Row{
			ID: rowID, RunID: id, Ordinal: int64(i + 1), EnvID: r.EnvID, EnvName: r.EnvName, Kind: r.Kind, NodeID: r.NodeID,
			NodeName: r.NodeName, State: cmp.Or(r.State, StateQueued), Reason: r.Reason, ServiceName: r.ServiceName,
			ServiceVersion: r.ServiceVersion, ConnectedBefore: r.ConnectedBefore, ServesTierPlan: r.ServesTierPlan,
			FromVersion: r.FromVersion, FromImage: r.FromImage, FromDigest: r.FromDigest, ToVersion: r.ToVersion,
			ToImage: r.ToImage,
		})
		if err != nil {
			return err
		}
	}
	return s.viewJob(ctx, tx, id)
}

// Running says that a rollout is at the server stage or running, so that no other update can begin (D-45). A halted one
// does not run: the next update closes it.
func (s *Store) Running(ctx context.Context) (bool, error) {
	open, found, err := s.OpenRun(ctx, nil)
	return found && open.State != RunHalted, err
}

// ServerEnded records how the server's update with updateID ended, in the transaction that tells the outcome. Updated
// lets the rollout run. Everything else, a rollback, a failure or a withdrawal, fails it at the server stage, which
// changes nothing about what is held: a halted rollout that its start had closed is halted again (D-48). An update
// without a rollout, or one whose rollout has left the server stage, is no error and changes nothing, so a second outcome
// of one update does nothing.
func (s *Store) ServerEnded(ctx context.Context, tx *sql.Tx, updateID string, outcome selfupdatewire.Outcome, at time.Time) error {
	run, found, err := s.RunByUpdate(ctx, tx, updateID)
	if err != nil || !found || run.State != RunServer {
		return err
	}
	if outcome == selfupdatewire.OutcomeUpdated {
		return s.started(ctx, tx, run, at)
	}
	return s.failedAtServer(ctx, tx, run, at)
}

// Settle judges the open rollout by the version that runs. It is called once at each start, after the outcome of an
// unfinished update was told and before any worker runs. A finished rollout is left alone.
//
// A run that is running or halted stays when its target runs. A run still at the server stage goes on as running when its
// target runs, and has failed when the version it started from runs. Any other version closes the run as superseded and
// opens the gate: the server was updated or put back by hand, and no hold may outlive that (D-17).
//
// A run at the server stage whose target runs although no outcome was told is one whose server was brought to that
// version by other means, for example after its database was put back by hand. The rollout goes on, since the version is
// what it waited for, and the page says the same as after any update.
//
// unfinished says that there is an update whose outcome could not be read or told. A run at the server stage then waits
// for it, whatever runs.
func (s *Store) Settle(ctx context.Context, runningVersion string, unfinished bool) error {
	return s.InTx(ctx, func(tx *sql.Tx) error {
		run, found, err := s.OpenRun(ctx, tx)
		if err != nil || !found {
			return err
		}
		now := s.clock.Now()
		switch {
		case run.State == RunServer && unfinished:
			return nil
		case run.State == RunServer && runningVersion == run.ToVersion:
			return s.started(ctx, tx, run, now)
		case run.State == RunServer && runningVersion == run.FromVersion:
			return s.failedAtServer(ctx, tx, run, now)
		case run.State != RunServer && runningVersion == run.ToVersion:
			return nil
		}
		return s.supersede(ctx, tx, run, "", audit.SystemUpdate, now)
	})
}

// started moves a run from the server stage to running. Every run that does has one rollout.started, also with no row to
// update, so that the log never has an end of such a run without its start.
func (s *Store) started(ctx context.Context, tx *sql.Tx, run Run, at time.Time) error {
	if err := s.move(ctx, tx, run, RunMove{To: RunRunning, At: at}); err != nil {
		return err
	}
	return s.writeRunEntry(ctx, tx, run, starter(run), audit.ActionRolloutStarted)
}

// failedAtServer fails a run at the server stage, and halts again the one that its start had closed.
func (s *Store) failedAtServer(ctx context.Context, tx *sql.Tx, run Run, at time.Time) error {
	if err := s.move(ctx, tx, run, RunMove{To: RunFailed, At: at}); err != nil {
		return err
	}
	closed, found, err := oneRun(s.queries(tx).RolloutSupersededBy(ctx, run.ID))
	if err != nil || !found {
		return err
	}
	if err := s.move(ctx, tx, closed, RunMove{To: RunHalted, At: at}); err != nil {
		return err
	}
	return s.writeRunEntry(ctx, tx, closed, audit.SystemUpdate, audit.ActionRolloutReopened)
}

// supersede closes an open run. by is the run whose start closes it, or empty.
func (s *Store) supersede(ctx context.Context, tx *sql.Tx, run Run, by string, who audit.Actor, at time.Time) error {
	if err := s.move(ctx, tx, run, RunMove{To: RunSuperseded, At: at, SupersededBy: by}); err != nil {
		return err
	}
	return s.writeRunEntry(ctx, tx, run, who, audit.ActionRolloutSuperseded)
}

// writeRunEntry writes the entry of a change of the whole run.
func (s *Store) writeRunEntry(ctx context.Context, tx *sql.Tx, run Run, who audit.Actor, action string) error {
	return s.writeEntry(ctx, tx, entryOf(run, who, action, audit.ResultSuccess, map[string]string{
		"from": run.FromVersion, "to": run.ToVersion, "update_id": run.UpdateID,
	}))
}

func newID() (string, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return "", fmt.Errorf("rollout: make an ID: %w", err)
	}
	return id.String(), nil
}
