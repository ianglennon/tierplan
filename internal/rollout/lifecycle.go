// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// ErrRunning says that a rollout is under way, so no other one can begin (D-45).
var ErrRunning = errors.New("rollout: a rollout is running")

// Start is an update of the server that is about to begin, with what is to follow it.
type Start struct {
	UpdateID, JobID string
	Actor           selfupdatewire.Actor
	From, To        string
	Rows            []Row
}

// Begin is not built yet.
func (s *Store) Begin(context.Context, *sql.Tx, Start) error { return errNotBuilt }

// ServerEnded is not built yet.
func (s *Store) ServerEnded(context.Context, *sql.Tx, string, selfupdatewire.Outcome, time.Time) error {
	return errNotBuilt
}

// Settle is not built yet.
func (s *Store) Settle(context.Context, string, bool) error { return errNotBuilt }
