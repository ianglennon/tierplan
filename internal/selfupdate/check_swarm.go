// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package selfupdate

import (
	"context"
	"errors"
	"slices"

	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/stackops"
)

// checkSwarm asks whether the swarm can carry an update of the server's service out now (D-13): it has a leader, this
// node is ready and active, so that the new task is placed, no update of the service runs, and the server's own task
// runs what the service names. The first of these that fails is the reason told. A service list takes 20 seconds to
// fail without a leader and is not asked for: /info says that the leader is gone, and the node, the service and its
// tasks are read one at a time. in is the install of a swarm service, and noSocket that the socket check found none,
// which it does without a warning.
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

	// Of the service only the name, the state of its update and the hashes of its template are used: its spec holds
	// secrets.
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

	// A way back writes the service with the image it names now and one replica (D-07). After a deploy that swarm
	// paused or left half done that is not what runs here, and what would start is the version that failed, or this one
	// with other variables, on this server's data. The rule of what runs the current spec is the one of the stack views.
	tasks, err := cli.Tasks(ctx, dockerx.TaskFilter{ServiceIDs: []string{service.ID}})
	if err != nil {
		return notRead("list the tasks of the service", err)
	}
	own := slices.IndexFunc(tasks, func(t dockerx.TaskRow) bool { return t.ID == in.taskID })
	if own < 0 {
		return notRead("find the server's own task", errors.New("swarm does not list the task that this container says it is"))
	}
	if !stackops.RunsTemplate(service, tasks[own], nodes) {
		c := failed(CheckSpecNotRunning)
		c.Service = service.Name
		return c
	}
	return Check{ID: SwarmCheck, State: Passed}
}
