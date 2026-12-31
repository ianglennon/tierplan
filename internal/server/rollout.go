// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"log/slog"

	"github.com/ianglennon/tierplan/internal/buildinfo"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/selfupdate/driver"
	"github.com/ianglennon/tierplan/internal/selfupdate/outcome"
	"github.com/ianglennon/tierplan/internal/store"
)

// newRolloutGate is the gate that the server's loops ask before they change an image, and its agent updater before it
// updates an agent (D-05). It answers from the rollout's tables and by the version that runs. Without a rollout it is open.
func newRolloutGate(st *store.Store, log *slog.Logger) *rollout.Holds {
	return rollout.NewHolds(st, buildinfo.Get().Version, log)
}

// rolloutParts is what a built server holds of the rollout.
type rolloutParts struct {
	coordinator *rollout.Coordinator
	outcome     outcome.Rollout
	driver      driver.Rollout
}
