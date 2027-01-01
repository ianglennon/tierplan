// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package agents_test

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/swarm"

	"github.com/ianglennon/tierplan/internal/agents"
	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/rollout"
	"github.com/ianglennon/tierplan/proto/wire"
)

// The agents' stage of a rollout with the real updater, gate and coordinator, on the fake hub and engines.

// rollClock is the time of a rollout, which stands still.
type rollClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *rollClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *rollClock) After(time.Duration) <-chan time.Time { return nil }

// stageImage is the image the agents of the rig's swarm have, and stageNext the one the server brings.
var (
	stageImage = ownRepo + ":" + holdAgent + "@" + oldDigest
	stageNext  = ownRepo + ":0.5.1"
)

// stageFleet is a swarm of two nodes, "Production", and in some tests a standalone host, "Edge", with the coordinator that
// carries the rollout out.
type stageFleet struct {
	*holdRig
	clock  *rollClock
	engine *agentsEngine
	coord  *rollout.Coordinator
	m1, w1 agents.Agent
	// edge is the standalone host's environment, and host its agent.
	edge string
	host agents.Agent
}

func newStageFleet(t *testing.T) *stageFleet {
	t.Helper()
	f := &stageFleet{
		holdRig: newHoldRig(t), clock: &rollClock{now: holdAt},
		engine: &agentsEngine{hosts: map[string]*dockerx.Client{}},
	}
	f.m1, f.w1 = f.swarmNode(t, "n1", "manager"), f.swarmNode(t, "n2", "worker")
	f.leader(f.m1.ID)
	f.boot(t)
	return f
}

// withHost adds the standalone host of a second environment.
func (f *stageFleet) withHost(t *testing.T) {
	t.Helper()
	swarmEnv := f.env
	f.edge = f.create(t, "Edge").EnvID
	f.env = f.edge
	f.host = f.holdRig.host(t, "edge-1", holdAgent)
	f.env = swarmEnv
	f.engine.hosts[f.host.ID] = factsClient(t, agentHost(agentContainerRow("agent", ownRepo+":"+holdAgent, "running")))
}

// boot is a start of the server: a new updater, gate and coordinator on the same database.
func (f *stageFleet) boot(t *testing.T) {
	t.Helper()
	f.restart(t, holdServer)
	f.upd.WithHold(f.gate(holdServer).WithClock(f.clock)).WithEngine(f.engine)
	store := rollout.NewStore(f.st).WithAudit(audit.NewWriter(f.st, f.vlt, slog.New(slog.DiscardHandler), f.clock.Now)).
		WithClock(f.clock)
	f.coord = rollout.NewCoordinator(rollout.Options{
		Store: store, Agents: f.upd, Audit: audit.NewWriter(f.st, f.vlt, slog.New(slog.DiscardHandler), f.clock.Now),
		Clock: f.clock,
	})
	f.coord.HostsMayConnect()
	f.runs = store
}

// service makes the manager's engine hold the agent service on image at index, with tasks.
func (f *stageFleet) service(t *testing.T, image string, index uint64, updateState string, tasks ...swarm.Task) {
	t.Helper()
	row := agentServiceRow(image, updateState)
	row.Version = index
	f.engine.cluster = factsClient(t, dockertest.FakeConfig{
		SwarmState: "active", SwarmControl: true,
		NodeRows: []dockertest.FakeNode{
			{ID: "n1", Hostname: "n1", Role: "manager", Leader: true}, {ID: "n2", Hostname: "n2"},
		},
		ServiceRows: []dockertest.FakeService{row},
		Tasks:       tasks,
	})
}

// running is a running task of image on the node.
func running(id, node, image string, age int) swarm.Task {
	return agentTask(id, node, image, age, swarm.TaskStateRunning, swarm.TaskStateRunning, "", "c-"+id)
}

// unhealthy is a task of image that never connected.
func unhealthy(id, node, image string, age int) swarm.Task {
	return agentTask(id, node, image, age, swarm.TaskStateFailed, swarm.TaskStateShutdown, "dockerexec: unhealthy container", "c-"+id)
}

// atStart is the swarm before anything is written.
func (f *stageFleet) atStart(t *testing.T) {
	t.Helper()
	f.service(t, stageImage, 42, "", running("t1", "n1", stageImage, 1), running("t2", "n2", stageImage, 2))
}

// row is the agent row of an agent in env.
func (f *stageFleet) row(env, name string, a agents.Agent) rollout.Row {
	return rollout.Row{
		ID: "row-" + a.ID, EnvID: env, EnvName: name, Kind: rollout.KindAgent, NodeID: a.ID, NodeName: a.Node,
		State: rollout.StateQueued, ConnectedBefore: true, FromVersion: "v" + holdAgent, ToVersion: holdServer, ToImage: stageNext,
	}
}

func (f *stageFleet) step(t *testing.T) {
	t.Helper()
	if err := f.coord.Step(f.ctx); err != nil {
		t.Fatalf("Step: %v", err)
	}
}

// connectAll has every agent connect with the version it is given, and every other way of the automatic rules run.
func (f *stageFleet) connectAll(t *testing.T) {
	t.Helper()
	f.hub.set(f.env, f.m1, f.w1)
	as := []agents.Agent{f.m1, f.w1}
	if f.edge != "" {
		f.hub.set(f.edge, f.host)
		as = append(as, f.host)
	}
	for _, a := range as {
		f.upd.OnConnected(a)
	}
	f.upd.Sweep(f.env)
	if f.edge != "" {
		f.upd.Sweep(f.edge)
	}
}

// message is an update the hub got, without its ID.
type message struct{ agent, image string }

// wantMessages compares every message the hub got so far.
func (f *stageFleet) wantMessages(t *testing.T, when string, want ...message) {
	t.Helper()
	f.hub.mu.Lock()
	var got []message
	for _, s := range f.hub.sent {
		got = append(got, message{s.AgentID, s.Msg.Image})
	}
	f.hub.mu.Unlock()
	if !slices.Equal(got, want) {
		t.Fatalf("%s: the hub got %v, want %v", when, got, want)
	}
}

// states is what the run and each row say, by the row's agent.
func (f *stageFleet) wantRows(t *testing.T, when string, run rollout.RunState, want map[string]string) {
	t.Helper()
	got, found, err := f.runs.RunByID(f.ctx, nil, "run-1")
	if err != nil || !found || got.State != run {
		t.Fatalf("%s: the run is %s (%v), want %s", when, got.State, err, run)
	}
	rows, err := f.runs.Rows(f.ctx, nil, "run-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		w, ok := want[r.NodeID]
		if !ok {
			continue
		}
		said := string(r.State)
		if r.Reason != "" {
			said += " " + string(r.Reason)
		}
		if r.Rollback != "" {
			said += " " + string(r.Rollback)
		}
		if said != w {
			t.Fatalf("%s: the row of %s says %q, want %q", when, r.NodeName, said, w)
		}
	}
}

func (f *stageFleet) failedRow() string { return "row-" + f.m1.ID }

func (f *stageFleet) retry(t *testing.T, rowID string) {
	t.Helper()
	by := rollout.By{Actor: person}
	if err := f.runs.Retry(f.ctx, "run-1", rowID, by); err != nil {
		t.Fatalf("Retry: %v", err)
	}
}

func TestRolloutStageOfAgents(t *testing.T) {
	t.Run("one message per part, and after a failure none more", func(t *testing.T) {
		f := newStageFleet(t)
		f.withHost(t)
		f.atStart(t)
		f.run(t, rollout.RunRunning, f.proxyRow(rollout.StateUpdating),
			f.row(f.env, "Production", f.m1), f.row(f.env, "Production", f.w1), f.row(f.edge, "Edge", f.host))

		// Stage 2: agents that connect are sent nothing.
		f.connectAll(t)
		f.step(t)
		f.connectAll(t)
		f.wantMessages(t, "during stage 2")

		// Stage 3: one message for each part.
		f.moveRow(t, "row-proxy", rollout.StateUpdating, rollout.StateDone, "")
		f.step(t)
		both := []message{{f.host.ID, stageNext}, {f.m1.ID, stageNext}}
		f.wantMessages(t, "stage 3", both...)
		f.connectAll(t)
		f.step(t)
		f.wantMessages(t, "the old agents connect again", both...)

		// The host's agent refuses, and the swarm rolls through.
		f.upd.HandleResult(f.host.ID, wire.UpdateResult{ID: f.hub.sent[0].Msg.ID, Error: wire.UpdateErrFailed})
		f.service(t, stageNext, 43, "completed", running("t3", "n1", stageNext, 3), running("t4", "n2", stageNext, 4))
		f.m1.Version, f.w1.Version = "0.5.1", "0.5.1"
		f.hub.set(f.env, f.m1, f.w1)
		f.step(t)
		f.step(t)
		ended := map[string]string{f.m1.ID: "done", f.w1.ID: "done", f.host.ID: "failed write_failed unchanged"}
		f.wantRows(t, "halted", rollout.RunHalted, ended)
		f.wantMessages(t, "halted", both...)

		// Nothing more is sent: not by connects and sweeps, not by a new server on the same database.
		f.connectAll(t)
		f.step(t)
		f.boot(t)
		f.connectAll(t)
		f.step(t)
		f.connectAll(t)
		f.wantRows(t, "after a restart", rollout.RunHalted, ended)
		f.wantMessages(t, "after a restart", both...)

		// Tried again, the host is sent its update once more.
		f.retry(t, "row-"+f.host.ID)
		f.step(t)
		f.wantMessages(t, "tried again", append(both, message{f.host.ID, stageNext})...)
	})

	t.Run("a part tried again is written again, also while the earlier update is still tracked", func(t *testing.T) {
		f := newStageFleet(t)
		f.atStart(t)
		f.run(t, rollout.RunRunning, f.row(f.env, "Production", f.m1), f.row(f.env, "Production", f.w1))
		f.hub.set(f.env, f.m1, f.w1)
		f.step(t)
		once := message{f.m1.ID, stageNext}
		f.wantMessages(t, "opened", once)

		// Swarm takes it back. The updater waits its quarter of an hour for agents that will not come.
		f.service(t, stageImage, 44, "rollback_completed", running("t5", "n1", stageImage, 5),
			running("t2", "n2", stageImage, 2), unhealthy("t3", "n1", stageNext, 3))
		f.step(t)
		f.step(t)
		f.wantRows(t, "taken back", rollout.RunHalted,
			map[string]string{f.m1.ID: "failed not_connected done", f.w1.ID: "failed not_connected done"})
		if got := f.state(f.m1.ID); got != agents.UpdateUpdating {
			t.Fatalf("the updater's state = %q, want the earlier update still tracked", got)
		}
		f.connectAll(t)
		f.wantMessages(t, "halted", once)

		f.retry(t, f.failedRow())
		f.step(t)
		f.wantMessages(t, "tried again", once, once)
		f.step(t)
		f.connectAll(t)
		f.wantMessages(t, "and once only", once, once)
	})

	t.Run("a paused roll is put back through the updater", func(t *testing.T) {
		f := newStageFleet(t)
		f.atStart(t)
		f.run(t, rollout.RunRunning, f.row(f.env, "Production", f.m1), f.row(f.env, "Production", f.w1))
		f.hub.set(f.env, f.m1, f.w1)
		f.step(t)

		f.service(t, stageNext, 43, "paused", unhealthy("t3", "n2", stageNext, 3), running("t1", "n1", stageImage, 1))
		f.hub.set(f.env, f.m1)
		f.step(t)
		sent := []message{{f.m1.ID, stageNext}, {f.m1.ID, stageImage}}
		f.wantMessages(t, "put back", sent...)

		f.boot(t)
		f.step(t)
		f.connectAll(t)
		f.wantMessages(t, "after a restart", sent...)

		f.service(t, stageImage, 44, "completed", running("t4", "n1", stageImage, 4), running("t5", "n2", stageImage, 5))
		f.hub.set(f.env, f.m1, f.w1)
		f.step(t)
		f.step(t)
		f.wantRows(t, "back", rollout.RunHalted,
			map[string]string{f.m1.ID: "failed not_connected done", f.w1.ID: "failed not_connected done"})
		f.wantMessages(t, "back", sent...)
	})
}

// TestRolloutOutside: what the updater would never send an update to is told before the rollout waits for it (D-10).
func TestRolloutOutside(t *testing.T) {
	r := newUpdRig(t, holdServer)
	for version, want := range map[string]rollout.Reason{
		"0.5.1": "", "v0.5.1": "", "0.5.0": "", "0.4.0": "", "0.4.9": "",
		"0.3.0": rollout.ReasonVersionWindow, // two minors back
		"0.6.0": rollout.ReasonVersionWindow,
		"0.5.2": rollout.ReasonVersionWindow, // nothing is sent backwards
		"dev":   rollout.ReasonVersionWindow,
		"":      rollout.ReasonVersionWindow,
		// A prerelease of the target's numbers is not behind it for the updater, so it is left to the admin.
		"0.5.1-rc.1": rollout.ReasonVersionWindow,
	} {
		if got := r.upd.Outside(holdServer, version); got != want {
			t.Errorf("Outside(%s, %q) = %q, want %q", holdServer, version, got, want)
		}
	}
	// The too old of v0.0.x are outside every window but that of their own minor.
	if got := r.upd.Outside("v0.1.0", "0.0.9"); got != rollout.ReasonTooOld {
		t.Errorf("Outside(v0.1.0, 0.0.9) = %q, want too_old", got)
	}
	if got := r.upd.Outside("edge", "0.5.0"); got != "" {
		t.Errorf("a target that is no release compares nothing: %q", got)
	}
}

// claimWatch is the rollout's gate, which notes what the updater says of an agent at the instant a write is claimed.
type claimWatch struct {
	agents.Hold
	at func()
}

func (w claimWatch) Claim(ctx context.Context, v rollout.Verdict, serviceVersion uint64) (bool, error) {
	w.at()
	return w.Hold.Claim(ctx, v, serviceVersion)
}

// TestRolloutRetryForgetsTheEarlierFailure: a step of the rollout may read the agents as soon as the claim is in the
// database, so an earlier attempt's failure is gone before it, or it would fail the new attempt at once.
func TestRolloutRetryForgetsTheEarlierFailure(t *testing.T) {
	f := newStageFleet(t)
	f.withHost(t)
	f.atStart(t)
	f.run(t, rollout.RunRunning, f.row(f.edge, "Edge", f.host))
	f.hub.set(f.edge, f.host)
	f.step(t)
	f.upd.HandleResult(f.host.ID, wire.UpdateResult{ID: f.hub.sent[0].Msg.ID, Error: wire.UpdateErrBusy})
	f.step(t)
	f.step(t)
	f.wantRows(t, "refused", rollout.RunHalted, map[string]string{f.host.ID: "failed write_failed unchanged"})

	var atClaim []string
	f.upd.WithHold(claimWatch{Hold: f.gate(holdServer), at: func() { atClaim = append(atClaim, f.state(f.host.ID)) }})
	f.retry(t, "row-"+f.host.ID)
	f.step(t)
	if want := []string{agents.UpdateIdle}; !slices.Equal(atClaim, want) {
		t.Fatalf("the updater's states at the claim = %v, want %v", atClaim, want)
	}
	f.step(t)
	f.wantRows(t, "tried again", rollout.RunRunning, map[string]string{f.host.ID: "updating"})
}
