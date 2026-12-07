// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
)

func testKey(t *testing.T, platform string) Key {
	t.Helper()
	k, err := NewKey("sha256:"+hex64, platform)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// TestQueueTracer sends one request through Add, Next and Done.
func TestQueueTracer(t *testing.T) {
	t.Parallel()
	q := NewQueue(DefaultCaps())
	k := testKey(t, "linux/amd64")
	id, err := q.Add(Request{Target: Target{Key: &k}, Scope: ScopeShared, EnvID: "env1", Priority: PriorityPeriodic, Mode: ModeScan, Waiter: Waiter{ID: 7}})
	if err != nil {
		t.Fatal(err)
	}
	want := Assignment{AgentID: "A", EnvID: "env1", Image: "app:1", Platform: "linux/amd64"}
	st, ok := q.Next(func(it *Item, _ Load) Decision {
		if it.ID != id {
			t.Errorf("item ID = %+v, want %+v", it.ID, id)
		}
		return Decision{Assign: &want}
	})
	if !ok || st.Assignment != want || len(st.Waiters) != 1 || st.Waiters[0].ID != 7 {
		t.Fatalf("Next = %+v, %v", st, ok)
	}
	// Running now: a second Next finds nothing to place.
	if _, ok := q.Next(func(*Item, Load) Decision { t.Error("try called for a running item"); return Decision{} }); ok {
		t.Error("Next placed an item twice")
	}
	ws, ok := q.Done(id)
	if !ok || len(ws) != 1 || ws[0].ID != 7 {
		t.Fatalf("Done = %+v, %v", ws, ok)
	}
	if _, ok := q.Done(id); ok {
		t.Error("Done succeeded twice")
	}
}

func TestQueueAddRefusesABadRequest(t *testing.T) {
	t.Parallel()
	k := keyN(t, 1)
	for name, req := range map[string]Request{
		"no priority":      {Target: Target{Key: &k}, Scope: ScopeShared, Mode: ModeScan},
		"priority too big": {Target: Target{Key: &k}, Scope: ScopeShared, Mode: ModeScan, Priority: PriorityGate + 1},
		"no scope":         {Target: Target{Key: &k}, Mode: ModeScan, Priority: PriorityPeriodic},
		"unknown mode":     {Target: Target{Key: &k}, Scope: ScopeShared, Mode: "other", Priority: PriorityPeriodic},
	} {
		q := NewQueue(DefaultCaps())
		if _, err := q.Add(req); err == nil || q.Len() != 0 {
			t.Errorf("%s: Add accepted the request (error %v, Len %d)", name, err, q.Len())
		}
	}
	// An empty mode reads as a full scan.
	q := NewQueue(DefaultCaps())
	if _, err := q.Add(Request{Target: Target{Key: &k}, Scope: ScopeShared, Priority: PriorityPeriodic}); err != nil {
		t.Errorf("a request with no mode was refused: %v", err)
	}
}

// TestQueueAddRefusesAKeylessRematch: a re-match of content with no known key could only run as a full scan under a
// re-match job, which Ingest would refuse (review IN-02).
func TestQueueAddRefusesAKeylessRematch(t *testing.T) {
	t.Parallel()
	q := NewQueue(DefaultCaps())
	_, err := q.Add(Request{Target: Target{Hint: "hint-1"}, Scope: ScopeShared, Priority: PriorityRematch, Mode: ModeRematch})
	if !errors.Is(err, ErrBadRequest) || q.Len() != 0 {
		t.Errorf("Add = %v, Len %d; want ErrBadRequest and nothing queued", err, q.Len())
	}
	k := keyN(t, 1)
	if _, err := q.Add(Request{Target: Target{Key: &k}, Scope: ScopeShared, Priority: PriorityRematch, Mode: ModeRematch}); err != nil {
		t.Errorf("a re-match with a key was refused: %v", err)
	}
}

func TestQueueAddRefusesNoTarget(t *testing.T) {
	t.Parallel()
	if _, err := NewQueue(DefaultCaps()).Add(Request{Scope: ScopeShared}); err == nil {
		t.Error("Add accepted a request with no target")
	}
	if _, err := NewQueue(DefaultCaps()).Add(Request{Target: Target{Key: &Key{Digest: "sha256:x", Platform: "linux/amd64"}}}); err == nil {
		t.Error("Add accepted a malformed key")
	}
}

// keyN is the nth distinct key.
func keyN(t *testing.T, n int) Key {
	t.Helper()
	k, err := NewKey(fmt.Sprintf("sha256:%064x", n), "linux/amd64")
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// bigCaps leave only the rule under test to bind.
func bigCaps() Caps { return Caps{Env: MaxCap, Global: MaxCap, RematchGlobal: MaxCap} }

type addOpt struct {
	prio   Priority
	mode   Mode
	env    string
	scope  Scope
	waiter uint64
}

func add(t *testing.T, q *Queue, n int, o addOpt) ItemID {
	t.Helper()
	k := keyN(t, n)
	if o.prio == 0 {
		o.prio = PriorityPeriodic
	}
	if o.mode == "" {
		o.mode = ModeScan
	}
	if o.scope == "" {
		o.scope = ScopeShared
	}
	id, err := q.Add(Request{Target: Target{Key: &k}, Scope: o.scope, EnvID: o.env, Priority: o.prio, Mode: o.mode, Waiter: Waiter{ID: o.waiter, EnvID: o.env}})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// plan maps an item to the assignment the fake planner gives it. An item it does not know waits.
func plan(m map[ItemID]Assignment) func(*Item, Load) Decision {
	return func(it *Item, _ Load) Decision {
		if a, ok := m[it.ID]; ok {
			return Decision{Assign: &a}
		}
		return Decision{Wait: true}
	}
}

// drain calls Next until it places nothing more and returns the items in the order they started.
func drain(q *Queue, try func(*Item, Load) Decision) []ItemID {
	var order []ItemID
	for {
		st, ok := q.Next(try)
		if !ok {
			return order
		}
		order = append(order, st.ID)
	}
}

func TestQueueSingleFlight(t *testing.T) {
	t.Parallel()
	q := NewQueue(DefaultCaps())
	var seen []Priority
	id1 := add(t, q, 1, addOpt{env: "e1", waiter: 1, prio: PriorityPeriodic})
	id2 := add(t, q, 1, addOpt{env: "e2", waiter: 2, prio: PriorityOnDemand})
	if id1 != id2 {
		t.Fatalf("the same content and scope gave two items: %+v %+v", id1, id2)
	}
	if q.Len() != 1 {
		t.Fatalf("Len = %d, want 1", q.Len())
	}
	// A lower priority later does not lower the item.
	add(t, q, 1, addOpt{env: "e3", waiter: 3, prio: PriorityRematch})
	st, ok := q.Next(func(it *Item, _ Load) Decision {
		seen = append(seen, it.Priority)
		return Decision{Assign: &Assignment{AgentID: "A", EnvID: "e1"}}
	})
	if !ok || len(st.Waiters) != 3 {
		t.Fatalf("Next = %+v, %v; want one item with 3 waiters", st, ok)
	}
	if !slices.Equal(seen, []Priority{PriorityOnDemand}) {
		t.Errorf("the planner saw priorities %v, want [on_demand]", seen)
	}
	// Another scope is another item.
	add(t, q, 1, addOpt{env: "e1", waiter: 4, scope: Scope("env-1")})
	if q.Len() != 2 {
		t.Errorf("Len = %d after a second scope, want 2", q.Len())
	}
	// A waiter that joins a running item is handed back by Done.
	add(t, q, 1, addOpt{env: "e4", waiter: 5})
	ws, ok := q.Done(id1)
	if !ok || len(ws) != 4 {
		t.Errorf("Done = %d waiters, %v; want 4", len(ws), ok)
	}
}

// TestQueueFullScanJoiningARunningRematch: a re-match on an agent cannot become a full scan, so a request for one
// that joins it is kept apart and handed back by Finish for the service to queue again (D-11, D-03a; review CR-01,
// AP-01). Without that the revoker's forced scan would receive the re-match's outcome and no scan would happen.
func TestQueueFullScanJoiningARunningRematch(t *testing.T) {
	t.Parallel()
	startRematch := func(t *testing.T) (*Queue, ItemID) {
		q := NewQueue(bigCaps())
		id := add(t, q, 1, addOpt{mode: ModeRematch, prio: PriorityRematch, env: "e1", waiter: 1})
		if _, ok := q.Next(func(*Item, Load) Decision { return Decision{Assign: &Assignment{AgentID: "A", EnvID: "e1"}} }); !ok {
			t.Fatal("the re-match was not placed")
		}
		return q, id
	}
	k := keyN(t, 1)
	force := Request{Target: Target{Key: &k}, Scope: ScopeShared, EnvID: "e2", Priority: PriorityOnDemand, Mode: ModeScan, Force: true, Waiter: Waiter{ID: 2, EnvID: "e2"}}

	t.Run("Finish hands the full scan back", func(t *testing.T) {
		q, id := startRematch(t)
		if _, err := q.Add(force); err != nil {
			t.Fatal(err)
		}
		// A re-match request joining it is only a waiter.
		add(t, q, 1, addOpt{mode: ModeRematch, prio: PriorityRematch, env: "e3", waiter: 3})
		ws, ups, ok := q.Finish(id)
		if !ok || len(ws) != 2 || ws[0].ID != 1 || ws[1].ID != 3 {
			t.Fatalf("Finish waiters = %+v, %v; want the two that wait on the re-match", ws, ok)
		}
		if len(ups) != 1 || ups[0].Waiter.ID != 2 || ups[0].Mode != ModeScan || !ups[0].Force || ups[0].Priority != PriorityOnDemand || ups[0].Target.Key == nil || *ups[0].Target.Key != k {
			t.Fatalf("Finish follow-ups = %+v, want the forced scan with its waiter", ups)
		}
		if q.Len() != 0 {
			t.Errorf("Len = %d after Finish, want 0", q.Len())
		}
	})

	t.Run("a scan with no force joins the same way", func(t *testing.T) {
		q, id := startRematch(t)
		plain := force
		plain.Force, plain.Waiter = false, Waiter{ID: 4, EnvID: "e2"}
		if _, err := q.Add(plain); err != nil {
			t.Fatal(err)
		}
		if _, ups, _ := q.Finish(id); len(ups) != 1 || ups[0].Waiter.ID != 4 {
			t.Errorf("follow-ups = %+v, want the scan request", ups)
		}
	})

	t.Run("Done leaves them to the caller that asked for no follow-ups", func(t *testing.T) {
		q, id := startRematch(t)
		if _, err := q.Add(force); err != nil {
			t.Fatal(err)
		}
		if ws, ok := q.Done(id); !ok || len(ws) != 1 {
			t.Errorf("Done = %+v, %v; want only the re-match's own waiter", ws, ok)
		}
	})

	t.Run("a requeued item takes them as a waiting item does", func(t *testing.T) {
		q, id := startRematch(t)
		if _, err := q.Add(force); err != nil {
			t.Fatal(err)
		}
		if _, ok := q.Requeue(id, "", false); !ok {
			t.Fatal("Requeue dropped the item")
		}
		var got Item
		q.Next(func(it *Item, _ Load) Decision {
			got = *it
			return Decision{Wait: true}
		})
		if got.Mode != ModeScan || !got.Force || got.Priority != PriorityOnDemand || got.WaiterCount() != 2 {
			t.Errorf("requeued item = mode %q force %v priority %v waiters %d; want a forced on-demand scan with both waiters", got.Mode, got.Force, got.Priority, got.WaiterCount())
		}
		if _, ups, _ := q.Finish(id); ups != nil {
			t.Errorf("a waiting item has follow-ups %+v", ups)
		}
	})

	t.Run("Remove and CancelEnv reach a follow-up", func(t *testing.T) {
		q, id := startRematch(t)
		if _, err := q.Add(force); err != nil {
			t.Fatal(err)
		}
		if q.Remove(id, 2) {
			t.Error("Remove dropped a running item")
		}
		if _, ups, _ := q.Finish(id); len(ups) != 0 {
			t.Errorf("a removed waiter's follow-up survived: %+v", ups)
		}

		q, id = startRematch(t)
		if _, err := q.Add(force); err != nil {
			t.Fatal(err)
		}
		removed := q.CancelEnv("e2")
		if len(removed) != 1 || removed[0].ID != 2 {
			t.Errorf("CancelEnv removed %+v, want the follow-up's waiter", removed)
		}
		if _, ups, _ := q.Finish(id); len(ups) != 0 {
			t.Errorf("a cancelled environment's follow-up survived: %+v", ups)
		}
	})
}

func TestQueueScanModeWinsOverRematch(t *testing.T) {
	t.Parallel()
	q := NewQueue(bigCaps())
	add(t, q, 1, addOpt{mode: ModeRematch, prio: PriorityRematch, waiter: 1})
	add(t, q, 1, addOpt{mode: ModeScan, prio: PriorityOnDemand, waiter: 2})
	var got Mode
	q.Next(func(it *Item, _ Load) Decision {
		got = it.Mode
		return Decision{Wait: true}
	})
	if got != ModeScan {
		t.Errorf("a full scan attached to a rematch left the item in mode %q, want scan", got)
	}
}

func TestQueueOrder(t *testing.T) {
	t.Parallel()
	q := NewQueue(bigCaps())
	r1 := add(t, q, 1, addOpt{prio: PriorityRematch})
	p1 := add(t, q, 2, addOpt{prio: PriorityPeriodic})
	g1 := add(t, q, 3, addOpt{prio: PriorityGate})
	o1 := add(t, q, 4, addOpt{prio: PriorityOnDemand})
	p2 := add(t, q, 5, addOpt{prio: PriorityPeriodic})
	r2 := add(t, q, 6, addOpt{prio: PriorityRematch})
	// Raising p1 puts it among the on-demand items at its original place: before o1, which came later.
	add(t, q, 2, addOpt{prio: PriorityOnDemand, waiter: 99})

	m := map[ItemID]Assignment{}
	for _, id := range []ItemID{r1, p1, g1, o1, p2, r2} {
		m[id] = Assignment{AgentID: "agent-" + id.Content, EnvID: "e", AgentCap: 1}
	}
	got := drain(q, plan(m))
	want := []ItemID{g1, p1, o1, p2, r1, r2}
	if !slices.Equal(got, want) {
		t.Errorf("start order = %v\nwant        %v", got, want)
	}
}

func TestQueueOrderFIFOWithinPriority(t *testing.T) {
	t.Parallel()
	q := NewQueue(bigCaps())
	var ids []ItemID
	for n := 1; n <= 5; n++ {
		ids = append(ids, add(t, q, n, addOpt{prio: PriorityPeriodic}))
	}
	m := map[ItemID]Assignment{}
	for _, id := range ids {
		m[id] = Assignment{AgentID: "agent-" + id.Content, EnvID: "e"}
	}
	if got := drain(q, plan(m)); !slices.Equal(got, ids) {
		t.Errorf("equal priorities left in order %v, want the Add order %v", got, ids)
	}
}

func TestQueueCaps(t *testing.T) {
	t.Parallel()

	t.Run("per agent: zero reads as one", func(t *testing.T) {
		t.Parallel()
		q := NewQueue(bigCaps())
		a := add(t, q, 1, addOpt{env: "e"})
		b := add(t, q, 2, addOpt{env: "e"})
		m := map[ItemID]Assignment{a: {AgentID: "A", EnvID: "e"}, b: {AgentID: "A", EnvID: "e"}}
		if got := drain(q, plan(m)); !slices.Equal(got, []ItemID{a}) {
			t.Fatalf("started %v, want only %v", got, a)
		}
		if _, ok := q.Done(a); !ok {
			t.Fatal("Done failed")
		}
		if got := drain(q, plan(m)); !slices.Equal(got, []ItemID{b}) {
			t.Errorf("after Done started %v, want %v", got, b)
		}
	})

	t.Run("per agent: the assignment carries the cap", func(t *testing.T) {
		t.Parallel()
		q := NewQueue(bigCaps())
		a := add(t, q, 1, addOpt{env: "e"})
		b := add(t, q, 2, addOpt{env: "e"})
		c := add(t, q, 3, addOpt{env: "e"})
		m := map[ItemID]Assignment{
			a: {AgentID: "A", EnvID: "e", AgentCap: 2},
			b: {AgentID: "A", EnvID: "e", AgentCap: 2},
			c: {AgentID: "A", EnvID: "e", AgentCap: 2},
		}
		if got := drain(q, plan(m)); !slices.Equal(got, []ItemID{a, b}) {
			t.Errorf("started %v, want two of three on an agent of capacity 2", got)
		}
	})

	t.Run("per environment, with the adjacency edge", func(t *testing.T) {
		t.Parallel()
		q := NewQueue(Caps{Env: 2, Global: MaxCap, RematchGlobal: MaxCap})
		i1 := add(t, q, 1, addOpt{env: "X"})
		i2 := add(t, q, 2, addOpt{env: "X"})
		i3 := add(t, q, 3, addOpt{env: "X"})
		i4 := add(t, q, 4, addOpt{env: "Y"})
		m := map[ItemID]Assignment{
			i1: {AgentID: "a1", EnvID: "X"}, i2: {AgentID: "a2", EnvID: "X"},
			i3: {AgentID: "a3", EnvID: "X"}, i4: {AgentID: "a4", EnvID: "Y"},
		}
		got := drain(q, plan(m))
		if want := []ItemID{i1, i2, i4}; !slices.Equal(got, want) {
			t.Fatalf("started %v, want %v: the third item of a full environment must wait and the one behind it go", got, want)
		}
		if q.Len() != 4 {
			t.Errorf("Len = %d, the waiting item must stay queued", q.Len())
		}
		if _, ok := q.Done(i1); !ok {
			t.Fatal("Done failed")
		}
		if got := drain(q, plan(m)); !slices.Equal(got, []ItemID{i3}) {
			t.Errorf("after Done started %v, want the waiting item %v", got, i3)
		}
	})

	t.Run("global", func(t *testing.T) {
		t.Parallel()
		q := NewQueue(Caps{Env: MaxCap, Global: 4, RematchGlobal: MaxCap})
		m := map[ItemID]Assignment{}
		for n := 1; n <= 6; n++ {
			id := add(t, q, n, addOpt{env: fmt.Sprintf("e%d", n)})
			m[id] = Assignment{AgentID: fmt.Sprintf("a%d", n), EnvID: fmt.Sprintf("e%d", n)}
		}
		if got := drain(q, plan(m)); len(got) != 4 {
			t.Errorf("started %d items, want the global cap 4", len(got))
		}
	})

	t.Run("rematch global and one rematch per agent", func(t *testing.T) {
		t.Parallel()
		q := NewQueue(Caps{Env: MaxCap, Global: MaxCap, RematchGlobal: 2})
		m := map[ItemID]Assignment{}
		for n := 1; n <= 3; n++ {
			id := add(t, q, n, addOpt{env: fmt.Sprintf("e%d", n), mode: ModeRematch, prio: PriorityRematch})
			m[id] = Assignment{AgentID: fmt.Sprintf("a%d", n), EnvID: fmt.Sprintf("e%d", n)}
		}
		if got := drain(q, plan(m)); len(got) != 2 {
			t.Errorf("started %d rematches, want the rematch cap 2", len(got))
		}

		q = NewQueue(bigCaps())
		r1 := add(t, q, 1, addOpt{env: "e", mode: ModeRematch, prio: PriorityRematch})
		r2 := add(t, q, 2, addOpt{env: "e", mode: ModeRematch, prio: PriorityRematch})
		s1 := add(t, q, 3, addOpt{env: "e", mode: ModeScan, prio: PriorityRematch})
		m = map[ItemID]Assignment{
			r1: {AgentID: "A", EnvID: "e", AgentCap: 4}, r2: {AgentID: "A", EnvID: "e", AgentCap: 4},
			s1: {AgentID: "A", EnvID: "e", AgentCap: 4},
		}
		if got := drain(q, plan(m)); !slices.Equal(got, []ItemID{r1, s1}) {
			t.Errorf("started %v, want one rematch and the scan beside it on the same agent", got)
		}
	})

	t.Run("an excluded agent is refused", func(t *testing.T) {
		t.Parallel()
		q := NewQueue(bigCaps())
		a := add(t, q, 1, addOpt{env: "e"})
		m := map[ItemID]Assignment{a: {AgentID: "A", EnvID: "e"}}
		if got := drain(q, plan(m)); len(got) != 1 {
			t.Fatal("setup: the item did not start")
		}
		if _, ok := q.Requeue(a, "A", true); !ok {
			t.Fatal("Requeue failed")
		}
		if got := drain(q, plan(m)); len(got) != 0 {
			t.Errorf("the queue assigned an item to an agent in its Exclude set: %v", got)
		}
	})
}

func TestQueueLoad(t *testing.T) {
	t.Parallel()
	q := NewQueue(bigCaps())
	a := add(t, q, 1, addOpt{env: "X", mode: ModeRematch, prio: PriorityRematch})
	if _, ok := q.Next(plan(map[ItemID]Assignment{a: {AgentID: "A", EnvID: "X", AgentCap: 2}})); !ok {
		t.Fatal("the first item did not start")
	}
	add(t, q, 2, addOpt{env: "Y"})
	var got Load
	q.Next(func(it *Item, l Load) Decision {
		got = Load{Global: l.Global, Rematch: l.Rematch, PerAgent: maps.Clone(l.PerAgent), PerEnv: maps.Clone(l.PerEnv), RematchPerAgent: maps.Clone(l.RematchPerAgent)}
		// The planner may scribble on its copy of the load.
		l.PerAgent["A"] = 99
		return Decision{Wait: true}
	})
	if got.Global != 1 || got.Rematch != 1 || got.PerAgent["A"] != 1 || got.PerEnv["X"] != 1 || got.RematchPerAgent["A"] != 1 {
		t.Errorf("Load = %+v", got)
	}
	var again Load
	q.Next(func(it *Item, l Load) Decision { again = l; return Decision{Wait: true} })
	if again.PerAgent["A"] != 1 {
		t.Errorf("the planner's change to its Load copy leaked into the queue: %+v", again)
	}
}

func TestQueueRequeue(t *testing.T) {
	t.Parallel()
	q := NewQueue(bigCaps())
	id := add(t, q, 1, addOpt{env: "e", waiter: 1})
	add(t, q, 1, addOpt{env: "e2", waiter: 2})
	start := func() Step {
		t.Helper()
		st, ok := q.Next(plan(map[ItemID]Assignment{id: {AgentID: "B", EnvID: "e"}}))
		if !ok {
			t.Fatal("the item did not start")
		}
		return st
	}
	start()

	// agent_gone: counted, and the agent is excluded.
	n, ok := q.Requeue(id, "A", true)
	if !ok || n != 1 {
		t.Fatalf("Requeue(A, count) = %d, %v; want 1, true", n, ok)
	}
	var seen Item
	var load Load
	q.Next(func(it *Item, l Load) Decision { seen, load = *it, l; return Decision{Wait: true} })
	if seen.Attempts != 1 || !seen.Exclude["A"] || len(seen.Exclude) != 1 {
		t.Errorf("after Requeue(A, true): attempts %d exclude %v", seen.Attempts, seen.Exclude)
	}
	if load.Global != 0 || load.PerAgent["B"] != 0 || load.PerEnv["e"] != 0 {
		t.Errorf("Requeue did not free the slot: %+v", load)
	}
	if st := start(); len(st.Waiters) != 2 {
		t.Errorf("the item came out with %d waiters, want both kept", len(st.Waiters))
	}

	// busy: not counted, nobody excluded, the earlier state stays as it was.
	n, ok = q.Requeue(id, "", false)
	if !ok || n != 1 {
		t.Fatalf("Requeue(empty, no count) = %d, %v; want 1, true", n, ok)
	}
	q.Next(func(it *Item, _ Load) Decision { seen = *it; return Decision{Wait: true} })
	if seen.Attempts != 1 || !seen.Exclude["A"] || len(seen.Exclude) != 1 {
		t.Errorf("after Requeue(empty, false): attempts %d exclude %v, want them unchanged", seen.Attempts, seen.Exclude)
	}
	if st := start(); len(st.Waiters) != 2 {
		t.Errorf("the item came out with %d waiters, want both kept", len(st.Waiters))
	}

	// A waiting or unknown item cannot be requeued.
	q.Done(id)
	if _, ok := q.Requeue(id, "A", true); ok {
		t.Error("Requeue succeeded for an item that is gone")
	}
	other := add(t, q, 2, addOpt{env: "e"})
	if _, ok := q.Requeue(other, "A", true); ok {
		t.Error("Requeue succeeded for an item that is not running")
	}
}

func TestQueueRequeueDropsAnItemNobodyWaitsFor(t *testing.T) {
	t.Parallel()
	q := NewQueue(bigCaps())
	id := add(t, q, 1, addOpt{env: "e", waiter: 1})
	q.Next(plan(map[ItemID]Assignment{id: {AgentID: "A", EnvID: "e"}}))
	if q.Remove(id, 1) {
		t.Fatal("Remove dropped a running item")
	}
	if _, ok := q.Requeue(id, "A", true); ok {
		t.Error("an item nobody waits for was put back in the queue")
	}
	if q.Len() != 0 {
		t.Errorf("Len = %d, want the cancelled item gone", q.Len())
	}
}

func TestQueueCancel(t *testing.T) {
	t.Parallel()

	t.Run("Remove", func(t *testing.T) {
		t.Parallel()
		q := NewQueue(bigCaps())
		id := add(t, q, 1, addOpt{env: "e", waiter: 1})
		add(t, q, 1, addOpt{env: "e", waiter: 2})
		if q.Remove(id, 1) {
			t.Error("Remove dropped an item that still had a waiter")
		}
		if q.Remove(id, 1) {
			t.Error("Remove of a waiter that is gone returned true")
		}
		if !q.Remove(id, 2) {
			t.Error("Remove of the last waiter of a waiting item did not drop it")
		}
		if q.Len() != 0 {
			t.Errorf("Len = %d, want 0", q.Len())
		}

		run := add(t, q, 2, addOpt{env: "e", waiter: 3})
		q.Next(plan(map[ItemID]Assignment{run: {AgentID: "A", EnvID: "e"}}))
		if q.Remove(run, 3) {
			t.Error("Remove returned true for a running item")
		}
		if q.Len() != 1 {
			t.Error("a running item left the queue before Done")
		}
		if ws, ok := q.Done(run); !ok || len(ws) != 0 {
			t.Errorf("Done = %v, %v; want the item ended with no waiters left", ws, ok)
		}
	})

	t.Run("CancelEnv", func(t *testing.T) {
		t.Parallel()
		q := NewQueue(bigCaps())
		add(t, q, 1, addOpt{env: "e1", waiter: 1})
		both := add(t, q, 2, addOpt{env: "e1", waiter: 2})
		add(t, q, 2, addOpt{env: "e2", waiter: 3})
		run := add(t, q, 3, addOpt{env: "e1", waiter: 4})
		other := add(t, q, 4, addOpt{env: "e2", waiter: 5})
		q.Next(plan(map[ItemID]Assignment{run: {AgentID: "A", EnvID: "e1"}}))

		got := q.CancelEnv("e1")
		ids := []uint64{}
		for _, w := range got {
			if w.EnvID != "e1" {
				t.Errorf("CancelEnv returned a waiter of %q", w.EnvID)
			}
			ids = append(ids, w.ID)
		}
		slices.Sort(ids)
		if !slices.Equal(ids, []uint64{1, 2, 4}) {
			t.Errorf("CancelEnv returned waiters %v, want [1 2 4]", ids)
		}
		// Left: the shared item (now e2 only), the running item (kept until Done) and the e2 item.
		if q.Len() != 3 {
			t.Errorf("Len = %d, want 3", q.Len())
		}
		views := q.Snapshot("e2")
		if len(views) != 2 {
			t.Errorf("e2 sees %d items, want 2 (%v %v)", len(views), both, other)
		}
		if len(q.Snapshot("e1")) != 1 {
			t.Errorf("e1 sees %d items, want the one scan still running in it", len(q.Snapshot("e1")))
		}
		if got := q.CancelEnv("e1"); len(got) != 0 {
			t.Errorf("a second CancelEnv returned %d waiters", len(got))
		}
	})
}

// RemoveWaiting takes a waiter off only an item that is waiting. False says the waiter was left alone or was not
// there, so a caller that reports the waiter's item cancelled on true never reports one whose scan ran.
func TestQueueRemoveWaiting(t *testing.T) {
	t.Parallel()

	t.Run("a waiting item", func(t *testing.T) {
		t.Parallel()
		q := NewQueue(bigCaps())
		id := add(t, q, 1, addOpt{env: "e", waiter: 1})
		add(t, q, 1, addOpt{env: "e", waiter: 2})
		if !q.RemoveWaiting(id, 1) {
			t.Error("RemoveWaiting did not take a waiter off a waiting item")
		}
		if q.RemoveWaiting(id, 1) {
			t.Error("RemoveWaiting of a waiter that is gone returned true")
		}
		if !q.Has(id) {
			t.Error("the item was dropped while it still had a waiter")
		}
		if !q.RemoveWaiting(id, 2) {
			t.Error("RemoveWaiting did not take the last waiter off")
		}
		if q.Has(id) || q.Len() != 0 {
			t.Errorf("Len = %d, Has = %v; want the item nobody waits for dropped", q.Len(), q.Has(id))
		}
	})

	t.Run("a running item keeps its waiter", func(t *testing.T) {
		t.Parallel()
		q := NewQueue(bigCaps())
		id := add(t, q, 1, addOpt{env: "e", waiter: 1})
		q.Next(plan(map[ItemID]Assignment{id: {AgentID: "A", EnvID: "e"}}))
		if q.RemoveWaiting(id, 1) {
			t.Error("RemoveWaiting took a waiter off a running item")
		}
		if ws, ok := q.Done(id); !ok || len(ws) != 1 || ws[0].ID != 1 {
			t.Errorf("Done = %+v, %v; want the waiter still on the item to be told", ws, ok)
		}
	})

	t.Run("an item that ended", func(t *testing.T) {
		t.Parallel()
		q := NewQueue(bigCaps())
		id := add(t, q, 1, addOpt{env: "e", waiter: 1})
		q.Next(plan(map[ItemID]Assignment{id: {AgentID: "A", EnvID: "e"}}))
		if _, ok := q.Done(id); !ok {
			t.Fatal("Done did not end the running item")
		}
		if q.RemoveWaiting(id, 1) {
			t.Error("RemoveWaiting returned true for an item that already ended, whose waiter was told its outcome")
		}
	})

	t.Run("a waiter the item does not hold", func(t *testing.T) {
		t.Parallel()
		q := NewQueue(bigCaps())
		id := add(t, q, 1, addOpt{env: "e", waiter: 1})
		if q.RemoveWaiting(id, 9) || q.RemoveWaiting(id, 0) {
			t.Error("RemoveWaiting returned true for a waiter that is not on the item")
		}
		if !q.Has(id) {
			t.Error("the item lost a waiter that was not the one named")
		}
	})

	t.Run("a follow-up of a running re-match", func(t *testing.T) {
		t.Parallel()
		q := NewQueue(bigCaps())
		id := add(t, q, 1, addOpt{mode: ModeRematch, prio: PriorityRematch, env: "e1", waiter: 1})
		q.Next(plan(map[ItemID]Assignment{id: {AgentID: "A", EnvID: "e1"}}))
		k := keyN(t, 1)
		if _, err := q.Add(Request{Target: Target{Key: &k}, Scope: ScopeShared, EnvID: "e2", Priority: PriorityOnDemand, Mode: ModeScan, Force: true, Waiter: Waiter{ID: 2, EnvID: "e2"}}); err != nil {
			t.Fatal(err)
		}
		if q.RemoveWaiting(id, 2) {
			t.Error("RemoveWaiting took a waiter off an item that is running")
		}
		if _, ups, _ := q.Finish(id); len(ups) != 1 || ups[0].Waiter.ID != 2 {
			t.Errorf("Finish follow-ups = %+v, want the follow-up left as it was", ups)
		}
	})

	t.Run("a requeued item waits again", func(t *testing.T) {
		t.Parallel()
		q := NewQueue(bigCaps())
		id := add(t, q, 1, addOpt{env: "e", waiter: 1})
		q.Next(plan(map[ItemID]Assignment{id: {AgentID: "A", EnvID: "e"}}))
		if q.RemoveWaiting(id, 1) {
			t.Fatal("RemoveWaiting took a waiter off a running item")
		}
		if _, ok := q.Requeue(id, "", false); !ok {
			t.Fatal("Requeue dropped the item")
		}
		if !q.RemoveWaiting(id, 1) {
			t.Error("RemoveWaiting did not take the waiter off an item that is waiting again")
		}
	})
}

func TestQueueSnapshot(t *testing.T) {
	t.Parallel()
	q := NewQueue(bigCaps())
	queued := add(t, q, 1, addOpt{env: "e1", waiter: 1, prio: PriorityOnDemand})
	running := add(t, q, 2, addOpt{env: "e2", waiter: 2})
	add(t, q, 3, addOpt{env: "e3", waiter: 3})
	q.Next(plan(map[ItemID]Assignment{running: {AgentID: "A", EnvID: "e1"}}))

	views := q.Snapshot("e1")
	if len(views) != 2 {
		t.Fatalf("Snapshot(e1) = %d items, want 2", len(views))
	}
	byState := map[string]ItemView{}
	for _, v := range views {
		byState[v.State] = v
	}
	if v := byState["queued"]; v.Target.Content() != queued.Content || v.Priority != PriorityOnDemand || v.AgentID != "" {
		t.Errorf("queued view = %+v", v)
	}
	if v := byState["scanning"]; v.Target.Content() != running.Content || v.AgentID != "A" {
		t.Errorf("scanning view = %+v", v)
	}
	// e2 waits for the running item but the scan runs in e1: e2 sees it too, as scanning.
	if v := q.Snapshot("e2"); len(v) != 1 || v[0].State != "scanning" {
		t.Errorf("Snapshot(e2) = %+v", v)
	}
	if v := q.Snapshot("e3"); len(v) != 1 || v[0].State != "queued" {
		t.Errorf("Snapshot(e3) = %+v", v)
	}
	if v := q.Snapshot("nobody"); len(v) != 0 {
		t.Errorf("Snapshot(nobody) = %+v", v)
	}
}

func TestQueueEmpty(t *testing.T) {
	t.Parallel()
	q := NewQueue(DefaultCaps())
	if st, ok := q.Next(func(*Item, Load) Decision { t.Error("try called on an empty queue"); return Decision{} }); ok {
		t.Errorf("Next on an empty queue = %+v, true", st)
	}
	var load Load
	add(t, q, 1, addOpt{waiter: 1})
	q.Next(func(_ *Item, l Load) Decision { load = l; return Decision{Wait: true} })
	if load.Global != 0 || load.Rematch != 0 || len(load.PerAgent) != 0 || len(load.PerEnv) != 0 || len(load.RematchPerAgent) != 0 {
		t.Errorf("the load of an idle queue = %+v, want zero", load)
	}
	if q.Len() != 1 {
		t.Error("an item whose planner said wait left the queue")
	}
}

func TestQueueClampsCaps(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ in, want Caps }{
		"zero":    {Caps{}, Caps{Env: 1, Global: 1, RematchGlobal: 1}},
		"low":     {Caps{Env: -3, Global: 0, RematchGlobal: -1}, Caps{Env: 1, Global: 1, RematchGlobal: 1}},
		"high":    {Caps{Env: 17, Global: 1000, RematchGlobal: 99}, Caps{Env: 16, Global: 16, RematchGlobal: 16}},
		"inside":  {Caps{Env: 3, Global: 5, RematchGlobal: 2}, Caps{Env: 3, Global: 5, RematchGlobal: 2}},
		"default": {DefaultCaps(), Caps{Env: 2, Global: 4, RematchGlobal: 2}},
	} {
		if got := NewQueue(c.in).Caps(); got != c.want {
			t.Errorf("%s: NewQueue(%+v).Caps() = %+v, want %+v", name, c.in, got, c.want)
		}
		q := NewQueue(DefaultCaps())
		q.SetCaps(c.in)
		if got := q.Caps(); got != c.want {
			t.Errorf("%s: SetCaps(%+v) gave %+v, want %+v", name, c.in, got, c.want)
		}
	}
}

func TestQueueDrop(t *testing.T) {
	t.Parallel()
	q := NewQueue(bigCaps())
	a := add(t, q, 1, addOpt{env: "e", waiter: 1})
	add(t, q, 1, addOpt{env: "e", waiter: 2})
	add(t, q, 2, addOpt{env: "e", waiter: 3})
	st, ok := q.Next(func(it *Item, _ Load) Decision {
		if it.ID == a {
			return Decision{Drop: "no_capable_holder"}
		}
		return Decision{Wait: true}
	})
	if !ok || st.ID != a || st.Dropped != "no_capable_holder" || len(st.Waiters) != 2 {
		t.Fatalf("Next = %+v, %v; want the dropped item with its 2 waiters", st, ok)
	}
	if st.Assignment != (Assignment{}) {
		t.Errorf("a dropped item came with an assignment: %+v", st.Assignment)
	}
	if q.Len() != 1 {
		t.Errorf("Len = %d, want the other item only", q.Len())
	}
}

func TestQueueWaitDoesNotBlockTheRest(t *testing.T) {
	t.Parallel()
	q := NewQueue(bigCaps())
	first := add(t, q, 1, addOpt{env: "e", prio: PriorityGate})
	second := add(t, q, 2, addOpt{env: "e", prio: PriorityRematch})
	st, ok := q.Next(func(it *Item, _ Load) Decision {
		if it.ID == first {
			return Decision{Wait: true, OfferDB: []string{"A"}}
		}
		return Decision{Assign: &Assignment{AgentID: "A", EnvID: "e"}}
	})
	if !ok || st.ID != second {
		t.Errorf("Next = %+v, %v; want the later item placed while the first waits", st, ok)
	}
	if q.Len() != 2 {
		t.Errorf("Len = %d, the waiting item must stay queued", q.Len())
	}
}

// The planner runs without the queue's lock: it may call back into the queue, and a change made
// meanwhile is honoured.
func TestQueueNextDoesNotHoldTheLockInTry(t *testing.T) {
	t.Parallel()
	q := NewQueue(bigCaps())
	a := add(t, q, 1, addOpt{env: "e", waiter: 1})
	b := add(t, q, 2, addOpt{env: "e", waiter: 2})
	st, ok := q.Next(func(it *Item, _ Load) Decision {
		if it.ID == a {
			// Cancelled while the planner thinks about it, and a new item arrives.
			q.Remove(a, 1)
			add(t, q, 3, addOpt{env: "e", waiter: 3})
			return Decision{Assign: &Assignment{AgentID: "A", EnvID: "e"}}
		}
		if it.ID == b {
			return Decision{Assign: &Assignment{AgentID: "B", EnvID: "e"}}
		}
		return Decision{Wait: true}
	})
	if !ok || st.ID != b {
		t.Errorf("Next = %+v, %v; want %v: the item removed during try must not start", st, ok, b)
	}
	if q.Len() != 2 {
		t.Errorf("Len = %d, want 2 (the running item and the new one)", q.Len())
	}
}

// A request that joins an item while the planner is deciding about it was not part of that decision: a drop made
// without the waiter's environment must not end the waiter too. The item stays queued, with both waiters, to be
// planned again.
func TestQueueNextDoesNotApplyADecisionMadeWithoutAJoiner(t *testing.T) {
	t.Parallel()
	q := NewQueue(bigCaps())
	a := add(t, q, 1, addOpt{env: "e1", waiter: 1})
	if st, ok := q.Next(func(it *Item, _ Load) Decision {
		// No holder in e1; a request for e2 joins while this is decided.
		add(t, q, 1, addOpt{env: "e2", waiter: 2})
		return Decision{Drop: "no_capable_holder"}
	}); ok {
		t.Fatalf("Next = %+v, want the drop not applied: the joiner was not part of the decision", st)
	}
	if !q.Has(a) {
		t.Fatal("the item was dropped with a waiter that joined after the planner read it")
	}
	// Planned again with both waiters, the same drop applies to both.
	st, ok := q.Next(func(it *Item, _ Load) Decision {
		if it.WaiterCount() != 2 {
			t.Errorf("the planner saw %d waiters, want 2", it.WaiterCount())
		}
		return Decision{Drop: "no_capable_holder"}
	})
	if !ok || st.ID != a || len(st.Waiters) != 2 {
		t.Errorf("Next = %+v, %v; want the item dropped with both waiters", st, ok)
	}
}
