// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"context"
	"errors"
	"slices"

	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/dockerx"
)

// checkSwarm asks whether the swarm can carry an update of the server's service out now (D-13): it has a leader, this
// node is ready and active, so that the new task is placed, and no update of the service runs. The first of these that
// fails is the reason told. A service list takes 20 seconds to fail without a leader and is not asked for: /info says
// that the leader is gone, and the node and the service are read one at a time. in is the install of a swarm service,
// and noSocket that the socket check found none, which it does without a warning.
func (s *Service) checkSwarm(ctx context.Context, cli *dockerx.Client, in Install, noSocket bool) Check {
	unread := Check{ID: SwarmCheck, State: NotChecked, Reason: CheckEngineNoAnswer}
	failed := func(reason CheckReason) Check { return Check{ID: SwarmCheck, State: Failed, Reason: reason} }
	notRead := func(step string, err error) Check {
		if !noSocket {
			s.warnCheck(SwarmCheck, step, err)
		}
		return unread
	}
	if cli == nil {
		return unread
	}

	host, err := cli.SelfHost(ctx)
	if err != nil {
		return notRead("read the swarm from the engine info", err)
	}
	// A manager that still says it controls the swarm and names an error beside it has lost the leader.
	if host.Control && host.SwarmError != "" {
		s.o.Log.Debug("the swarm reports an error", "error", host.SwarmError)
		return failed(CheckNoQuorum)
	}

	nodes, err := cli.SwarmNodes(ctx)
	if err != nil {
		return notRead("list the swarm nodes", err)
	}
	i := slices.IndexFunc(nodes, func(n dockerx.NodeRow) bool { return n.ID == host.NodeID })
	if i < 0 {
		return notRead("find this node in the swarm", errors.New("the swarm does not list the node this engine says it is"))
	}
	var reason CheckReason
	switch node := nodes[i]; {
	case node.State != string(swarm.NodeStateReady):
		reason = CheckNodeNotReady
	case node.Availability != string(swarm.NodeAvailabilityActive):
		reason = CheckNodeNotActive
	}
	if reason != "" {
		c := failed(reason)
		c.Node = nodes[i].Hostname
		return c
	}

	// Of the service only the name and the state of its update are used: its spec holds secrets.
	service, _, err := cli.ServiceInspect(ctx, in.serviceID)
	if err != nil {
		return notRead("read the service", err)
	}
	if u := service.UpdateStatus; u != nil {
		switch swarm.UpdateState(u.State) {
		case swarm.UpdateStateUpdating, swarm.UpdateStateRollbackStarted:
			c := failed(CheckUpdateRunning)
			c.Service = service.Name
			return c
		}
	}
	return Check{ID: SwarmCheck, State: Passed}
}
