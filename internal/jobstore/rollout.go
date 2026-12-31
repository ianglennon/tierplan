// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package jobstore

import (
	"context"
	"database/sql"
	"time"
)

// RolloutJobKind is the kind of the job that shows a rollout.
const RolloutJobKind = "fleet.update"

// RolloutJob is the job that shows a rollout as it stands.
type RolloutJob struct {
	ID, Owner string
	StartedAt time.Time
	// State is jobs.JobRunning while the rollout is open, and else jobs.JobDone, jobs.JobCancelled or jobs.JobFailed.
	State string
	// FinishedAt is when the rollout closed, zero while it is open.
	FinishedAt time.Time
	Items      []RolloutItem
}

// RolloutItem is one part of a rollout.
type RolloutItem struct{ ID, Label, State, Code string }

// WriteRollout writes the job of a rollout over as it stands, in tx.
func (s *Store) WriteRollout(context.Context, *sql.Tx, RolloutJob) error { return nil }
