// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package ingressdeploy

import (
	"context"
	"errors"
	"fmt"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/ingress"
	"github.com/ianglennon/tierplan/internal/rollout"
)

// RolloutFacts is what a rollout reads of a swarm's proxy: the service, then its tasks, then the proxy nodes as TierPlan
// sees them, in that order, so that a task list is never older than the service it is compared with. It takes no lock and
// writes nothing. A swarm without the service answers no name.
func (s *Service) RolloutFacts(ctx context.Context, envID string, kind rollout.Kind) (rollout.ServiceFacts, error) {
	if kind != rollout.KindProxy {
		return rollout.ServiceFacts{}, fmt.Errorf("ingressdeploy: no rollout facts for a %s", kind)
	}
	var f rollout.ServiceFacts
	if err := s.d.Engine.ClusterRead(ctx, envID, func(c *dockerx.Client) error {
		f = rollout.ServiceFacts{Update: rollout.UpdateNone} // the read may be repeated on another manager
		d, _, err := c.ServiceInspect(ctx, ingress.ServiceName)
		if errors.Is(err, dockerx.ErrServiceNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		tasks, err := c.Tasks(ctx, dockerx.TaskFilter{ServiceIDs: []string{d.ID}})
		if err != nil {
			return err
		}
		f.Name, f.Version, f.Image, f.Update = d.Name, d.Version, d.Image, updateState(d.UpdateStatus)
		for _, t := range tasks {
			f.Tasks = append(f.Tasks, rollout.TaskFact{
				NodeID: t.NodeID, Image: t.Image, WantedRunning: t.DesiredState == "running", Running: t.State == "running",
			})
		}
		return nil
	}); err != nil {
		return rollout.ServiceFacts{}, err
	}
	nodes, err := s.rolloutNodes(ctx, envID)
	if err != nil {
		return rollout.ServiceFacts{}, err
	}
	f.Nodes = nodes
	return f, nil
}

// rolloutNodes are the enrolled proxy nodes of the environment, each with what proxyReady says of it.
func (s *Service) rolloutNodes(ctx context.Context, envID string) ([]rollout.NodeFact, error) {
	if s.d.Nodes == nil {
		return nil, nil
	}
	rows, err := s.d.Nodes.ListNodes(ctx, envID)
	if err != nil {
		return nil, fmt.Errorf("list the ingress nodes: %w", err)
	}
	current, have := "", false
	if s.d.CurrentBundle != nil {
		current, have = s.d.CurrentBundle(envID)
	}
	var out []rollout.NodeFact
	for _, n := range rows {
		if n.Status != nodeActive {
			continue
		}
		out = append(out, rollout.NodeFact{
			ID: n.ID, SwarmNodeID: n.SwarmNodeID, Name: n.Name, Version: n.Version,
			Connected: s.d.Live == nil || s.d.Live(n.ID), Ready: s.proxyReady(n, current, have),
		})
	}
	return out, nil
}

// updateState is the word for the swarm's update state of a service.
func updateState(u *dockerx.ServiceUpdateStatus) rollout.UpdateState {
	if u == nil {
		return rollout.UpdateNone
	}
	switch u.State {
	case "":
		return rollout.UpdateNone
	case "updating":
		return rollout.UpdateUpdating
	case updatePaused, "rollback_paused":
		return rollout.UpdatePaused
	case "completed":
		return rollout.UpdateCompleted
	case "rollback_started":
		return rollout.UpdateRollingBack
	case updateRollbackCompleted:
		return rollout.UpdateRolledBack
	}
	return rollout.UpdateUnknown
}
