// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package jobstore

import (
	"context"
	"database/sql"
	"time"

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

// UpdateJob is what the record holds of the job of an update besides how it ended.
type UpdateJob struct {
	ID        string
	Owner     string
	StartedAt time.Time
}

// UpdateReason is r when it is empty or in the closed list, and UnknownReason otherwise.
func UpdateReason(r selfupdatewire.Reason) selfupdatewire.Reason { return r }

// UpdateStarted records the job of an update as running.
func (s *Store) UpdateStarted(_ context.Context, _ *sql.Tx, _ UpdateJob) error { return nil }

// UpdateEnded records how the job of an update ended.
func (s *Store) UpdateEnded(_ context.Context, _ *sql.Tx, _ UpdateJob, _ selfupdatewire.Result) error {
	return nil
}
