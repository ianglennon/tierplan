// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors
//go:build swarm

package agents_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/server/servertest"
	"github.com/ianglennon/tierplan/proto/wire"
)

// The two bad agent versions that `make agent-release-images` builds beside the good
// ones (testdata/broken-agent).
const (
	exitsRelease = "v0.2.2" // its command ends at once
	muteRelease  = "v0.2.3" // it runs and can never connect
)

// The waits of this test are failure deadlines. A roll back of one node takes well under
// a minute; most of a wait is the agents' reconnecting.
const (
	rollbackWait = 5 * time.Minute
	pauseWait    = 3 * time.Minute
)

// TestAgentServiceRollback is what swarm does with a bad version of the agent, on a real
// engine (FLEET-04, D-36): the agent's own update sets the failure action to rollback
// (D-23) and the image has a health check that passes only once its own version has
// connected (D-41), so both a version that dies and one that only looks alive stop at the
// first node and are taken back without any help. A roll that was left paused is taken
// back by the frozen update message with the previous image (D-40). No case uses a swarm
// rollback through the agent's socket.
func TestAgentServiceRollback(t *testing.T) {
	t.Run("a version that exits", func(t *testing.T) {
		r := startRollbackFix(t, 1, 2)
		r.rollsBackByItself(t, exitsRelease, "ended with status 1", endedWithOne)
	})
	t.Run("a version that never connects", func(t *testing.T) {
		r := startRollbackFix(t, 1, 2)
		r.rollsBackByItself(t, muteRelease, "was stopped as unhealthy", r.stoppedUnhealthy)
	})
	t.Run("a swarm of one node", func(t *testing.T) {
		// The only agent is the one that is replaced, so the server can reach nobody
		// while the bad version is in place.
		r := startRollbackFix(t, 1, 0)
		r.rollsBackByItself(t, muteRelease, "was stopped as unhealthy", r.stoppedUnhealthy)
	})
	t.Run("a paused roll is taken back with the previous image", func(t *testing.T) {
		// Three managers: whichever node swarm replaces first, a manager's agent stays.
		r := startRollbackFix(t, 3, 0)
		r.repairsAPausedRoll(t)
	})
}

// rollbackFix is a swarm with the old agent installed by the install command, and what
// its service looked like before anything was done to it.
type rollbackFix struct {
	*swarmFix
	nodes int
	// image is the previous image, as the service names it before the change.
	image string
	// roll is the service's parallelism, delay and order.
	roll string
}

func startRollbackFix(t *testing.T, managers, workers int) *rollbackFix {
	t.Helper()
	sw := dockertest.StartSwarm(t, "", managers, workers)
	for _, v := range []string{oldRelease, exitsRelease, muteRelease} {
		dockertest.LoadAgentImageAs(t, "tierplan-agent:"+v, agents.AgentImage(v), sw.Nodes()...)
	}
	dumpOnFailure(t, sw.Nodes()...)
	// The server updates the agents by itself, so the updates of this test are the ones a
	// server upgrade sends. It starts on the agents' version, which sends none.
	srv := servertest.Start(t, servertest.Options{Host: sw.Gateway, Version: oldRelease})
	r := &rollbackFix{
		swarmFix: &swarmFix{sw: sw, srv: srv, env: srv.CreateAgentEnvironment("")},
		nodes:    managers + workers,
	}
	r.install(t)
	r.waitSwarmOnline(t, r.nodes)
	svc := r.inspectAgentService(t)
	r.image, r.roll = svc.Spec.TaskTemplate.ContainerSpec.Image, rollSettings(svc)
	if !strings.HasPrefix(r.image, agents.AgentImage(oldRelease)) {
		t.Fatalf("the service runs %q, want %s", r.image, agents.AgentImage(oldRelease))
	}
	return r
}

// rollsBackByItself upgrades the server to version, whose agent image is bad, and waits
// for swarm to have taken the service back. why is true of the task that failed, and what
// says it in words: it shows why swarm took the service back.
func (r *rollbackFix) rollsBackByItself(t *testing.T, version, what string, why func(*testing.T, swarm.Task) bool) {
	t.Helper()
	start := time.Now()
	r.srv.Restart(version)
	r.waitBack(t, "swarm to roll the agent service back by itself", swarm.UpdateStateRollbackCompleted)
	// wall-clock: a measurement printed for people (the phase's time limits), nothing asserted
	t.Logf("measured: %s rolled back on engine %s, %d node(s), %s after the server's upgrade", version, r.sw.Engine, r.nodes, time.Since(start).Round(time.Second))

	// The history says how far the bad version got: one node, ever, so never more than one
	// at a moment.
	reached, bad := r.reachedBy(t, agents.AgentImage(version))
	if len(reached) != 1 {
		t.Errorf("%s ran on %d nodes, want the first one only:\n%s", version, len(reached), r.taskLines(t))
	}
	if !slices.ContainsFunc(bad, func(task swarm.Task) bool { return why(t, task) }) {
		t.Errorf("no task of %s %s:\n%s", version, what, r.taskLines(t))
	}
	// The server sent the one update of its upgrade and nothing after it: the way back was
	// swarm's alone.
	if sent := r.srv.AuditRows("agent.updated"); len(sent) != 1 {
		t.Errorf("the server sent %d updates, want the one of its upgrade: %+v", len(sent), sent)
	}
}

// repairsAPausedRoll starts a roll of the mute version by hand on a service set to pause,
// as a swarm installed before 0.5.0 does, and takes it back with the message the server
// already has: an update to the previous image, sent to a manager's agent that is still
// connected (D-40).
func (r *rollbackFix) repairsAPausedRoll(t *testing.T) {
	t.Helper()
	mute := agents.AgentImage(muteRelease)
	sh(t, r.sw.Managers[0], "docker service update --detach --no-resolve-image --update-failure-action pause --image "+mute+" "+agentName)

	var via servertest.Agent
	r.srv.WaitFor("the roll to pause at the first node", pauseWait, func() (bool, string) {
		svc := r.inspectAgentService(t)
		if svc.UpdateStatus == nil || svc.UpdateStatus.State != swarm.UpdateStatePaused {
			return false, updateStatus(svc) + "\n" + r.taskLines(t)
		}
		// A manager's agent that is connected and still runs the old version.
		for _, a := range r.srv.Agents(r.env.ID) {
			if a.Connected && a.AgentVersion == oldRelease && a.Role == "manager" {
				via = a
				return true, ""
			}
		}
		return false, "no manager agent is connected: " + agentLines(r.srv.Agents(r.env.ID))
	})
	if reached, _ := r.reachedBy(t, mute); len(reached) != 1 {
		t.Fatalf("the paused roll reached %d nodes with %s, want one:\n%s", len(reached), muteRelease, r.taskLines(t))
	}

	start := time.Now()
	msg := wire.Update{T: wire.TypeUpdate, ID: "take-it-back", Image: r.image}
	if err := r.srv.Core().Tunnel().SendUpdate(via.ID, msg); err != nil {
		t.Fatalf("send the update to the agent on %s: %v", via.Node, err)
	}
	// The agent writes the previous image, and its own rollback setting over the pause.
	r.waitBack(t, "the previous image to be on every node", swarm.UpdateStateCompleted)
	// wall-clock: a measurement printed for people (the phase's time limits), nothing asserted
	t.Logf("measured: a paused roll taken back on engine %s, %d nodes, %s after the update was sent", r.sw.Engine, r.nodes, time.Since(start).Round(time.Second))

	svc := r.inspectAgentService(t)
	if svc.Spec.UpdateConfig == nil || svc.Spec.UpdateConfig.FailureAction != swarm.UpdateFailureActionRollback {
		t.Errorf("the agent's write left the failure action %+v, want rollback", svc.Spec.UpdateConfig)
	}
}

// waitBack waits until the service is in state, names the previous image, runs it on every
// node and every agent is connected on the old version. It then holds the parallelism,
// delay and order to what they were before.
func (r *rollbackFix) waitBack(t *testing.T, what string, state swarm.UpdateState) {
	t.Helper()
	r.srv.WaitFor(what, rollbackWait, func() (bool, string) {
		svc := r.inspectAgentService(t)
		report := updateStatus(svc) + "\n" + r.taskLines(t)
		if svc.UpdateStatus == nil || svc.UpdateStatus.State != state || svc.Spec.TaskTemplate.ContainerSpec.Image != r.image {
			return false, report
		}
		var running int
		for _, task := range r.agentTasks(t) {
			if task.DesiredState != swarm.TaskStateRunning {
				continue
			}
			if task.Status.State != swarm.TaskStateRunning || task.Spec.ContainerSpec.Image != r.image {
				return false, report
			}
			running++
		}
		rows := r.srv.Agents(r.env.ID)
		if running != r.nodes || len(rows) != r.nodes {
			return false, fmt.Sprintf("%s\n%d running tasks, agents: %s", report, running, agentLines(rows))
		}
		for _, a := range rows {
			if !a.Connected || a.AgentVersion != oldRelease {
				return false, report + "\nagents: " + agentLines(rows)
			}
		}
		return true, ""
	})
	if got := rollSettings(r.inspectAgentService(t)); got != r.roll {
		t.Errorf("the service's roll settings are %s, before they were %s", got, r.roll)
	}
}

// inspectAgentService and agentTasks read the engine's own JSON through the node's CLI:
// only internal/dockerx may import the Docker client.
func (r *rollbackFix) inspectAgentService(t *testing.T) swarm.Service {
	t.Helper()
	var svc swarm.Service
	r.readEngine(t, "docker service inspect --format '{{json .}}' "+agentName, &svc)
	return svc
}

// agentTasks is every task of the agent service that the swarm remembers, oldest first.
func (r *rollbackFix) agentTasks(t *testing.T) []swarm.Task {
	t.Helper()
	var tasks []swarm.Task
	// Swarm may reap an old task between the list and the inspection: docker then prints the
	// others and exits non-zero.
	r.readEngine(t, "docker inspect $(docker service ps -q --no-trunc "+agentName+") 2>/dev/null || true", &tasks)
	slices.SortFunc(tasks, func(a, b swarm.Task) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return tasks
}

// readEngine decodes what line prints on the first manager into out. What it printed is
// not part of the failure message: a service's spec holds the agent's settings.
func (r *rollbackFix) readEngine(t *testing.T, line string, out any) {
	t.Helper()
	if err := json.Unmarshal([]byte(sh(t, r.sw.Managers[0], line)), out); err != nil {
		t.Fatalf("parse what %q printed: %v", line, err)
	}
}

// endedWithOne is whether swarm says that the task's program ended with status 1.
func endedWithOne(_ *testing.T, task swarm.Task) bool {
	return strings.Contains(task.Status.Err, "non-zero exit (1)")
}

// stoppedUnhealthy is whether the task's container, on its node, was left with a failed
// health check. The task itself says nothing of it: the agent exits cleanly on the engine's
// stop signal, so swarm records the task as complete.
func (r *rollbackFix) stoppedUnhealthy(t *testing.T, task swarm.Task) bool {
	t.Helper()
	if task.Status.ContainerStatus == nil || task.Status.ContainerStatus.ContainerID == "" {
		return false
	}
	host := strings.TrimSpace(sh(t, r.sw.Managers[0], "docker node inspect -f '{{.Description.Hostname}}' "+task.NodeID))
	i := slices.IndexFunc(r.sw.Nodes(), func(n *dockertest.Node) bool { return n.Hostname == host })
	if i < 0 {
		t.Fatalf("the task's node %q is not one of the swarm's", host)
	}
	// A container swarm has reaped since has no health to read.
	health := sh(t, r.sw.Nodes()[i], "docker inspect -f '{{.State.Health.Status}}' "+task.Status.ContainerStatus.ContainerID+" 2>/dev/null || true")
	return strings.TrimSpace(health) == "unhealthy"
}

// reachedBy is every node that was ever given a task with image, and those tasks.
func (r *rollbackFix) reachedBy(t *testing.T, image string) (nodes []string, tasks []swarm.Task) {
	t.Helper()
	for _, task := range r.agentTasks(t) {
		if task.Spec.ContainerSpec.Image != image {
			continue
		}
		if !slices.Contains(nodes, task.NodeID) {
			nodes = append(nodes, task.NodeID)
		}
		tasks = append(tasks, task)
	}
	return nodes, tasks
}

// taskLines is the task history for a failure message: node, image and state, and no
// part of the spec that could hold a setting.
func (r *rollbackFix) taskLines(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	for _, task := range r.agentTasks(t) {
		fmt.Fprintf(&b, "node %.8s %s wants %s is %s %s\n",
			task.NodeID, task.Spec.ContainerSpec.Image, task.DesiredState, task.Status.State, task.Status.Err)
	}
	return b.String()
}

func updateStatus(svc swarm.Service) string {
	if svc.UpdateStatus == nil {
		return "no update status"
	}
	return fmt.Sprintf("update status %s: %s", svc.UpdateStatus.State, svc.UpdateStatus.Message)
}

// rollSettings is the parallelism, delay and order of a service's updates.
func rollSettings(svc swarm.Service) string {
	c := svc.Spec.UpdateConfig
	if c == nil {
		return "none"
	}
	return fmt.Sprintf("parallelism %d, delay %s, order %q", c.Parallelism, c.Delay, c.Order)
}
