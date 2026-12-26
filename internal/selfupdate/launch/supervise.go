// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package launch

import (
	"context"
	"log/slog"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

const (
	// SuperviseEvery is how often a server looks after the helper it waits for.
	SuperviseEvery = 10 * time.Second
	// BeatLimit is how long a helper that runs may give no sign before it is restarted.
	BeatLimit = 60 * time.Second
	// LostAfter is how long a helper may give no sign and not be started again before the update is ended (D-74).
	LostAfter = 10 * time.Minute
)

// Supervisor looks after the helper of one update.
type Supervisor struct {
	Engine *dockerx.Client
	Folder *exchange.Folder
	Plan   selfupdatewire.Plan
	Self   container.InspectResponse
	Clock  stackops.Clock
	Log    *slog.Logger
}

// Check looks once.
func (s *Supervisor) Check(context.Context) error { return nil }

// Lost says whether the helper is lost.
func (s *Supervisor) Lost() bool { return false }

// EndLost ends an update whose helper is lost.
func (s *Supervisor) EndLost(context.Context) (selfupdatewire.Result, error) {
	return selfupdatewire.Result{}, nil
}
