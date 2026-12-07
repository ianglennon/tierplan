// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// TestServiceScansAndStores is the tracer: one submitted request is planned on a live holder, scanned through the
// hub, ingested and reported to its waiter.
func TestServiceScansAndStores(t *testing.T) {
	r := newRig(t, "env-a")
	k := storeKey(1)
	h := r.addClassic("env-a", "agent-a", k)
	r.setPolicy("env-a", Overrides{MemoryBytes: ptr(int64(1 << 30)), BudgetSeconds: ptr(int64(300))})
	r.start()

	w, ev := newWaiter("env-a")
	r.svc.Submit(keyReq(k, "env-a", PriorityPeriodic, w))

	out, states := awaitOutcome(t, ev)
	if out.State != StateScanned || out.Code != "" || !out.Stored || out.Key == nil || *out.Key != k || !slices.Equal(out.Keys, []Key{k}) {
		t.Fatalf("outcome = %+v, want a stored scan of %v", out, k)
	}
	if len(states) == 0 || states[0] != ProgressAssigned {
		t.Errorf("progress before the outcome = %v, want it to start with %q", states, ProgressAssigned)
	}

	calls := r.hub.requests()
	if len(calls) != 1 {
		t.Fatalf("the hub saw %d requests, want 1", len(calls))
	}
	req := calls[0].Call.Request
	if calls[0].Agent != "agent-a" || req.Image != h.InspectID || req.Platform != h.Platform || req.Mode != "" {
		t.Errorf("request = agent %q %+v, want agent-a scanning %q on %q", calls[0].Agent, req, h.InspectID, h.Platform)
	}
	if id, err := uuid.Parse(req.JobID); err != nil || id.Version() != 7 {
		t.Errorf("job ID %q is not a UUIDv7 (%v)", req.JobID, err)
	}
	if req.BudgetSeconds != 300 || req.Limits == nil || req.Limits.MemoryBytes != 1<<30 {
		t.Errorf("limits = budget %d, %+v; want the policy's 300 s and 1 GiB", req.BudgetSeconds, req.Limits)
	}

	ctx := testsupport.Context(t)
	res, ok, err := r.store.ResultFor(ctx, k, ScopeShared)
	if err != nil || !ok || res.Status != StatusScanned {
		t.Fatalf("stored result = %+v, %v, %v; want a scanned one in scope shared", res, ok, err)
	}
	if got, ok, err := r.store.ResolveAlias(ctx, "env-a", h.InspectID, h.Platform); err != nil || !ok || got != k {
		t.Errorf("alias = %v, %v, %v; want %v", got, ok, err, k)
	}
	if n := r.svc.queue.Len(); n != 0 {
		t.Errorf("%d items left in the queue", n)
	}
}

func TestResolveHolder(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	svc := NewService(ServiceConfig{Store: st})
	ctx := testsupport.Context(t)
	own, shared := storeKey(1), storeKey(2)
	const inspect = "sha256:0000000000000000000000000000000000000000000000000000000000000abc"
	const platform = "linux/amd64"

	h := Holder{EnvID: "env-a", InspectID: inspect, Platform: platform, StoreKind: dockerx.StoreKindContainerd}
	if k, ok, err := svc.ResolveHolder(ctx, "env-a", h); err != nil || ok {
		t.Fatalf("with no alias a containerd holder resolves to %v, %v, %v; want unknown", k, ok, err)
	}

	for scope, k := range map[Scope]Key{"env-a": own, ScopeShared: shared} {
		in := saveInput(k, scope, storeT0)
		in.Aliases = []Alias{{Scope: scope, InspectID: inspect, Platform: platform}}
		if err := st.Save(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	if k, ok, err := svc.ResolveHolder(ctx, "env-a", h); err != nil || !ok || k != own {
		t.Errorf("the reader's own scope gives %v, %v, %v; want %v", k, ok, err, own)
	}
	if k, ok, err := svc.ResolveHolder(ctx, "env-b", h); err != nil || !ok || k != shared {
		t.Errorf("another reader gives %v, %v, %v; want the shared %v", k, ok, err, shared)
	}
}

func TestResolveHolderStoreKinds(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	svc := NewService(ServiceConfig{Store: st})
	ctx := testsupport.Context(t)
	k := storeKey(7)

	for _, tc := range []struct {
		name  string
		kind  string
		known bool
	}{
		{"classic reads the inspect ID as the config digest", dockerx.StoreKindClassic, true},
		{"containerd does not", dockerx.StoreKindContainerd, false},
		{"an unknown store kind never reads as classic", StoreKindUnknown, false},
	} {
		h := Holder{EnvID: "env-a", InspectID: k.Digest, Platform: k.Platform, StoreKind: tc.kind}
		got, ok, err := svc.ResolveHolder(ctx, "env-a", h)
		if err != nil || ok != tc.known || (ok && got != k) {
			t.Errorf("%s: resolved %v, %v, %v; want known %v", tc.name, got, ok, err, tc.known)
		}
	}

	// A holder whose image has no platform cannot be keyed at all.
	if _, ok, err := svc.ResolveHolder(ctx, "env-a", Holder{EnvID: "env-a", InspectID: k.Digest, StoreKind: dockerx.StoreKindClassic}); err != nil || ok {
		t.Errorf("a holder with no platform resolved: %v, %v", ok, err)
	}
}
