// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package rollout

import (
	"errors"
	"slices"
	"testing"

	"github.com/ianglennon/tierplan/proto/testsupport"
)

// swarmSite is an environment with proxies, keepalived and agents.
func swarmSite(id, name string) site {
	return site{id: id, name: name, proxies: []string{"n1", "n2"}, vips: []string{"n1"}, agents: []string{"a1", "a2"}}
}

// TestMachineOrder: the order of a whole fleet (D-11, D-12). Environments go by name without regard to case, equal names
// by ID, and in stage 2 the one that carries TierPlan's own route goes last; the proxies go before keepalived.
func TestMachineOrder(t *testing.T) {
	own := swarmSite("e4", "aaa")
	own.serves = true
	sites := []site{swarmSite("e5", "zeta"), swarmSite("e2", "Alpha"), own, swarmSite("e3", "Beta"), swarmSite("e1", "alpha")}
	want := []string{
		"e1/proxy", "e1/keepalived", "e2/proxy", "e2/keepalived", "e3/proxy", "e3/keepalived", "e5/proxy", "e5/keepalived",
		"e4/proxy", "e4/keepalived",
		"e4/agent e1/agent", "e2/agent e3/agent", "e5/agent",
	}
	for i := range 2 {
		s := &sim{run: aRun(RunRunning), rows: fleet(sites...), now: begin}
		if got := s.openings(t); !slices.Equal(got, want) {
			t.Fatalf("time %d: opened\n%q\nwant\n%q", i+1, got, want)
		}
		if s.run.State != RunDone {
			t.Errorf("the run is %s, want done", s.run.State)
		}
	}
}

// TestMachinePace: one environment of stage 2 at a time and two of stage 3, the standalone hosts of one environment one
// after another, a swarm's agents as one part (D-11, D-12).
func TestMachinePace(t *testing.T) {
	a := swarmSite("a", "a")
	a.agents = []string{"a1", "a2", "a3"}
	hosts := site{id: "b", name: "b", agents: []string{"h1", "h2"}}
	s := &sim{
		run: aRun(RunRunning), now: begin, perHost: map[string]bool{"b": true},
		rows: fleet(a, hosts, swarmSite("c", "c"), site{id: "d", name: "d", agents: []string{"x"}},
			site{id: "e", name: "e", agents: []string{"y"}}),
	}
	// Each part takes its own number of passes, so that they overlap in every way.
	takes := map[string]int{"a/agent": 5, "b/agent/h1": 3, "b/agent/h2": 2, "c/agent": 1, "d/agent": 4, "a/proxy": 3}
	looked := map[string]int{}
	s.saw = func(p part) []observation {
		looked[label(p.Key)]++
		if looked[label(p.Key)] < takes[label(p.Key)] {
			return all(p, StateVerifying, "")
		}
		return all(p, StateDone, "")
	}
	var opened []string
	most := 0
	for pass := 1; s.run.State.Open(); pass++ {
		if pass > 200 {
			t.Fatalf("the run is still open: %v", opened)
		}
		for _, p := range s.pass().opened {
			opened = append(opened, label(p.Key))
		}
		envs := map[Kind]map[string]bool{KindProxy: {}, KindAgent: {}}
		parts := map[string]map[string]bool{}
		for _, r := range s.rows {
			if !isUnderWay(r) {
				continue
			}
			stage := KindProxy
			if r.Kind == KindAgent {
				stage = KindAgent
			}
			envs[stage][r.EnvID] = true
			if parts[r.EnvID] == nil {
				parts[r.EnvID] = map[string]bool{}
			}
			part := string(r.Kind)
			if s.perHost[r.EnvID] {
				part += r.NodeID
			}
			parts[r.EnvID][part] = true
		}
		if n := len(envs[KindProxy]); n > 1 {
			t.Fatalf("pass %d: %d environments of stage 2 are under way", pass, n)
		}
		if n := len(envs[KindAgent]); n > 2 {
			t.Fatalf("pass %d: %d environments of stage 3 are under way", pass, n)
		}
		most = max(most, len(envs[KindAgent]))
		for env, under := range parts {
			if len(under) > 1 {
				t.Fatalf("pass %d: environment %s has %v under way at once", pass, env, under)
			}
		}
		if got := states(s.rows, "a", KindAgent); got[0] != got[1] || got[1] != got[2] {
			t.Fatalf("pass %d: the agents of one swarm are apart: %v", pass, got)
		}
	}
	if s.run.State != RunDone || most != 2 {
		t.Errorf("the run is %s and at most %d environments of stage 3 were under way, want done and 2", s.run.State, most)
	}
	if h1, h2 := slices.Index(opened, "b/agent/h1"), slices.Index(opened, "b/agent/h2"); h1 < 0 || h2 <= h1 {
		t.Errorf("the hosts of b were opened as %v", opened)
	}
}

// TestMachineStages: stage 3 begins once every part of stage 2 is done, skipped or manual, and keepalived of an
// environment only when its proxies are (D-11, FLEET-01).
func TestMachineStages(t *testing.T) {
	agentOpened := func(t *testing.T, s *sim) bool {
		t.Helper()
		return states(s.rows, "b", KindAgent)[0] != StateQueued
	}
	for _, kind := range []Kind{KindProxy, KindKeepalived} {
		for _, state := range []RowState{StateQueued, StateUpdating, StateVerifying, StateFailed, StateDone, StateSkipped, StateManual} {
			t.Run(string(kind)+" "+string(state), func(t *testing.T) {
				stage2 := site{id: "a", name: "a"}
				if kind == KindProxy {
					stage2.proxies = []string{"n1"}
				} else {
					stage2.vips = []string{"n1"}
				}
				s := &sim{run: aRun(RunRunning), now: begin, rows: fleet(stage2, site{id: "b", name: "b", agents: []string{"x"}})}
				for i := range s.rows {
					if s.rows[i].Kind == kind {
						s.rows[i].State = state
					}
				}
				// A part under way stays so, and a queued one is told to wait.
				s.saw = func(p part) []observation { return all(p, p.Rows[0].State, "") }
				s.answer = func(p part) readiness {
					if p.Key.Kind != KindAgent {
						return readiness{say: sayWait, note: NoteWaitingStandby}
					}
					return readiness{say: sayGo}
				}
				s.pass()
				s.pass()
				want := state == StateDone || state == StateSkipped || state == StateManual
				if got := agentOpened(t, s); got != want {
					t.Errorf("the agents were opened: %v, want %v", got, want)
				}
			})
		}
	}

	for _, state := range []RowState{StateQueued, StateUpdating, StateVerifying} {
		t.Run("keepalived waits for a proxy that is "+string(state), func(t *testing.T) {
			s := &sim{run: aRun(RunRunning), now: begin, rows: fleet(site{id: "a", name: "a", proxies: []string{"n1"}, vips: []string{"n1"}})}
			s.rows[1].State = state
			s.saw = func(p part) []observation { return all(p, p.Rows[0].State, "") }
			s.answer = func(p part) readiness {
				if p.Key.Kind == KindProxy {
					return readiness{say: sayWait}
				}
				return readiness{say: sayGo, proxiesAnswer: true}
			}
			s.pass()
			s.pass()
			if got := states(s.rows, "a", KindKeepalived); got[0] != StateQueued {
				t.Errorf("keepalived is %v", got)
			}
		})
	}

	// An environment whose proxies did not come along goes on with keepalived only when they answer on the version that it
	// needs, and else keepalived is left for the same reason.
	for name, c := range map[string]struct {
		proxies []RowState
		reason  Reason
		answer  bool
		want    RowState
		because Reason
	}{
		"skipped, they answer":      {[]RowState{StateSkipped, StateSkipped}, ReasonUnreachable, true, StateUpdating, ""},
		"skipped, they do not":      {[]RowState{StateSkipped, StateSkipped}, ReasonUnreachable, false, StateSkipped, ReasonUnreachable},
		"manual, they do not":       {[]RowState{StateManual, StateManual}, ReasonNotAllowed, false, StateManual, ReasonNotAllowed},
		"manual, they answer":       {[]RowState{StateManual, StateManual}, ReasonNotAllowed, true, StateUpdating, ""},
		"one done, one skipped":     {[]RowState{StateDone, StateSkipped}, ReasonOffline, false, StateUpdating, ""},
		"all done":                  {[]RowState{StateDone, StateDone}, "", false, StateUpdating, ""},
		"no rows of proxies at all": {nil, "", false, StateUpdating, ""},
	} {
		t.Run("proxies "+name, func(t *testing.T) {
			env := site{id: "a", name: "a", vips: []string{"n1"}}
			env.proxies = []string{"n1", "n2"}[:len(c.proxies)]
			s := &sim{run: aRun(RunRunning), now: begin, rows: fleet(env)}
			for i, state := range c.proxies {
				s.rows[1+i].State = state
				if state != StateDone {
					s.rows[1+i].Reason = c.reason
				}
			}
			s.answer = func(part) readiness { return readiness{say: sayGo, proxiesAnswer: c.answer} }
			s.pass()
			if got := s.rows[0]; got.State != c.want || got.Reason != c.because {
				t.Errorf("keepalived is %s (%q), want %s (%q)", got.State, got.Reason, c.want, c.because)
			}
		})
	}
}

// TestMachineNothingToDo: with nothing to update the run goes from running to done in one pass, and an environment without
// parts of a kind is no stop.
func TestMachineNothingToDo(t *testing.T) {
	left := fleet(site{id: "a", name: "a", proxies: []string{"n1"}, vips: []string{"n1"}, agents: []string{"x"}})
	for i := range left {
		left[i].State, left[i].Reason = StateSkipped, ReasonOffline
	}
	left[0].State, left[0].Reason = StateManual, ReasonTooOld
	for name, rows := range map[string][]Row{"no rows": nil, "all skipped or manual": left} {
		t.Run(name, func(t *testing.T) {
			r := newMachineRig(t)
			r.plan(t, aRun(RunRunning), rows...)
			r.step(t)
			if got := r.run(t); got.State != RunDone || got.EndedAt.IsZero() {
				t.Errorf("the run is %s, ended %v", got.State, got.EndedAt)
			}
			for kind, d := range r.drivers {
				if len(d.asked)+len(d.opened)+len(d.backs) != 0 {
					t.Errorf("the driver of %s was asked", kind)
				}
			}
		})
	}

	t.Run("an environment with agents only", func(t *testing.T) {
		s := &sim{run: aRun(RunRunning), now: begin, rows: fleet(site{id: "a", name: "a", agents: []string{"x"}})}
		if got := s.openings(t); !slices.Equal(got, []string{"a/agent"}) {
			t.Errorf("opened %v", got)
		}
	})
}

// TestStepCommitsBeforeItActs: a pass writes what it decided before it asks anything of a driver, so an act that fails or
// a process that ends there leaves the record.
func TestStepCommitsBeforeItActs(t *testing.T) {
	r := newMachineRig(t)
	r.plan(t, aRun(RunRunning), fleet(site{id: "a", name: "a", proxies: []string{"n1", "n2"}})...)
	lost := errors.New("the wake is lost")
	var at []RowState
	r.drivers[KindProxy].open = func(p part) error {
		for _, row := range r.rows(t) {
			at = append(at, row.State)
		}
		return lost
	}
	if err := r.c.Step(testsupport.Context(t)); !errors.Is(err, lost) {
		t.Fatalf("Step = %v, want the driver's error", err)
	}
	want := []RowState{StateUpdating, StateUpdating}
	if got := states(r.rows(t), "a", KindProxy); !slices.Equal(got, want) || !slices.Equal(at, want) {
		t.Errorf("the rows were %v when the driver was asked and are %v after, want %v", at, got, want)
	}
}
