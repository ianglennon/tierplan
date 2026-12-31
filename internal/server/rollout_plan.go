// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/ingress/ingressstore"
	"github.com/ianglennon/tierplan/internal/ingressdeploy"
	"github.com/ianglennon/tierplan/internal/rollout"
)

// newRolloutPlanner makes the list of what an update covers from the server's parts: the environments, the ingress
// deployer's facts and the agent updater's. The rules are the planner's: what is here only asks.
func newRolloutPlanner(
	fleet rolloutFleet, ingress rollout.IngressPort, updater rollout.AgentPort, log *slog.Logger,
) *rollout.Planner {
	return &rollout.Planner{Fleet: fleet, Ingress: ingress, Agents: updater, Log: log}
}

// rolloutFleet is the server's side of rollout.FleetPort.
type rolloutFleet struct {
	envs       *envs.Service
	aggregator *envs.Aggregator
	// claim reads TierPlan's own route.
	claim func(context.Context) (ingressstore.SystemClaim, bool, error)
}

func (f rolloutFleet) Environments(ctx context.Context) ([]rollout.FleetEnvironment, error) {
	list, err := f.envs.List(ctx)
	if err != nil {
		return nil, err
	}
	claim, on, err := f.claim(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]rollout.FleetEnvironment, 0, len(list))
	for _, e := range list {
		out = append(out, rollout.FleetEnvironment{
			ID: e.ID, Name: e.Name, Agents: e.Kind == envs.KindAgent, ServesTierPlan: on && claim.EnvID == e.ID,
		})
	}
	return out, nil
}

// ReadOnly is what the agent says whose node a write of the environment would go to.
func (f rolloutFleet) ReadOnly(ctx context.Context, envID string) (bool, error) {
	nodeID, err := f.aggregator.ManagerNodeID(ctx, envID)
	if errors.Is(err, envs.ErrNodeUnavailable) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	in, err := f.envs.Input(ctx, envID, time.Now())
	if err != nil {
		return false, err
	}
	for _, a := range in.Agents {
		if a.ID == nodeID {
			return a.ReadOnly, nil
		}
	}
	return false, nil // the local socket, which never is
}

func (f rolloutFleet) Images(version string) rollout.Images {
	return rollout.Images{
		Proxy:      ingressdeploy.IngressImage(version),
		Keepalived: ingressdeploy.KeepalivedImage(version),
		Agent:      agents.AgentImage(version),
	}
}
