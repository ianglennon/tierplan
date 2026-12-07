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
