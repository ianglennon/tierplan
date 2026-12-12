// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"testing"
	"time"

	"github.com/ianglennon/tierplan/proto/wire"
)

var planT0 = time.Date(2026, 12, 7, 4, 0, 0, 0, time.UTC)

// planInput is an input for a periodic item of one key, with every agent in facts idle,
// V 2 and a DB equal to the mirror's, and caps nothing reaches.
func planInput(item *Item, holders []Holder, facts map[string]AgentFacts) PlanInput {
	return PlanInput{
		Item: item, Holders: holders,
		Facts:  func(id string) (AgentFacts, bool) { f, ok := facts[id]; return f, ok },
		Load:   Load{PerAgent: map[string]int{}, PerEnv: map[string]int{}, RematchPerAgent: map[string]int{}},
		Caps:   Caps{Env: 8, Global: 8, RematchGlobal: 8},
		Mirror: func(int) (time.Time, bool) { return planT0, true },
		ScanOn: func(string) bool { return true },
	}
}

func planItem(prio Priority, mode Mode) *Item {
	k := storeKey(1)
	return &Item{
		ID: ItemID{Content: Target{Key: &k}.Content(), Scope: ScopeShared}, Target: Target{Key: &k}, Scope: ScopeShared,
		Priority: prio, Mode: mode, Exclude: map[string]bool{},
	}
}

func goodFacts() AgentFacts {
	return AgentFacts{
		Facts:     &wire.ScanFacts{V: wire.ScanProtoVersion, State: wire.ScanStateIdle, DB: wire.ScanDBPresent, Limits: wire.ScanLimits{Concurrency: 2}},
		DBBuiltAt: planT0, DBSchema: 2,
	}
}

func holderOf(env, agent, role string) Holder {
	return Holder{
		EnvID: env, AgentID: agent, NodeID: agent, Role: role, Connected: true,
		InspectID: "sha256:i1", Platform: "linux/amd64",
	}
}

func TestPlanAssigns(t *testing.T) {
	item := planItem(PriorityPeriodic, ModeScan)
	in := planInput(item, []Holder{holderOf("e1", "A", "worker")}, map[string]AgentFacts{"A": goodFacts()})
	d := Plan(in)
	if d.Assign == nil || d.Drop != "" || d.Wait {
		t.Fatalf("Plan = %+v, want an assignment", d)
	}
	a := d.Assign
	if a.AgentID != "A" || a.NodeID != "A" || a.EnvID != "e1" || a.Image != "sha256:i1" || a.Platform != "linux/amd64" {
		t.Errorf("assignment = %+v", a)
	}
	if a.AgentCap != 2 {
		t.Errorf("AgentCap = %d, want the agent's reported concurrency 2", a.AgentCap)
	}
	if a.Expected == nil || *a.Expected != *item.Target.Key {
		t.Errorf("Expected = %v, want the item's key", a.Expected)
	}
}

// factsWith is goodFacts changed by fn.
func factsWith(fn func(*AgentFacts)) AgentFacts {
	f := goodFacts()
	fn(&f)
	return f
}

func agentOf(t *testing.T, d Decision) string {
	t.Helper()
	if d.Assign == nil {
		t.Fatalf("Plan = %+v, want an assignment", d)
	}
	return d.Assign.AgentID
}

func TestPlanRank(t *testing.T) {
	older := factsWith(func(f *AgentFacts) { f.DBBuiltAt = planT0.Add(-time.Hour) })

	t.Run("a DB equal to the mirror's comes before an older one", func(t *testing.T) {
		in := planInput(planItem(PriorityPeriodic, ModeScan),
			[]Holder{holderOf("e1", "old", "worker"), holderOf("e1", "cur", "manager")},
			map[string]AgentFacts{"old": older, "cur": goodFacts()})
		if got := agentOf(t, Plan(in)); got != "cur" {
			t.Errorf("chose %q, want cur: the current DB wins over the worker role", got)
		}
	})

	for _, c := range []struct {
		name string
		prio Priority
		mode Mode
		want string
	}{
		{"periodic: a worker before a manager", PriorityPeriodic, ModeScan, "w"},
		{"rematch: a worker before a manager", PriorityRematch, ModeRematch, "w"},
		{"on demand: the role does not count, the lower in-flight count decides", PriorityOnDemand, ModeScan, "m"},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := planInput(planItem(c.prio, c.mode),
				[]Holder{holderOf("e1", "m", "manager"), holderOf("e1", "w", "worker")},
				map[string]AgentFacts{"m": goodFacts(), "w": goodFacts()})
			in.Load.PerAgent["w"] = 1
			if c.mode == ModeRematch {
				in.Load.PerAgent["w"] = 0
			}
			if got := agentOf(t, Plan(in)); got != c.want {
				t.Errorf("chose %q, want %q", got, c.want)
			}
		})
	}

	t.Run("the lower in-flight count wins between equals", func(t *testing.T) {
		in := planInput(planItem(PriorityPeriodic, ModeScan),
			[]Holder{holderOf("e1", "a", "worker"), holderOf("e1", "b", "worker")},
			map[string]AgentFacts{"a": goodFacts(), "b": goodFacts()})
		in.Load.PerAgent["a"] = 1
		if got := agentOf(t, Plan(in)); got != "b" {
			t.Errorf("chose %q, want b", got)
		}
		in.Load.PerAgent["a"], in.Load.PerAgent["b"] = 0, 1
		if got := agentOf(t, Plan(in)); got != "a" {
			t.Errorf("chose %q, want a", got)
		}
	})

	t.Run("candidates equal on every key are ordered by the stable hash, the same on every call", func(t *testing.T) {
		facts := map[string]AgentFacts{"x": goodFacts(), "y": goodFacts()}
		first := agentOf(t, Plan(planInput(planItem(PriorityPeriodic, ModeScan),
			[]Holder{holderOf("e1", "x", "worker"), holderOf("e1", "y", "worker")}, facts)))
		for i := range 20 {
			holders := []Holder{holderOf("e1", "x", "worker"), holderOf("e1", "y", "worker")}
			if i%2 == 1 {
				holders[0], holders[1] = holders[1], holders[0]
			}
			if got := agentOf(t, Plan(planInput(planItem(PriorityPeriodic, ModeScan), holders, facts))); got != first {
				t.Fatalf("call %d chose %q, the first chose %q: the order of the holders must not matter", i, got, first)
			}
		}
		// The hash looks at the content too: some content must pick the other agent.
		other := false
		for n := range 64 {
			k := storeKey(n + 10)
			item := &Item{Target: Target{Key: &k}, Priority: PriorityPeriodic, Mode: ModeScan, Exclude: map[string]bool{}}
			if agentOf(t, Plan(planInput(item, []Holder{holderOf("e1", "x", "worker"), holderOf("e1", "y", "worker")}, facts))) != first {
				other = true
				break
			}
		}
		if !other {
			t.Error("64 different contents all chose the same agent: the hash does not spread")
		}
	})
}

func TestPlannerLocalSocket(t *testing.T) {
	local := holderOf("e1", "", "manager")
	local.Local, local.NodeID = true, "e1"
	in := planInput(planItem(PriorityOnDemand, ModeScan), []Holder{local}, map[string]AgentFacts{})
	d := Plan(in)
	if d.Assign != nil || d.Drop != ReasonLocalSocketOnly {
		t.Errorf("Plan = %+v, want a drop with %s and no assignment", d, ReasonLocalSocketOnly)
	}

	// A local holder whose agent has facts is still never chosen.
	folded := holderOf("e1", "A", "manager")
	folded.Local = true
	in = planInput(planItem(PriorityOnDemand, ModeScan), []Holder{folded}, map[string]AgentFacts{"A": goodFacts()})
	if d := Plan(in); d.Assign != nil || d.Drop != ReasonLocalSocketOnly {
		t.Errorf("Plan = %+v, want %s for a holder that is only local", d, ReasonLocalSocketOnly)
	}

	// With a reachable holder next to it, the reachable one is chosen.
	in = planInput(planItem(PriorityOnDemand, ModeScan), []Holder{folded, holderOf("e1", "B", "worker")}, map[string]AgentFacts{"B": goodFacts()})
	if got := agentOf(t, Plan(in)); got != "B" {
		t.Errorf("chose %q, want B", got)
	}
}

func TestPlanReasons(t *testing.T) {
	disabled := factsWith(func(f *AgentFacts) { f.Facts.State = wire.ScanStateDisabledByHost })
	off := factsWith(func(f *AgentFacts) { f.Facts.State = wire.ScanStateOff })
	unavailable := factsWith(func(f *AgentFacts) { f.Facts.State = wire.ScanStateUnavailable })
	gone := holderOf("e1", "gone", "worker")
	gone.Connected = false
	revoked := holderOf("e1", "rev", "worker")
	revoked.Revoked = true

	for _, c := range []struct {
		name    string
		holders []Holder
		facts   map[string]AgentFacts
		exclude string
		want    string
	}{
		{"no holders at all", nil, nil, "", ReasonNoCapableHolder},
		{"a holder whose agent sent no facts", []Holder{holderOf("e1", "old", "worker")}, map[string]AgentFacts{}, "", ReasonAgentNeedsUpdate},
		{"a facts record with no scan facts in it", []Holder{holderOf("e1", "old", "worker")}, map[string]AgentFacts{"old": {}}, "", ReasonAgentNeedsUpdate},
		{"every agent disabled by its host", []Holder{holderOf("e1", "a", "worker"), holderOf("e1", "b", "worker")}, map[string]AgentFacts{"a": disabled, "b": disabled}, "", ReasonDisabledByHost},
		{"one disabled and one off", []Holder{holderOf("e1", "a", "worker"), holderOf("e1", "b", "worker")}, map[string]AgentFacts{"a": disabled, "b": off}, "", ReasonNoCapableHolder},
		{"an unavailable agent", []Holder{holderOf("e1", "a", "worker")}, map[string]AgentFacts{"a": unavailable}, "", ReasonNoCapableHolder},
		{"a disconnected and a revoked holder", []Holder{gone, revoked}, map[string]AgentFacts{"gone": goodFacts(), "rev": goodFacts()}, "", ReasonNoCapableHolder},
		{"a holder with no agent", []Holder{holderOf("e1", "", "worker")}, map[string]AgentFacts{}, "", ReasonNoCapableHolder},
		{"the only holder is excluded", []Holder{holderOf("e1", "a", "worker")}, map[string]AgentFacts{"a": goodFacts()}, "a", ReasonNoCapableHolder},
	} {
		t.Run(c.name, func(t *testing.T) {
			item := planItem(PriorityPeriodic, ModeScan)
			if c.exclude != "" {
				item.Exclude[c.exclude] = true
			}
			d := Plan(planInput(item, c.holders, c.facts))
			if d.Assign != nil || d.Wait || d.Drop != c.want {
				t.Errorf("Plan = %+v, want exactly the drop %s", d, c.want)
			}
		})
	}

	t.Run("an excluded agent is never chosen while another can take the item", func(t *testing.T) {
		item := planItem(PriorityPeriodic, ModeScan)
		item.Exclude["a"] = true
		in := planInput(item, []Holder{holderOf("e1", "a", "worker"), holderOf("e1", "b", "manager")},
			map[string]AgentFacts{"a": goodFacts(), "b": goodFacts()})
		if got := agentOf(t, Plan(in)); got != "b" {
			t.Errorf("chose %q, want b", got)
		}
	})

	t.Run("a running agent is a candidate", func(t *testing.T) {
		running := factsWith(func(f *AgentFacts) { f.Facts.State = wire.ScanStateRunning })
		in := planInput(planItem(PriorityPeriodic, ModeScan), []Holder{holderOf("e1", "a", "worker")}, map[string]AgentFacts{"a": running})
		if got := agentOf(t, Plan(in)); got != "a" {
			t.Errorf("chose %q, want a", got)
		}
	})
}

func TestPlanCaps(t *testing.T) {
	holders := []Holder{holderOf("e1", "a", "worker")}
	facts := map[string]AgentFacts{"a": goodFacts()} // concurrency 2

	t.Run("an agent at its reported concurrency", func(t *testing.T) {
		in := planInput(planItem(PriorityPeriodic, ModeScan), holders, facts)
		in.Load.PerAgent["a"] = 1
		if d := Plan(in); d.Assign == nil {
			t.Fatalf("one in flight of two: Plan = %+v, want an assignment", d)
		}
		in.Load.PerAgent["a"] = 2
		if d := Plan(in); !d.Wait || d.Assign != nil || d.Drop != "" {
			t.Errorf("two in flight of two: Plan = %+v, want Wait", d)
		}
	})

	t.Run("a concurrency of zero reads as one", func(t *testing.T) {
		zero := map[string]AgentFacts{"a": factsWith(func(f *AgentFacts) { f.Facts.Limits.Concurrency = 0 })}
		in := planInput(planItem(PriorityPeriodic, ModeScan), holders, zero)
		if d := Plan(in); d.Assign == nil {
			t.Fatalf("nothing in flight: Plan = %+v, want an assignment", d)
		}
		in.Load.PerAgent["a"] = 1
		if d := Plan(in); !d.Wait {
			t.Errorf("Plan = %+v, want Wait", d)
		}
	})

	t.Run("an environment at its cap", func(t *testing.T) {
		in := planInput(planItem(PriorityPeriodic, ModeScan), holders, facts)
		in.Caps = Caps{Env: 2, Global: 8, RematchGlobal: 8}
		in.Load.PerEnv["e1"] = 2
		if d := Plan(in); !d.Wait {
			t.Errorf("Plan = %+v, want Wait", d)
		}
		in.Load.PerEnv["e1"] = 1
		if d := Plan(in); d.Assign == nil {
			t.Errorf("Plan = %+v, want an assignment under the cap", d)
		}
	})

	t.Run("the global cap", func(t *testing.T) {
		in := planInput(planItem(PriorityPeriodic, ModeScan), holders, facts)
		in.Caps = Caps{Env: 8, Global: 3, RematchGlobal: 8}
		in.Load.Global = 3
		if d := Plan(in); !d.Wait {
			t.Errorf("Plan = %+v, want Wait", d)
		}
	})

	t.Run("a full agent is skipped for one that has room", func(t *testing.T) {
		in := planInput(planItem(PriorityPeriodic, ModeScan),
			[]Holder{holderOf("e1", "a", "worker"), holderOf("e1", "b", "manager")},
			map[string]AgentFacts{"a": goodFacts(), "b": goodFacts()})
		in.Load.PerAgent["a"] = 2
		if got := agentOf(t, Plan(in)); got != "b" {
			t.Errorf("chose %q, want b", got)
		}
	})

	t.Run("one rematch per agent, and the rematch cap", func(t *testing.T) {
		in := planInput(planItem(PriorityRematch, ModeRematch), holders, facts)
		in.Load.RematchPerAgent["a"] = 1
		in.Load.PerAgent["a"] = 1
		if d := Plan(in); !d.Wait || d.Assign != nil {
			t.Errorf("an agent already rematching: Plan = %+v, want Wait", d)
		}
		in.Load.RematchPerAgent["a"] = 0
		in.Caps = Caps{Env: 8, Global: 8, RematchGlobal: 2}
		in.Load.Rematch = 2
		if d := Plan(in); !d.Wait {
			t.Errorf("rematch cap reached: Plan = %+v, want Wait", d)
		}
		in.Load.Rematch = 1
		if d := Plan(in); d.Assign == nil {
			t.Errorf("Plan = %+v, want an assignment", d)
		}
	})

	t.Run("a scan is not held back by a rematch on the same agent", func(t *testing.T) {
		in := planInput(planItem(PriorityPeriodic, ModeScan), holders, facts)
		in.Load.RematchPerAgent["a"] = 1
		in.Load.PerAgent["a"] = 1
		if d := Plan(in); d.Assign == nil {
			t.Errorf("Plan = %+v, want an assignment", d)
		}
	})
}

func TestPlanRematchGate(t *testing.T) {
	v1 := factsWith(func(f *AgentFacts) { f.Facts.V = 1 })
	stale := factsWith(func(f *AgentFacts) { f.DBBuiltAt = planT0.Add(-time.Hour) })
	newer := factsWith(func(f *AgentFacts) { f.DBBuiltAt = planT0.Add(time.Hour) })
	rematch := func() *Item { return planItem(PriorityRematch, ModeRematch) }

	t.Run("holders that only speak V1", func(t *testing.T) {
		in := planInput(rematch(), []Holder{holderOf("e1", "a", "worker"), holderOf("e1", "b", "worker")},
			map[string]AgentFacts{"a": v1, "b": v1})
		if d := Plan(in); d.Drop != ReasonRematchUnsupported || d.Assign != nil {
			t.Errorf("Plan = %+v, want %s", d, ReasonRematchUnsupported)
		}
	})

	t.Run("a V1 holder is passed over for a V2 one", func(t *testing.T) {
		in := planInput(rematch(), []Holder{holderOf("e1", "a", "worker"), holderOf("e1", "b", "manager")},
			map[string]AgentFacts{"a": v1, "b": goodFacts()})
		if got := agentOf(t, Plan(in)); got != "b" {
			t.Errorf("chose %q, want b: a rematch is never planned on a V1 agent", got)
		}
	})

	t.Run("V2 holders with an older DB and scanning on", func(t *testing.T) {
		in := planInput(rematch(), []Holder{holderOf("e1", "b", "worker"), holderOf("e1", "a", "worker"), holderOf("e1", "c", "worker")},
			map[string]AgentFacts{"a": stale, "b": stale, "c": v1})
		d := Plan(in)
		if !d.Wait || d.Assign != nil || d.Drop != "" {
			t.Fatalf("Plan = %+v, want Wait", d)
		}
		if len(d.OfferDB) != 2 || d.OfferDB[0] != "a" || d.OfferDB[1] != "b" {
			t.Errorf("OfferDB = %v, want [a b]: the V2 holders, and not the V1 one", d.OfferDB)
		}
	})

	t.Run("V2 holders with an older DB and scanning off", func(t *testing.T) {
		in := planInput(rematch(), []Holder{holderOf("e1", "a", "worker")}, map[string]AgentFacts{"a": stale})
		in.ScanOn = func(string) bool { return false }
		if d := Plan(in); d.Drop != ReasonStaleDB || d.Wait || len(d.OfferDB) != 0 {
			t.Errorf("Plan = %+v, want %s", d, ReasonStaleDB)
		}
	})

	t.Run("an offer names only holders in an environment with scanning on", func(t *testing.T) {
		in := planInput(rematch(), []Holder{holderOf("e1", "a", "worker"), holderOf("e2", "b", "worker")},
			map[string]AgentFacts{"a": stale, "b": stale})
		in.ScanOn = func(env string) bool { return env == "e2" }
		d := Plan(in)
		if !d.Wait || len(d.OfferDB) != 1 || d.OfferDB[0] != "b" {
			t.Errorf("Plan = %+v, want Wait with OfferDB [b]", d)
		}
	})

	t.Run("a DB at least the mirror's is assigned, and a current one beats a stale one", func(t *testing.T) {
		in := planInput(rematch(), []Holder{holderOf("e1", "a", "worker"), holderOf("e1", "b", "worker")},
			map[string]AgentFacts{"a": stale, "b": goodFacts()})
		if got := agentOf(t, Plan(in)); got != "b" {
			t.Errorf("chose %q, want b", got)
		}
		in = planInput(rematch(), []Holder{holderOf("e1", "a", "worker")}, map[string]AgentFacts{"a": newer})
		if got := agentOf(t, Plan(in)); got != "a" {
			t.Errorf("a DB newer than the mirror's: chose %q, want a", got)
		}
	})

	t.Run("a scan does not need a current DB", func(t *testing.T) {
		in := planInput(planItem(PriorityPeriodic, ModeScan), []Holder{holderOf("e1", "a", "worker")}, map[string]AgentFacts{"a": stale})
		if got := agentOf(t, Plan(in)); got != "a" {
			t.Errorf("chose %q, want a", got)
		}
	})

	t.Run("no mirror of the agent's schema", func(t *testing.T) {
		in := planInput(rematch(), []Holder{holderOf("e1", "a", "worker")}, map[string]AgentFacts{"a": stale})
		in.Mirror = func(int) (time.Time, bool) { return time.Time{}, false }
		if got := agentOf(t, Plan(in)); got != "a" {
			t.Errorf("chose %q, want a: there is no newer DB to wait for", got)
		}
	})
}

// TestPlanScanWaitsForFirstDB: a full scan that no candidate holds any DB for, as on the first pass after scanning
// is turned on, waits for the mirror's DB to be pushed instead of being placed to fail db_missing.
func TestPlanScanWaitsForFirstDB(t *testing.T) {
	none := factsWith(func(f *AgentFacts) { f.DBBuiltAt = time.Time{}; f.Facts.DB = wire.ScanDBAbsent })
	scan := func() *Item { return planItem(PriorityPeriodic, ModeScan) }

	t.Run("no candidate holds a DB and the mirror has one", func(t *testing.T) {
		in := planInput(scan(), []Holder{holderOf("e1", "b", "worker"), holderOf("e1", "a", "worker")},
			map[string]AgentFacts{"a": none, "b": none})
		d := Plan(in)
		if !d.Wait || d.Assign != nil || d.Drop != "" || len(d.OfferDB) != 2 || d.OfferDB[0] != "a" || d.OfferDB[1] != "b" {
			t.Errorf("Plan = %+v, want Wait with OfferDB [a b]", d)
		}
	})

	t.Run("one candidate holds a DB", func(t *testing.T) {
		in := planInput(scan(), []Holder{holderOf("e1", "a", "worker"), holderOf("e1", "b", "worker")},
			map[string]AgentFacts{"a": none, "b": goodFacts()})
		if got := agentOf(t, Plan(in)); got != "b" {
			t.Errorf("chose %q, want b", got)
		}
	})

	// Found by the v0.3.0 scan check: on a fresh install the first pass ran while the mirror was still fetching its
	// first DB, so every in-use image failed db_missing until the next periodic pass.
	empty := func(int) (time.Time, bool) { return time.Time{}, false }
	pending := func(v bool) func(int) bool { return func(int) bool { return v } }

	t.Run("the mirror is still fetching its first DB", func(t *testing.T) {
		in := planInput(scan(), []Holder{holderOf("e1", "a", "worker")}, map[string]AgentFacts{"a": none})
		in.Mirror, in.MirrorPending = empty, pending(true)
		d := Plan(in)
		if !d.Wait || !d.AwaitMirror || d.Assign != nil || d.Drop != "" || len(d.OfferDB) != 0 {
			t.Errorf("Plan = %+v, want Wait with AwaitMirror and no offer: the mirror's first DB is on its way", d)
		}
	})

	t.Run("the mirror holds no DB and none is coming", func(t *testing.T) {
		in := planInput(scan(), []Holder{holderOf("e1", "a", "worker")}, map[string]AgentFacts{"a": none})
		in.Mirror, in.MirrorPending = empty, func(int) bool { return false }
		if got := agentOf(t, Plan(in)); got != "a" {
			t.Errorf("chose %q, want a: the mirror's fetch failed, so the scan is placed", got)
		}
	})

	t.Run("a gate scan does not wait for the fetch", func(t *testing.T) {
		in := planInput(planItem(PriorityGate, ModeScan), []Holder{holderOf("e1", "a", "worker")}, map[string]AgentFacts{"a": none})
		in.Mirror, in.MirrorPending = empty, pending(true)
		if got := agentOf(t, Plan(in)); got != "a" {
			t.Errorf("chose %q, want a: the deploy's own budget would run out behind the fetch", got)
		}
	})

	t.Run("NoDBWait ends the wait for the fetch", func(t *testing.T) {
		in := planInput(scan(), []Holder{holderOf("e1", "a", "worker")}, map[string]AgentFacts{"a": none})
		in.Mirror, in.MirrorPending, in.NoDBWait = empty, pending(true), true
		if got := agentOf(t, Plan(in)); got != "a" {
			t.Errorf("chose %q, want a", got)
		}
	})

	t.Run("no mirror at all", func(t *testing.T) {
		in := planInput(scan(), []Holder{holderOf("e1", "a", "worker")}, map[string]AgentFacts{"a": none})
		in.Mirror, in.MirrorPending = nil, pending(true)
		if got := agentOf(t, Plan(in)); got != "a" {
			t.Errorf("chose %q, want a: no DB is coming, so the scan is placed", got)
		}
	})

	t.Run("scanning is off", func(t *testing.T) {
		in := planInput(scan(), []Holder{holderOf("e1", "a", "worker")}, map[string]AgentFacts{"a": none})
		in.ScanOn = func(string) bool { return false }
		if got := agentOf(t, Plan(in)); got != "a" {
			t.Errorf("chose %q, want a: nothing will push a DB", got)
		}
	})

	t.Run("the agent cannot receive a DB", func(t *testing.T) {
		cannot := none
		cannot.DBSchema = 0
		in := planInput(scan(), []Holder{holderOf("e1", "a", "worker")}, map[string]AgentFacts{"a": cannot})
		if got := agentOf(t, Plan(in)); got != "a" {
			t.Errorf("chose %q, want a", got)
		}
	})

	t.Run("NoDBWait places it", func(t *testing.T) {
		in := planInput(scan(), []Holder{holderOf("e1", "a", "worker")}, map[string]AgentFacts{"a": none})
		in.NoDBWait = true
		if got := agentOf(t, Plan(in)); got != "a" {
			t.Errorf("chose %q, want a", got)
		}
	})
}
