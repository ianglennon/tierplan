// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"log/slog"

	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/buildinfo"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/selfupdate/driver"
	"github.com/ianglennon/tierplan/internal/selfupdate/outcome"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/tunnel"
)

// newRolloutGate is the gate that the server's loops ask before they change an image, and its agent updater before it
// updates an agent (D-05). It answers from the rollout's tables and by the version that runs. Without a rollout it is open.
// A nil clock is the time as it is.
func newRolloutGate(st *store.Store, log *slog.Logger, clock rollout.Clock) *rollout.Holds {
	gate := rollout.NewHolds(st, buildinfo.Get().Version, log)
	if clock != nil {
		gate.WithClock(clock)
	}
	return gate
}

// WithRolloutLimits replaces how long a rollout waits, where a field is set; a zero field keeps the constant of
// internal/rollout (servertest.Options.RolloutLimits). It exists for tests that try a proxy that never gets ready: it is a
// Go option only, with no flag, variable or row behind it, so a production build always goes by the constants.
func WithRolloutLimits(l rollout.Limits) Option {
	return func(o *buildOptions) { o.rolloutLimits = l }
}

// rolloutDeps are what newRollout makes the rollout of a server from.
type rolloutDeps struct {
	// releases says whether this build can be updated to a release at all (release.Service.Checks).
	releases bool
	store    *store.Store
	audit    *audit.Writer
	// fleet, ingress and agents are what the planner and the drivers ask: the environments, the ingress deployer and the
	// agent updater.
	fleet   rolloutFleet
	ingress rollout.IngressPort
	agents  rollout.AgentPort
	// clock dates and paces the rollout; nil is the time as it is. A zero limit is the default.
	clock  rollout.Clock
	limits rollout.Limits
	log    *slog.Logger
}

// rolloutParts is what a built server holds of the rollout.
type rolloutParts struct {
	// store settles the open rollout at a start. Every build has it: one that is no release closes what it finds.
	store   *rollout.Store
	planner *rollout.Planner
	// The rest is nil without a release target, so that no run is ever written or carried out (D-05). outcome and driver
	// are what the records of an update and the driver of one are handed: an interface that is nil and not one around a
	// nil pointer, which they would call.
	coordinator *rollout.Coordinator
	outcome     outcome.Rollout
	driver      driver.Rollout
}

// newRollout builds the store, the planner and the coordinator with its drivers. It reads and writes nothing. The
// coordinator takes what was claimed before it was built for an earlier process's (D-29), so this runs before anything
// that writes to a host does. It opens nothing until it is told that the hosts may connect (HostsMayConnect).
func newRollout(d rolloutDeps) rolloutParts {
	runs := rollout.NewStore(d.store).WithAudit(d.audit)
	if d.clock != nil {
		runs.WithClock(d.clock)
	}
	parts := rolloutParts{store: runs, planner: newRolloutPlanner(d.fleet, d.ingress, d.agents, d.log)}
	if !d.releases {
		return parts
	}
	parts.coordinator = rollout.NewCoordinator(rollout.Options{
		Store: runs, Ingress: d.ingress, Agents: d.agents, Planner: parts.planner, Audit: d.audit, Clock: d.clock, Limits: d.limits,
		Log: d.log,
	})
	runs.WithWake(parts.coordinator.Wake)
	parts.outcome = runs
	parts.driver = rolloutDriver{Store: runs, planner: parts.planner}
	return parts
}

// wake is what calls for a pass of the coordinator soon, nil when there is none.
func (p rolloutParts) wake() func() {
	if p.coordinator == nil {
		return nil
	}
	return p.coordinator.Wake
}

// updateGate is the hold as the driver of an update closes it. An update that does not begin after all opens it again, and
// the hosts then get their time to connect anew.
type updateGate struct {
	*httpx.Hold
	coordinator *rollout.Coordinator
}

func (g updateGate) Lift() {
	g.Hold.Lift()
	g.coordinator.HostsMayConnect()
}

// rolloutDriver is the rollout as the driver of an update asks it: the store, and the list the planner makes.
type rolloutDriver struct {
	*rollout.Store
	planner *rollout.Planner
}

func (d rolloutDriver) Plan(ctx context.Context, from, to string) ([]rollout.Row, error) {
	plan, err := d.planner.Plan(ctx, from, to)
	return plan.Rows, err
}

// agentArrivals is the agent updater as the tunnel hub tells it of agents, with the coordinator woken beside it: an agent
// that connects may be the one a part waits for.
type agentArrivals struct {
	*agents.Updater
	wake func()
}

// ControlOpened implements tunnel.UpdateObserver.
func (a agentArrivals) ControlOpened(s *tunnel.Session) {
	a.Updater.ControlOpened(s)
	a.wake()
}
