// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// This file is what the record holds of an update of TierPlan itself (Phase 52). Such a job is never started in a hub,
// since the process that accepts the update ends before the update does: the old server writes the row straight into the
// database, before the snapshot, and whichever server runs afterwards writes its end (D-15, D-39). Both writes are made
// inside the caller's transaction, with what else is written of the update.

package jobstore

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// SelfUpdateJobKind is the kind of the job of an update of TierPlan itself.
const SelfUpdateJobKind = "self_update"

// SelfUpdateItemID is the ID of the one item of that job, and SelfUpdateItemLabel its label.
const (
	SelfUpdateItemID    = "update"
	SelfUpdateItemLabel = "Update TierPlan"
)

// UnknownReason stands for a reason that is not one of the exchange format's.
const UnknownReason selfupdatewire.Reason = "unknown"

// What the item of an update that did not end as updated says.
const (
	messageUpdateRolledBack = "TierPlan went back to the version it ran before the update."
	messageUpdateFailed     = "The update of TierPlan failed."
)

// UpdateJob is what the record holds of the job of an update besides how it ended.
type UpdateJob struct {
	ID        string
	Owner     string
	StartedAt time.Time
}

// UpdateReason is r when it is empty or in the exchange format's closed list, and UnknownReason otherwise. A reason is
// read from a file, so no other text of it is kept (D-40).
func UpdateReason(r selfupdatewire.Reason) selfupdatewire.Reason {
	switch r {
	case "", selfupdatewire.ReasonSnapshotFailed, selfupdatewire.ReasonHelperUnclaimed, selfupdatewire.ReasonServerStopped,
		selfupdatewire.ReasonStopFailed, selfupdatewire.ReasonCreateFailed, selfupdatewire.ReasonConnectFailed,
		selfupdatewire.ReasonConfigDiffers, selfupdatewire.ReasonStartFailed, selfupdatewire.ReasonExited,
		selfupdatewire.ReasonRestarted, selfupdatewire.ReasonUnhealthy, selfupdatewire.ReasonReadyTimeout,
		selfupdatewire.ReasonRestoreFailed, selfupdatewire.ReasonOldUnhealthy, selfupdatewire.ReasonStateChanged:
		return r
	}
	return UnknownReason
}

// UpdateStarted records the job of an update as running, in tx.
func (s *Store) UpdateStarted(ctx context.Context, tx *sql.Tx, job UpdateJob) error {
	items, err := updateItems(item{State: jobs.ItemRunning})
	if err != nil {
		return err
	}
	if err := s.st.Q.WithTx(tx).InsertJob(ctx, sqlc.InsertJobParams{
		ID: job.ID, Kind: SelfUpdateJobKind, Owner: job.Owner, State: jobs.JobRunning,
		CreatedAt: job.StartedAt.UnixNano(), Items: items,
	}); err != nil {
		return fmt.Errorf("record the update as started: %w", err)
	}
	return nil
}

// UpdateEnded records in tx how the job of an update ended: done when res says updated, and failed with the reason as the
// item's code otherwise. It writes over a row that is running, interrupted or ended, and inserts one that is not there.
// The end is res's, so that telling one result twice gives one row.
func (s *Store) UpdateEnded(ctx context.Context, tx *sql.Tx, job UpdateJob, res selfupdatewire.Result) error {
	state, it := jobs.JobDone, item{State: jobs.ItemDone}
	if res.Outcome != selfupdatewire.OutcomeUpdated {
		state, it = jobs.JobFailed, item{State: jobs.ItemFailed, Code: string(UpdateReason(res.Reason)), Message: messageUpdateFailed}
		if it.Code == "" {
			it.Code = string(UnknownReason)
		}
		if res.Outcome == selfupdatewire.OutcomeRolledBack {
			it.Message = messageUpdateRolledBack
		}
	}
	items, err := updateItems(it)
	if err != nil {
		return err
	}
	finished := res.FinishedAt
	if finished.IsZero() {
		finished = s.now()
	}
	started := job.StartedAt
	if started.IsZero() {
		started = finished
	}
	if err := s.st.Q.WithTx(tx).UpsertUpdateEnded(ctx, sqlc.UpsertUpdateEndedParams{
		ID: job.ID, Kind: SelfUpdateJobKind, Owner: job.Owner, State: state,
		CreatedAt: started.UnixNano(), FinishedAt: nullTime(finished), Items: items,
	}); err != nil {
		return fmt.Errorf("record how the update ended: %w", err)
	}
	return nil
}

// updateItems is the items column of the job of an update, whose one item is it.
func updateItems(it item) (string, error) {
	it.ID, it.Label, it.Result = SelfUpdateItemID, SelfUpdateItemLabel, map[string]string{}
	return marshalItems([]item{it})
}
