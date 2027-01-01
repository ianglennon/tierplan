// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// The list again when a stage opens, on a real database with the planner over a fleet as a test sets it. The drivers
// tell every part to wait, so that what the opening of a stage made of the rows can be read.

// openRig is a coordinator with a planner over w, past the settling time of its start.
func openRig(t *testing.T, w *world) *machineRig {
	t.Helper()
	r := startRig(t, w)
	r.clock.advance(SettleAfterStart)
	return r
}

// startRig is one as its process has just started.
func startRig(t *testing.T, w *world) *machineRig {
	t.Helper()
	r := newMachineRig(t)
	r.options.Planner = w.planner(r.clock)
	r.restart()
	for _, d := range r.drivers {
		d.before = func(part) (readiness, error) { return readiness{say: sayWait}, nil }
	}
	return r
}

// was is a row as the start of the update wrote it: of a node that was connected, unless it says offline.
func was(envID string, kind Kind, nodeID string, state RowState, reason Reason) Row {
	image := proxyNew
	switch kind {
	case KindKeepalived:
		image = vipNew
	case KindAgent:
		image = agentNew
	}
	row := Row{
		ID: strings.Join([]string{envID, string(kind), nodeID}, "-"), RunID: "run", EnvID: envID, EnvName: envID,
		Kind: kind, NodeID: nodeID, NodeName: nodeID, State: state, Reason: reason, ToVersion: "v0.5.1", ToImage: image,
		ConnectedBefore: reason != ReasonOffline && reason != ReasonUnreachable,
	}
	if nodeID != "" {
		row.FromVersion = "0.5.0"
	}
	return row
}

// numbered gives the rows their ordinals.
func numbered(rows ...Row) []Row {
	for i := range rows {
		rows[i].Ordinal = int64(i + 1)
	}
	return rows
}

// told is each row of the run: environment, kind, node, state and reason, in the order of the ordinals.
func (r *machineRig) told(t *testing.T) []string {
	t.Helper()
	return rowText(r.rows(t))
}

func (r *machineRig) wantRows(t *testing.T, when string, want ...string) {
	t.Helper()
	if got := r.told(t); !slices.Equal(got, want) {
		t.Fatalf("%s:\n got %q\nwant %q", when, got, want)
	}
}

// unchanged takes the pass of a new process, which makes the list once more, and fails when a row is not as it was.
func (r *machineRig) unchanged(t *testing.T, when string) {
	t.Helper()
	before := r.rows(t)
	r.restart()
	r.clock.advance(SettleAfterStart)
	r.step(t)
	if after := r.rows(t); !slices.Equal(after, before) {
		t.Fatalf("%s, asked again:\n got %+v\nwant %+v", when, after, before)
	}
}

// ordinals are the rows' ordinals by their ID.
func (r *machineRig) ordinals(t *testing.T) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	for _, row := range r.rows(t) {
		out[row.ID] = row.Ordinal
	}
	return out
}

// workOrder are the parts of the run in the order of the work.
func (r *machineRig) workOrder(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, p := range partsOf(r.run(t), r.rows(t), nil) {
		out = append(out, label(p.Key))
	}
	return out
}

// gone is a node of a swarm service as the swarm has it when it is down: without a task.
func gone(s *worldService, node string) *worldService {
	s.facts.Nodes = append(s.facts.Nodes, NodeFact{ID: "p-" + node, SwarmNodeID: node, Name: node, Version: "0.5.0", Away: true})
	return s
}

// TestStageOpensAgain: when a stage opens the list is made again. What came back is updated, what is new is added at its
// place, what is gone is skipped as removed (D-10, D-29), and what was skipped after a failure is left alone (D-16).
func TestStageOpensAgain(t *testing.T) {
	t.Run("the stage of the proxies and keepalived", func(t *testing.T) {
		w := &world{envs: []*worldEnv{
			// n1 is back, n2 went away, n3 left the swarm and n4 joined it. The host allows keepalived now.
			{env: named("b", "b"), proxy: gone(onNodes(proxyOld, "n1", "n4"), "n2"), keepalived: onNodes(vipOld, "n1"), possible: 1},
			{env: named("a-new", "a-new"), proxy: onNodes(proxyOld, "m1")},
			// A part that was skipped after a failure, with a node that was away then and one that is new.
			{env: named("f", "f"), proxy: onNodes(proxyOld, "f1", "f2", "f3")},
			// An environment that did not answer when the update started.
			{env: named("u", "u"), proxy: onNodes(proxyOld, "u1", "u2")},
		}}
		r := openRig(t, w)
		r.plan(t, aRun(RunRunning), numbered(
			was("b", KindProxy, "n1", StateSkipped, ReasonOffline),
			was("b", KindProxy, "n2", StateQueued, ""),
			was("b", KindProxy, "n3", StateQueued, ""),
			was("b", KindKeepalived, "n1", StateManual, ReasonNotAllowed),
			was("f", KindProxy, "f1", StateSkipped, ReasonAfterFailure),
			was("f", KindProxy, "f2", StateSkipped, ReasonOffline),
			was("g-removed", KindProxy, "g1", StateQueued, ""),
			was("u", KindProxy, "", StateSkipped, ReasonUnreachable),
		)...)
		ordinals := r.ordinals(t)

		r.step(t)
		want := []string{
			"b proxy n1 queued",
			"b proxy n2 skipped offline",
			"b proxy n3 skipped removed",
			"b keepalived n1 queued",
			"f proxy f1 skipped after_failure",
			"f proxy f2 skipped offline",
			"g-removed proxy g1 skipped removed",
			"u proxy u1 queued",
			"a-new proxy m1 queued",
			"b proxy n4 queued",
			"u proxy u2 queued",
		}
		r.wantRows(t, "stage 2", want...)
		for id, n := range ordinals {
			if got := r.ordinals(t)[id]; got != n {
				t.Errorf("row %s has the ordinal %d, it had %d", id, got, n)
			}
		}
		// The new rows are worked on at their place, whatever their ordinals.
		order := []string{"a-new/proxy", "b/proxy", "b/keepalived", "f/proxy", "g-removed/proxy", "u/proxy"}
		if got := r.workOrder(t); !slices.Equal(got, order) {
			t.Errorf("the order of work is %v, want %v", got, order)
		}
		placed := r.row(t, "u-proxy-")
		if placed.NodeID != "u1" || placed.NodeName != "u1" || placed.ServiceName != "tierplan-ingress" || !placed.ConnectedBefore {
			t.Errorf("the row that stood for the environment is %+v", placed)
		}
		if got := r.drivers[KindProxy].asked; len(got) == 0 || got[0].EnvID != "a-new" {
			t.Errorf("the first part asked for is %v, want the new environment's", got)
		}
		r.unchanged(t, "stage 2")
		r.wantRows(t, "stage 2, asked again", want...)
	})

	t.Run("the stage of the agents", func(t *testing.T) {
		off := managed(agentOn("o1", "0.5.0"))
		off.AutoUpdateOff = true
		back := managed(
			agentOn("a1", "0.5.0"),
			offline("a2"),
			agentOn("a3", "0.5.0"),
			agentOn("a5", "0.5.0"),
			agentOn("a6", "0.5.1"),
		)
		w := &world{envs: []*worldEnv{
			{env: named("s", "s"), proxy: onNodes(proxyNew, "n1"), agents: back},
			// Automatic updates were switched off since the start.
			{env: named("t", "t"), agents: off},
			{env: named("h", "a-host"), standalone: true, agents: hostsOf(agentOn("h1", "0.5.0"))},
		}}
		r := openRig(t, w)
		r.plan(t, aRun(RunRunning), numbered(
			was("s", KindProxy, "n1", StateDone, ""),
			was("s", KindAgent, "a1", StateSkipped, ReasonOffline),
			was("s", KindAgent, "a2", StateQueued, ""),
			was("s", KindAgent, "a3", StateManual, ReasonSelfUpdateOff),
			was("s", KindAgent, "a4", StateQueued, ""),
			// Its automatic updates were off at the start and are on again.
			was("s", KindAgent, "a5", StateSkipped, ReasonAutoOff),
			was("t", KindAgent, "o1", StateQueued, ""),
		)...)

		r.step(t)
		want := []string{
			"s proxy n1 done",
			"s agent a1 queued",
			"s agent a2 skipped offline",
			"s agent a3 queued",
			"s agent a4 skipped removed",
			"s agent a5 queued",
			"t agent o1 skipped auto_off",
			"h agent h1 queued",
			"s agent a6 queued",
		}
		r.wantRows(t, "stage 3", want...)
		if got := r.run(t).State; got != RunRunning {
			t.Errorf("the run is %s", got)
		}
		r.unchanged(t, "stage 3")

		// Switched on again: the next opening of the stage takes it up.
		off.AutoUpdateOff = false
		w.envs[1].agents = off
		r.restart()
		r.clock.advance(SettleAfterStart)
		r.step(t)
		want[6] = "t agent o1 queued"
		r.wantRows(t, "switched on again", want...)
	})

	t.Run("a stage opens once in a process", func(t *testing.T) {
		w := &world{envs: []*worldEnv{{env: named("s", "s"), proxy: onNodes(proxyOld, "n1")}}}
		r := openRig(t, w)
		r.plan(t, aRun(RunRunning), numbered(was("s", KindProxy, "n1", StateQueued, ""))...)
		r.step(t)
		w.envs[0].proxy = gone(onNodes(proxyOld), "n1")
		r.passes(t, 3)
		r.wantRows(t, "the list was not made again", "s proxy n1 queued")
	})

	t.Run("the run is not done before the agents' stage was opened", func(t *testing.T) {
		w := &world{envs: []*worldEnv{{env: named("s", "s"), agents: managed(agentOn("a1", "0.5.0"))}}}
		r := openRig(t, w)
		// Nothing was to be done at the start: the agent's environment is new.
		r.plan(t, aRun(RunRunning))
		r.step(t)
		r.wantRows(t, "a new environment", "s agent a1 queued")
		if got := r.run(t).State; got != RunRunning {
			t.Errorf("the run is %s", got)
		}
	})

	t.Run("the last proxy does not end the run", func(t *testing.T) {
		w := &world{envs: []*worldEnv{{env: named("s", "s"), proxy: onNodes(proxyOld, "n1")}}}
		r := openRig(t, w)
		r.drivers[KindProxy].before = nil
		r.drivers[KindProxy].look = func(p part) ([]observation, error) { return all(p, StateDone, ""), nil }
		r.plan(t, aRun(RunRunning), numbered(was("s", KindProxy, "n1", StateQueued, ""))...)
		r.step(t)
		// The proxies are done, and meanwhile an agent's environment has appeared.
		w.envs = append(w.envs, &worldEnv{env: named("t", "t"), agents: managed(agentOn("a1", "0.5.0"))})
		r.step(t)
		if got := r.run(t).State; got != RunRunning {
			t.Fatalf("the run is %s before the agents' stage was opened", got)
		}
		r.step(t)
		r.wantRows(t, "the agents' stage", "s proxy n1 done", "t agent a1 queued")
	})

	t.Run("with nothing anywhere the run ends", func(t *testing.T) {
		r := openRig(t, &world{})
		r.plan(t, aRun(RunRunning))
		r.step(t)
		if got := r.run(t).State; got != RunDone {
			t.Errorf("the run is %s", got)
		}
	})

	t.Run("a list that cannot be made leaves the stage shut", func(t *testing.T) {
		w := &world{envs: []*worldEnv{{env: named("s", "s"), proxy: &worldService{err: errors.New("the database")}}}}
		r := openRig(t, w)
		r.plan(t, aRun(RunRunning), numbered(was("s", KindProxy, "n1", StateQueued, ""))...)
		if err := r.c.Step(t.Context()); err == nil {
			t.Fatal("no error")
		}
		r.wantRows(t, "unread", "s proxy n1 queued")
		if got := r.drivers[KindProxy].asked; len(got) != 0 {
			t.Errorf("the driver was asked: %v", got)
		}
		w.envs[0].proxy = onNodes(proxyOld, "n1")
		r.step(t)
		if got := r.drivers[KindProxy].asked; len(got) != 1 {
			t.Errorf("the driver was asked %d times", len(got))
		}
	})

	t.Run("a halted run is left as it is", func(t *testing.T) {
		w := &world{}
		r := openRig(t, w)
		r.plan(t, aRun(RunHalted), numbered(was("s", KindProxy, "n1", StateQueued, ""))...)
		r.step(t)
		r.wantRows(t, "halted", "s proxy n1 queued")
	})
}

// TestStageWaitsAfterAStart: after a start of the server every agent and proxy needs up to a minute to return, so no one
// is called offline until then, and a stage opens at once when everything that was there before is (D-29).
func TestStageWaitsAfterAStart(t *testing.T) {
	disconnected := func() *worldService {
		s := onNodes(proxyOld, "n1")
		s.facts.Nodes[0].Connected, s.facts.Nodes[0].Ready = false, false
		return s
	}
	rows := func() []Row {
		return numbered(was("s", KindProxy, "n1", StateQueued, ""), was("s", KindAgent, "a1", StateQueued, ""))
	}
	for name, c := range map[string]struct {
		proxy  func() *worldService
		agents AgentFacts
		// after is what the rows say once the time is over and nothing came back.
		after []string
	}{
		"a proxy that is not back": {
			proxy: disconnected, agents: managed(agentOn("a1", "0.5.0")),
			after: []string{"s proxy n1 queued", "s agent a1 queued"},
		},
		"an environment that does not answer yet": {
			proxy:  func() *worldService { return &worldService{err: ErrUnreachable} },
			agents: managed(agentOn("a1", "0.5.0")),
			after:  []string{"s proxy n1 skipped unreachable", "s agent a1 queued"},
		},
		"a new node that is away": {
			proxy:  func() *worldService { return gone(onNodes(proxyOld, "n1"), "n2") },
			agents: managed(agentOn("a1", "0.5.0")),
			after:  []string{"s proxy n1 queued", "s agent a1 queued", "s proxy n2 skipped offline"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := &world{envs: []*worldEnv{{env: named("s", "s"), proxy: c.proxy(), agents: c.agents}}}
			r := startRig(t, w)
			r.plan(t, aRun(RunRunning), rows()...)
			before := r.told(t)
			for _, after := range []time.Duration{0, SettleAfterStart - time.Second} {
				r.at(t, begin, after)
				r.wantRows(t, fmt.Sprintf("%v after the start", after), before...)
				if got := r.drivers[KindProxy].asked; len(got) != 0 {
					t.Fatalf("%v after the start the driver was asked: %v", after, got)
				}
			}
			r.at(t, begin, SettleAfterStart)
			r.wantRows(t, "once the time is over", c.after...)
		})
	}

	t.Run("the agents", func(t *testing.T) {
		w := &world{envs: []*worldEnv{{env: named("s", "s"), agents: managed(offline("a1"))}}}
		r := startRig(t, w)
		r.plan(t, aRun(RunRunning), numbered(was("s", KindAgent, "a1", StateQueued, ""))...)
		r.at(t, begin, SettleAfterStart-time.Second)
		r.wantRows(t, "while it may still come", "s agent a1 queued")
		r.at(t, begin, SettleAfterStart)
		r.wantRows(t, "once the time is over", "s agent a1 skipped offline")
	})

	t.Run("at once when all are back", func(t *testing.T) {
		// The host that was away at the start already is not waited for.
		w := &world{envs: []*worldEnv{{env: named("s", "s"), proxy: disconnected(), agents: managed(offline("a2"))}}}
		r := startRig(t, w)
		r.plan(t, aRun(RunRunning), numbered(
			was("s", KindProxy, "n1", StateQueued, ""),
			was("s", KindAgent, "a2", StateSkipped, ReasonOffline),
		)...)
		r.step(t)
		if got := r.drivers[KindProxy].asked; len(got) != 0 {
			t.Fatalf("the driver was asked: %v", got)
		}
		w.envs[0].proxy = onNodes(proxyOld, "n1")
		r.at(t, begin, time.Second)
		if got := r.drivers[KindProxy].asked; len(got) != 1 {
			t.Errorf("the driver was asked %d times, want once", len(got))
		}
	})
}

// TestAKindThatThisVersionDoesNotKnow: a row of a kind that this version does not have is skipped, and does not stop the
// run (D-47).
func TestAKindThatThisVersionDoesNotKnow(t *testing.T) {
	r := newMachineRig(t)
	if _, err := r.db.Write.Exec(`PRAGMA ignore_check_constraints = ON`); err != nil {
		t.Fatal(err)
	}
	r.plan(t, aRun(RunRunning), numbered(
		was("s", Kind("relay"), "n1", StateQueued, ""),
		was("s", Kind("relay"), "n2", StateDone, ""),
		was("s", KindProxy, "n1", StateQueued, ""),
	)...)
	r.drivers[KindProxy].look = func(p part) ([]observation, error) { return all(p, StateDone, ""), nil }
	r.passes(t, 3)
	r.wantRows(t, "at the end", "s relay n1 skipped removed", "s relay n2 done", "s proxy n1 done")
	if got := r.run(t).State; got != RunDone {
		t.Errorf("the run is %s", got)
	}
}
