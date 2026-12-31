// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// This file is what the record holds of a rollout: the update of the proxies, keepalived and agents after an update of
// TierPlan (Phase 54). Its job is a view of the rollout's own tables, which are the truth (D-26): like the job of an update
// it is never started in a hub, and it is written over in the transaction of each change. Nothing reads it to decide
// anything.

package jobstore

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// RolloutJobKind is the kind of the job that shows a rollout.
const RolloutJobKind = "fleet.update"

// RolloutJob is the job that shows a rollout as it stands.
type RolloutJob struct {
	ID, Owner string
	StartedAt time.Time
	// State is jobs.JobRunning while the rollout is open, and else jobs.JobDone, jobs.JobCancelled or jobs.JobFailed. A done
	// one with an item that is not done is recorded as jobs.JobPartial.
	State string
	// FinishedAt is when the rollout closed, zero while it is open.
	FinishedAt time.Time
	Items      []RolloutItem
}

// RolloutItem is one part of a rollout. Its label is made of the kind and the environment's name, and its code is one of the
// rollout's words: no image reference and no text of an engine.
type RolloutItem struct{ ID, Label, State, Code string }

// WriteRollout writes the job of a rollout over as it stands, in tx. It brings back a row that MarkInterrupted ended and
// inserts one that is not there. A row of another kind with the ID is left as it is.
func (s *Store) WriteRollout(ctx context.Context, tx *sql.Tx, job RolloutJob) error {
	state := job.State
	if state == jobs.JobDone && slices.ContainsFunc(job.Items, func(it RolloutItem) bool { return it.State != jobs.ItemDone }) {
		state = jobs.JobPartial
	}
	items := make([]item, 0, len(job.Items))
	for _, it := range job.Items {
		items = append(items, item{ID: it.ID, Label: it.Label, State: it.State, Code: it.Code, Result: map[string]string{}})
	}
	column, err := marshalItems(items)
	if err != nil {
		return err
	}
	if err := s.st.Q.WithTx(tx).UpsertWrittenJob(ctx, sqlc.UpsertWrittenJobParams{
		ID: job.ID, Kind: RolloutJobKind, Owner: job.Owner, State: state,
		CreatedAt: job.StartedAt.UnixNano(), FinishedAt: nullTime(job.FinishedAt), Items: column,
	}); err != nil {
		return fmt.Errorf("record the rollout's job: %w", err)
	}
	return nil
}
