// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"context"
	"log/slog"
	"slices"
	"testing"
)

// listed is a fleet of which only the environments are asked.
type listed []string

func (l listed) Environments(context.Context) ([]FleetEnvironment, error) {
	var out []FleetEnvironment
	for _, id := range l {
		out = append(out, FleetEnvironment{ID: id, Name: id, Agents: true})
	}
	return out, nil
}

func (listed) ReadOnly(context.Context, string) (bool, error) { return false, nil }
func (listed) Images(string) Images                           { return Images{} }

// endRig is a coordinator with both ports over two environments that have rows, and a third that joined since.
func endRig(t *testing.T) (*agentRig, *stagePort) {
	t.Helper()
	r := newAgentRig(t, twoNodeSwarm, oneHostOf)
	ingress := &stagePort{}
	r.options.Ingress = ingress
	r.options.Planner = &Planner{Fleet: listed{"a", "h", "new"}, Ingress: ingress, Agents: r.port}
	r.port.send = func(string) {}
	r.restart()
	return r, ingress
}

// sweptOf are the environments the updater was asked to sweep, sorted.
func sweptOf(r *agentRig) []string { return slices.Sorted(slices.Values(r.port.sweeps)) }

// TestEndTellsTheWriters: what an admin's End releases is taken along at once (D-50). The updater sweeps every environment,
// which it does not do by itself for an agent that is connected already, and every loop is woken. A process tells them once,
// and a process that started after the End tells them too.
func TestEndTellsTheWriters(t *testing.T) {
	all := []string{"a", "h", "new"}
	r, ingress := endRig(t)
	failed := fleet(twoNodeSwarm, oneHostOf)
	for i := range failed {
		failed[i].State = StateFailed
	}
	r.plan(t, aRun(RunHalted), failed...)
	r.step(t)
	if len(r.port.sweeps) != 0 || ingress.wakes != 0 {
		t.Fatalf("while halted: sweeps %v, wakes %d", r.port.sweeps, ingress.wakes)
	}

	if err := r.s.WithAudit(r.options.Audit).End(context.Background(), "run", bob); err != nil {
		t.Fatal(err)
	}
	r.step(t)
	if got := sweptOf(r); !slices.Equal(got, all) || ingress.wakes != len(all) {
		t.Fatalf("after End: sweeps %v, wakes %d; want %v and %d wakes", got, ingress.wakes, all, len(all))
	}
	r.step(t)
	r.step(t)
	if got := sweptOf(r); !slices.Equal(got, all) || ingress.wakes != len(all) {
		t.Errorf("further passes told again: sweeps %v, wakes %d", got, ingress.wakes)
	}

	r.port.sweeps, ingress.wakes = nil, 0
	r.restart()
	r.step(t)
	r.step(t)
	if got := sweptOf(r); !slices.Equal(got, all) || ingress.wakes != len(all) {
		t.Errorf("a new process: sweeps %v, wakes %d; want %v once", got, ingress.wakes, all)
	}
}

// TestDoneTellsTheWriters: a run that finished holds nothing but what was skipped after a failure, which the gate keeps
// (D-16). A host that came back while it was held, and one that joined since the start, follows without connecting again
// (D-10).
func TestDoneTellsTheWriters(t *testing.T) {
	all := []string{"a", "h", "new"}
	r, ingress := endRig(t)
	// The host was away when its turn came, and the swarm is the last part under way.
	rows := fleet(twoNodeSwarm, oneHostOf)
	for i := range rows {
		rows[i].ToImage, rows[i].State = agentNew, StateVerifying
		if rows[i].EnvID == "h" {
			rows[i].State, rows[i].Reason, rows[i].EndedAt = StateSkipped, ReasonOffline, begin
		} else {
			rows[i].StartedAt, rows[i].SentAt, rows[i].ServiceVersion = begin, begin, 10
		}
	}
	r.plan(t, aRun(RunRunning), rows...)
	r.port.facts["a"], r.port.facts["h"] = rolled(), hostsOf(agentOn("h1", "0.5.0"))
	r.port.send = func(envID string) { r.updaterSends(t, envID) }
	r.updaterSends(t, "h") // it connects, and is held
	if len(r.sent) != 0 {
		t.Fatalf("sent %v while the rollout runs", r.sent)
	}
	r.step(t)
	if got := r.run(t).State; got != RunDone {
		t.Fatalf("the run is %s, want it done", got)
	}
	r.port.sweeps, ingress.wakes = nil, 0 // the first pass of a process wakes what is under way
	r.passes(t, 3)
	if got := sweptOf(r); !slices.Equal(got, all) || ingress.wakes != len(all) {
		t.Errorf("after the end: sweeps %v, wakes %d; want %v once", got, ingress.wakes, all)
	}

	// The gate opens the host as without a rollout, so the updater sends by its own rules; the part skipped after a
	// failure stays held.
	holds := NewHolds(r.db, "v0.5.1", slog.New(slog.DiscardHandler))
	if v, err := holds.Held(context.Background(), "h", KindAgent, "h1"); err != nil || v.Held {
		t.Errorf("the host that came back is held: %+v, %v", v, err)
	}
	if _, err := r.db.Write.Exec(`UPDATE rollout_components SET reason = 'after_failure' WHERE env_id = 'h'`); err != nil {
		t.Fatal(err)
	}
	if v, err := holds.Held(context.Background(), "h", KindAgent, "h1"); err != nil || !v.HeldFor(false) {
		t.Errorf("a part skipped after a failure is not held: %+v, %v", v, err)
	}
}

// TestOnlyAClosedRunIsTold: a run that another update closed is that update's, and one at the server's own stage has not
// begun: neither releases anything.
func TestOnlyAClosedRunIsTold(t *testing.T) {
	for _, state := range []RunState{RunSuperseded, RunServer} {
		t.Run(string(state), func(t *testing.T) {
			r, ingress := endRig(t)
			r.plan(t, aRun(state), fleet(twoNodeSwarm, oneHostOf)...)
			r.step(t)
			if len(r.port.sweeps) != 0 || ingress.wakes != 0 {
				t.Errorf("sweeps %v, wakes %d", r.port.sweeps, ingress.wakes)
			}
		})
	}
}
