// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package ingressdeploy

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/ingress"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/internal/stacks"
)

// rolloutReadLimit is how long one read of an environment's engines for a rollout may take. An engine that accepts a call
// and never answers would else hold the rollout's pass, and with it every time limit.
const rolloutReadLimit = 10 * time.Second

// RolloutFacts is what a rollout reads of a proxy or keepalived service, or of a standalone host's proxy container: the
// service, then its tasks, then the proxy nodes as TierPlan sees them, in that order, so that a task list is never older
// than the service it is compared with. It takes no lock and writes nothing. An environment without the service answers no
// name. An engine that cannot be read is rollout.ErrUnreachable, and one that refuses rollout.ErrNotAllowed.
func (s *Service) RolloutFacts(ctx context.Context, envID string, kind rollout.Kind) (rollout.ServiceFacts, error) {
	if kind != rollout.KindProxy && kind != rollout.KindKeepalived {
		return rollout.ServiceFacts{}, fmt.Errorf("ingressdeploy: no rollout facts for a %s", kind)
	}
	info, err := s.d.Envs.Info(ctx, envID)
	if err != nil {
		return rollout.ServiceFacts{}, fmt.Errorf("read the environment: %w", err)
	}
	f := rollout.ServiceFacts{Update: rollout.UpdateNone}
	var away []dockerx.NodeRow
	host := "" // the standalone host's ID, under which its one node is known
	read, cancel := context.WithTimeout(ctx, rolloutReadLimit)
	defer cancel()
	switch {
	case info.Swarm:
		f, away, err = s.swarmFacts(read, envID, kind)
	case len(info.Nodes) == 0 || !info.Nodes[0].Connected:
		err = rollout.ErrUnreachable
	default:
		host = info.Nodes[0].AgentID
		if kind == rollout.KindProxy {
			f, err = s.standaloneFacts(read, envID, host)
		}
	}
	if err != nil {
		return rollout.ServiceFacts{}, s.rolloutReadError(ctx, envID, kind, err)
	}
	f.Nodes, err = s.rolloutNodes(ctx, envID, host, away)
	if err != nil {
		return rollout.ServiceFacts{}, err
	}
	return f, nil
}

// rolloutReadError is the class of a read of an engine that failed. The engine's own words stay in the debug log.
func (s *Service) rolloutReadError(ctx context.Context, envID string, kind rollout.Kind, err error) error {
	if ctx.Err() != nil {
		return ctx.Err() // the caller gave up, which says nothing of the engine
	}
	class := rollout.ErrUnreachable
	if cerrdefs.IsPermissionDenied(err) || cerrdefs.IsUnauthorized(err) {
		class = rollout.ErrNotAllowed
	}
	s.log().Debug("a rollout could not read an engine", "environment", envID, "kind", kind, "error", err)
	return fmt.Errorf("ingressdeploy: read the %s of environment %s: %w", kind, envID, class)
}

// swarmFacts reads the service of kind and its tasks, and returns beside them the nodes that are down, drained or paused.
// A service of the name that is not TierPlan's counts as none.
func (s *Service) swarmFacts(ctx context.Context, envID string, kind rollout.Kind) (rollout.ServiceFacts, []dockerx.NodeRow, error) {
	name, owns := ingress.ServiceName, ingress.OwnsService
	if kind == rollout.KindKeepalived {
		name, owns = ingress.ServiceNameKeepalived, ingress.OwnsKeepalivedService
	}
	var (
		f    rollout.ServiceFacts
		away []dockerx.NodeRow
	)
	err := s.d.Engine.ClusterRead(ctx, envID, func(c *dockerx.Client) error {
		f, away = rollout.ServiceFacts{Update: rollout.UpdateNone}, nil // the read may be repeated on another manager
		d, _, err := c.ServiceInspect(ctx, name)
		if errors.Is(err, dockerx.ErrServiceNotFound) {
			d, err = dockerx.ServiceDetail{}, nil
		}
		if err != nil {
			return err
		}
		var rows []dockerx.TaskRow
		if owns(d.Name, d.Labels) {
			if rows, err = c.Tasks(ctx, dockerx.TaskFilter{ServiceIDs: []string{d.ID}}); err != nil {
				return err
			}
		}
		nodes, err := c.SwarmNodes(ctx)
		if err != nil {
			return err
		}
		out := map[string]bool{}
		for _, n := range nodes {
			if n.State != "ready" || n.Availability != "active" {
				away, out[n.ID] = append(away, n), true
			}
		}
		if !owns(d.Name, d.Labels) {
			return nil
		}
		f.ID, f.Name, f.Version, f.Image, f.Digest = d.ID, d.Name, d.Version, d.Image, imageDigest(d.Image)
		var tasks []rollout.TaskFact
		for _, t := range rows { // newest first
			if out[t.NodeID] {
				continue
			}
			state := rollout.TaskStateOf(t.State, t.Err)
			tasks = append(tasks, rollout.TaskFact{
				NodeID: t.NodeID, Image: t.Image, State: state,
				// A task that waits for the delay of its restart is desired ready, and is meant to run.
				WantedRunning: t.DesiredState == "running" || t.DesiredState == "ready",
				Started:       t.State == "running" || t.State == "complete" || (t.State == "failed" && t.ContainerID != ""),
			})
		}
		f.Tasks = rollout.NodeTasks(tasks)
		f.Update = borneOut(updateState(d.UpdateStatus), f.Image, f.Tasks)
		return nil
	})
	return f, away, err
}

// borneOut is the update's state as far as the tasks bear it out. The swarm drops the status when a service is written,
// but that of a roll that was under way can still show after it. A completed or a rolled-back update with a task that
// should run on another image, and a paused one with no task of the image at all, are of an earlier write, and are told as
// none, so that neither counts for this one (D-18).
func borneOut(u rollout.UpdateState, image string, tasks []rollout.TaskFact) rollout.UpdateState {
	switch u {
	case rollout.UpdateCompleted, rollout.UpdateRolledBack:
		if slices.ContainsFunc(tasks, func(t rollout.TaskFact) bool {
			return t.WantedRunning && !rollout.SameImage(t.Image, image)
		}) {
			return rollout.UpdateNone
		}
	case rollout.UpdatePaused:
		if !slices.ContainsFunc(tasks, func(t rollout.TaskFact) bool { return rollout.SameImage(t.Image, image) }) {
			return rollout.UpdateNone
		}
	}
	return u
}

// standaloneFacts reads the proxy container of a standalone host in the form of a service with one task. The image is the
// one its label holds, which is what the ensure loop compares.
func (s *Service) standaloneFacts(ctx context.Context, envID, host string) (rollout.ServiceFacts, error) {
	f := rollout.ServiceFacts{Update: rollout.UpdateNone}
	err := s.d.Engine.OnNode(ctx, envID, host, func(c *dockerx.Client) error {
		rows, err := c.ComposeContainers(ctx, ingress.ProjectName)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(rows, func(r dockerx.ComposeContainer) bool { return ingress.OwnsProxyContainer(r.Labels) })
		if i < 0 {
			return nil
		}
		r := rows[i]
		f.ID, f.Name, f.Image = r.ID, r.Name, cmp.Or(r.Labels[stacks.LabelStackImage], r.Image)
		f.Digest = cmp.Or(imageDigest(f.Image), imageDigest(r.Image))
		state := containerTaskState(r.State, r.Health)
		f.Tasks = []rollout.TaskFact{{
			NodeID: host, Image: f.Image, State: state, WantedRunning: true, Running: state == rollout.TaskRunning,
			Started: r.State != "created",
		}}
		return nil
	})
	return f, err
}

// containerTaskState is the word for a container by the engine's words for its state and health.
func containerTaskState(state, health string) rollout.TaskState {
	switch {
	case state == "running" && health == "starting":
		return rollout.TaskStarting
	case health == "unhealthy":
		return rollout.TaskNeverHealthy
	case state == "running":
		return rollout.TaskRunning
	case state == "restarting" || state == "exited" || state == "dead":
		return rollout.TaskExited
	}
	return rollout.TaskStarting
}

// imageDigest is the digest a reference names, "" when it names none.
func imageDigest(ref string) string {
	_, digest, _ := strings.Cut(ref, "@")
	return digest
}

// rolloutNodes are the enrolled proxy nodes of the environment, each with what proxyReady says of it, and beside them
// every node that is away and has none. host is the ID of a standalone host, whose node is named by it.
func (s *Service) rolloutNodes(ctx context.Context, envID, host string, away []dockerx.NodeRow) ([]rollout.NodeFact, error) {
	var out []rollout.NodeFact
	left := map[string]bool{} // the swarm node IDs that are away
	for _, n := range away {
		left[n.ID] = true
	}
	if s.d.Nodes != nil {
		rows, err := s.d.Nodes.ListNodes(ctx, envID)
		if err != nil {
			return nil, fmt.Errorf("list the ingress nodes: %w", err)
		}
		current, have := "", false
		if s.d.CurrentBundle != nil {
			current, have = s.d.CurrentBundle(envID)
		}
		for _, n := range rows {
			if n.Status != nodeActive {
				continue
			}
			out = append(out, rollout.NodeFact{
				ID: n.ID, SwarmNodeID: cmp.Or(host, n.SwarmNodeID), Name: n.Name, Version: n.Version,
				Connected: s.d.Live == nil || s.d.Live(n.ID), Ready: s.proxyReady(n, current, have),
				LastSeen: n.LastSeenAt, Away: left[n.SwarmNodeID],
			})
		}
	}
	for _, n := range away {
		if !slices.ContainsFunc(out, func(f rollout.NodeFact) bool { return f.SwarmNodeID == n.ID }) {
			out = append(out, rollout.NodeFact{SwarmNodeID: n.ID, Name: n.Hostname, Away: true})
		}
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
	case updatePaused, updateRollbackPaused:
		return rollout.UpdatePaused
	case "completed":
		return rollout.UpdateCompleted
	case updateRollbackStarted:
		return rollout.UpdateRollingBack
	case updateRollbackCompleted:
		return rollout.UpdateRolledBack
	}
	return rollout.UpdateUnknown
}
