// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package ingressdeploy

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/ingress"
	"github.com/ianglennon/tierplan/internal/ingress/ingressstore"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/proto/ingressbundle"
)

// VIPVerdict says whether an environment's keepalived may be touched, and whether it came back (D-19): who holds the
// address, whether that has settled, whether another node could take it, how many could hold it, and whether all of those
// have been read since since. The helpers' lines are those the reader keeps; it reads no log and changes nothing. Of the
// swarm it reads which nodes could hold the address.
//
// An environment without a virtual IP, and a reader that has not yet replayed the logs and settled, know nothing: only the
// number of possible nodes is told then. A node counts as holder, standby or heard only by a reading no older than
// vipReadFresh, so nothing old is told as good.
func (s *Service) VIPVerdict(ctx context.Context, envID string, since time.Time) (rollout.VIPState, error) {
	cfg, err := s.d.Store.GetVIP(ctx, envID)
	if errors.Is(err, ingressstore.ErrVIPNotFound) {
		return rollout.VIPState{}, nil
	}
	if err != nil || !cfg.Enabled {
		return rollout.VIPState{}, err
	}
	possible, err := s.vipPossible(ctx, envID)
	if err != nil {
		return rollout.VIPState{}, s.rolloutReadError(ctx, envID, rollout.KindKeepalived, err)
	}
	ready, err := s.vipProxyReady(ctx, envID)
	if err != nil {
		return rollout.VIPState{}, err
	}
	v := rollout.VIPState{Possible: len(possible)}
	e := s.vip.find(envID)
	if e == nil {
		return v, nil
	}
	e.mu.Lock()
	known := e.replayed && e.settled
	nodes := maps.Clone(e.view.Nodes)
	last, claimed := e.view.LastHolder, e.view.claimOpen()
	e.mu.Unlock()
	if !known {
		return v, nil
	}
	v.Known = true

	now := s.d.Clock.Now()
	fresh := func(n vipNode) bool { return !n.ReadAt.IsZero() && now.Sub(n.ReadAt) <= vipReadFresh }
	if h := holders(nodes); len(h) == 1 {
		v.Holder = h[0].NodeID
		v.HolderSettled = !claimed && last == v.Holder && fresh(h[0])
	}
	v.Heard = len(possible) > 0
	var standby []vipNode
	for id := range possible {
		n, seen := nodes[id]
		// A node whose keepalived is gone says nothing any more, whatever its last line was.
		running := seen && !n.Gone && fresh(n)
		v.Heard = v.Heard && running && n.ReadAt.After(since)
		if running && id != v.Holder && n.State == ingressbundle.VIPStateBackup && ready[id] {
			standby = append(standby, n)
		}
	}
	if len(standby) > 0 {
		v.Standby = slices.MinFunc(standby, compareVIPNodes).NodeID
	}
	return v, nil
}

// vipPossible are the swarm nodes that could hold the address now: those that are up and active and on which the swarm
// wants a keepalived task to run. A drained or a paused node is not one, and neither is a node the swarm has no task for.
func (s *Service) vipPossible(ctx context.Context, envID string) (map[string]bool, error) {
	ctx, cancel := context.WithTimeout(ctx, rolloutReadLimit)
	defer cancel()
	var out map[string]bool
	err := s.d.Engine.ClusterRead(ctx, envID, func(c *dockerx.Client) error {
		out = map[string]bool{} // the read may be repeated on another manager
		rows, err := c.Tasks(ctx, dockerx.TaskFilter{ServiceIDs: []string{ingress.ServiceNameKeepalived}})
		if dockerx.IsNotFound(err) {
			return nil // no service, so no node
		}
		if err != nil {
			return err
		}
		nodes, err := c.SwarmNodes(ctx)
		if err != nil {
			return err
		}
		up := map[string]bool{}
		for _, n := range nodes {
			up[n.ID] = n.State == "ready" && n.Availability == "active"
		}
		for _, t := range rows {
			if up[t.NodeID] && (t.DesiredState == "running" || t.DesiredState == "ready") {
				out[t.NodeID] = true
			}
		}
		return nil
	})
	return out, err
}
