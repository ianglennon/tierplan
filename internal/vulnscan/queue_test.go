// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import "testing"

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
	q := NewQueue()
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

func TestQueueAddRefusesNoTarget(t *testing.T) {
	t.Parallel()
	if _, err := NewQueue().Add(Request{Scope: ScopeShared}); err == nil {
		t.Error("Add accepted a request with no target")
	}
	if _, err := NewQueue().Add(Request{Target: Target{Key: &Key{Digest: "sha256:x", Platform: "linux/amd64"}}}); err == nil {
		t.Error("Add accepted a malformed key")
	}
}
