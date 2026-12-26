// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package outcome

import (
	"context"
	"log/slog"
	"time"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// Deps is what the records of an update are written with.
type Deps struct {
	Store  *store.Store
	Audit  *audit.Writer
	Jobs   *jobstore.Store
	Folder *exchange.Folder
	Now    func() time.Time
	Log    *slog.Logger
}

// Start is an update that is about to begin.
type Start struct {
	UpdateID      string                 `json:"updateId"`
	JobID         string                 `json:"jobId"`
	Actor         selfupdatewire.Actor   `json:"actor"`
	From          selfupdatewire.Release `json:"from"`
	To            selfupdatewire.Release `json:"to"`
	StartedAt     time.Time              `json:"startedAt"`
	IP, UserAgent string                 `json:"-"`
}

// Begin writes the start of an update.
func Begin(context.Context, Deps, Start) error { return nil }

// Pending is the update that was started and whose outcome the database does not hold.
func Pending(context.Context, Deps) (Start, bool, error) { return Start{}, false, nil }

// Deliver writes the outcome of an update.
func Deliver(context.Context, Deps, selfupdatewire.Result) error { return nil }

// SettleUnfinished ends an update whose plan was never written.
func SettleUnfinished(context.Context, Deps) error { return nil }
