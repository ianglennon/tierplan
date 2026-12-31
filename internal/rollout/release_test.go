// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"context"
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

// TestOnlyAnEndedRunIsTold: a run that finished keeps what was skipped held (D-16), and one that another update closed is
// that update's: neither releases anything.
func TestOnlyAnEndedRunIsTold(t *testing.T) {
	for _, state := range []RunState{RunDone, RunSuperseded, RunServer} {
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
