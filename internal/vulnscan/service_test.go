// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/tunnel"
	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
	"github.com/ianglennon/tierplan/proto/wire"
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

// twoAgents puts classic holders of k on agent-a and agent-b in env-a. agent-a is ranked first by the planner:
// agent-b's DB is older than the mirror's.
func twoAgents(t *testing.T, k Key) *rig {
	t.Helper()
	r := newRig(t, "env-a")
	r.addClassic("env-a", "agent-a", k)
	r.addClassic("env-a", "agent-b", k)
	r.setDB("agent-b", ingestDBBuilt.Add(-time.Hour))
	return r
}

func agentsOf(calls []hubCall) []string {
	var out []string
	for _, c := range calls {
		out = append(out, c.Agent)
	}
	return out
}

func TestServiceRetriesAgentGone(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"the session ends", tunnel.ErrAgentGone},
		{"the stream ends without a result", tunnel.ErrScanIncomplete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := storeKey(1)
			r := twoAgents(t, k)
			r.hub.script("agent-a", answer(tunnel.ScanOutcome{}, tc.err))
			r.start()
			w, ev := newWaiter("env-a")
			r.svc.Submit(keyReq(k, "env-a", PriorityPeriodic, w))
			out, _ := awaitOutcome(t, ev)
			if out.State != StateScanned || !out.Stored {
				t.Fatalf("outcome = %+v, want a stored scan on the second holder", out)
			}
			if got := agentsOf(r.hub.requests()); !slices.Equal(got, []string{"agent-a", "agent-b"}) {
				t.Errorf("agents asked = %v, want agent-a and then another holder, agent-b (adjacency)", got)
			}
		})
	}

	t.Run("two attempts end in agent_gone", func(t *testing.T) {
		k := storeKey(1)
		r := twoAgents(t, k)
		r.hub.script("agent-a", gone())
		r.hub.script("agent-b", gone())
		r.start()
		w, ev := newWaiter("env-a")
		r.svc.Submit(keyReq(k, "env-a", PriorityPeriodic, w))
		out, _ := awaitOutcome(t, ev)
		if out.State != StateFailed || out.Code != CodeAgentGone || out.Stored {
			t.Fatalf("outcome = %+v, want failed agent_gone", out)
		}
		if got := agentsOf(r.hub.requests()); !slices.Equal(got, []string{"agent-a", "agent-b"}) {
			t.Errorf("agents asked = %v, want one try on each", got)
		}
		res, ok, err := r.store.ResultFor(testsupport.Context(t), k, ScopeShared)
		if err != nil || !ok || res.Status != StatusFailed || res.LastError != CodeAgentGone || res.Attempts != 2 {
			t.Errorf("header = %+v, %v, %v; want failed, agent_gone, 2 attempts", res, ok, err)
		}
	})
}

func TestServiceBusyTriesAnother(t *testing.T) {
	t.Run("another holder takes it", func(t *testing.T) {
		k := storeKey(1)
		r := twoAgents(t, k)
		r.hub.script("agent-a", answer(errOutcome(scanwire.ErrBusy), nil))
		r.start()
		w, ev := newWaiter("env-a")
		r.svc.Submit(keyReq(k, "env-a", PriorityPeriodic, w))
		out, _ := awaitOutcome(t, ev)
		if out.State != StateScanned {
			t.Fatalf("outcome = %+v, want a stored scan", out)
		}
		if got := agentsOf(r.hub.requests()); !slices.Equal(got, []string{"agent-a", "agent-b"}) {
			t.Errorf("agents asked = %v, want agent-a, which was busy, and then agent-b", got)
		}
		// A busy answer is no attempt: the second busy in a row would otherwise end the item as agent_gone.
		if res, ok, _ := r.store.ResultFor(testsupport.Context(t), k, ScopeShared); !ok || res.Attempts != 0 || res.LastError != "" {
			t.Errorf("header = %+v, want no attempt recorded", res)
		}
	})

	t.Run("a busy error and then busy again never reads as agent gone", func(t *testing.T) {
		k := storeKey(1)
		r := twoAgents(t, k)
		r.hub.script("agent-a", answer(tunnel.ScanOutcome{}, tunnel.ErrBusy))
		r.hub.script("agent-b", answer(errOutcome(scanwire.ErrBusy), nil))
		r.start()
		w, ev := newWaiter("env-a")
		r.svc.Submit(keyReq(k, "env-a", PriorityPeriodic, w))
		awaitProgress(t, ev, ViewQueued) // agent-a was busy
		awaitProgress(t, ev, ViewQueued) // so was agent-b
		// Both are skipped until the next tick; then agent-a, with no script left, scans.
		r.clk.Tick(t, DefaultTick)
		out, _ := awaitOutcome(t, ev)
		if out.State != StateScanned {
			t.Fatalf("outcome = %+v, want a stored scan after the tick", out)
		}
		if got := agentsOf(r.hub.requests()); !slices.Equal(got, []string{"agent-a", "agent-b", "agent-a"}) {
			t.Errorf("agents asked = %v, want a, b and then a again after the tick", got)
		}
	})

	t.Run("with only one agent the item waits for the next tick", func(t *testing.T) {
		k := storeKey(1)
		r := newRig(t, "env-a")
		r.addClassic("env-a", "agent-a", k)
		r.hub.script("agent-a", answer(errOutcome(scanwire.ErrBusy), nil))
		r.start()
		w, ev := newWaiter("env-a")
		r.svc.Submit(keyReq(k, "env-a", PriorityPeriodic, w))
		awaitProgress(t, ev, ViewQueued)
		if live := r.svc.Live("env-a"); len(live) != 1 || live[0].State != ViewQueued {
			t.Fatalf("Live = %+v, want the item queued", live)
		}
		if n := len(r.hub.requests()); n != 1 {
			t.Fatalf("the agent was asked %d times before the tick, want 1", n)
		}
		r.clk.Tick(t, DefaultTick)
		out, _ := awaitOutcome(t, ev)
		if out.State != StateScanned {
			t.Fatalf("outcome = %+v, want a stored scan on the same agent after the tick", out)
		}
	})
}

func TestServiceStopped(t *testing.T) {
	t.Run("scanning on retries on another holder", func(t *testing.T) {
		k := storeKey(1)
		r := twoAgents(t, k)
		r.setPolicy("env-a", Overrides{Enabled: ptr(true)})
		r.hub.script("agent-a", answer(errOutcome(scanwire.ErrStopped), nil))
		r.start()
		w, ev := newWaiter("env-a")
		r.svc.Submit(keyReq(k, "env-a", PriorityPeriodic, w))
		out, _ := awaitOutcome(t, ev)
		if out.State != StateScanned {
			t.Fatalf("outcome = %+v, want a stored scan", out)
		}
		if got := agentsOf(r.hub.requests()); !slices.Equal(got, []string{"agent-a", "agent-b"}) {
			t.Errorf("agents asked = %v, want agent-a and then agent-b", got)
		}
	})

	t.Run("scanning off ends it cancelled", func(t *testing.T) {
		k := storeKey(1)
		r := twoAgents(t, k)
		r.setPolicy("env-a", Overrides{Enabled: ptr(true)})
		r.hub.script("agent-a", func(context.Context, tunnel.ScanCall) (tunnel.ScanOutcome, error) {
			r.setPolicy("env-a", Overrides{Enabled: ptr(false)})
			return errOutcome(scanwire.ErrStopped), nil
		})
		r.start()
		w, ev := newWaiter("env-a")
		r.svc.Submit(keyReq(k, "env-a", PriorityPeriodic, w))
		out, _ := awaitOutcome(t, ev)
		if out.State != StateCancelled || out.Stored {
			t.Fatalf("outcome = %+v, want cancelled", out)
		}
		if n := len(r.hub.requests()); n != 1 {
			t.Errorf("%d requests, want 1: nothing is retried once scanning is off", n)
		}
		if res, ok, _ := r.store.ResultFor(testsupport.Context(t), k, ScopeShared); ok {
			t.Errorf("a cancelled item left a header: %+v", res)
		}
	})
}

func TestServiceHardDeadline(t *testing.T) {
	k := storeKey(1)
	r := twoAgents(t, k)
	r.hub.holdAgent("agent-a")
	r.hub.holdAgent("agent-b")
	r.start()
	w, ev := newWaiter("env-a")
	r.svc.Submit(keyReq(k, "env-a", PriorityPeriodic, w))

	// No budget is set, so the default ten minutes apply: the deadline is twelve minutes on the injected clock.
	first := testsupport.Await(t, "the first scan to start", r.hub.started)
	r.clk.Advance(11*time.Minute + 59*time.Second)
	select {
	case e := <-ev:
		if e.Kind == EventOutcome {
			t.Fatalf("the item ended %+v before its deadline", e.Outcome)
		}
	default:
	}
	r.clk.Advance(time.Second)
	second := testsupport.Await(t, "the retry to start on another holder", r.hub.started)
	if first.Agent != "agent-a" || second.Agent != "agent-b" {
		t.Fatalf("scans started on %q then %q, want agent-a then agent-b", first.Agent, second.Agent)
	}
	r.clk.Advance(12 * time.Minute)
	out, _ := awaitOutcome(t, ev)
	if out.State != StateFailed || out.Code != CodeAgentGone {
		t.Fatalf("outcome = %+v, want failed agent_gone after two deadlines", out)
	}
	res, ok, err := r.store.ResultFor(testsupport.Context(t), k, ScopeShared)
	if err != nil || !ok || res.Attempts != 2 || res.LastError != CodeAgentGone {
		t.Errorf("header = %+v, %v, %v; want agent_gone with 2 attempts", res, ok, err)
	}
}

func TestServiceDropUnscannable(t *testing.T) {
	t.Run("a local socket holder with no key yet", func(t *testing.T) {
		r := newRig(t, "env-a")
		h := Holder{
			EnvID: "env-a", NodeID: "node-1", Role: "manager", Local: true, InspectID: "sha256:inspect-local",
			Platform: "linux/amd64", Hint: HintOf("linux/amd64", []string{"layer"}),
		}
		r.holders.set("env-a", h)
		r.start()
		w, ev := newWaiter("env-a")
		r.svc.Submit(hintReq(h, "env-a", PriorityPeriodic, w))
		out, _ := awaitOutcome(t, ev)
		if out.State != StateUnscannable || out.Code != ReasonLocalSocketOnly {
			t.Fatalf("outcome = %+v, want unscannable local_socket_only", out)
		}
		f, ok, err := r.store.FailureFor(testsupport.Context(t), ScopeShared, h.InspectID, h.Platform)
		if err != nil || !ok || f.Code != ReasonLocalSocketOnly || f.EnvID != "env-a" {
			t.Errorf("failure row = %+v, %v, %v; want local_socket_only for the holder", f, ok, err)
		}
		if n := len(r.hub.requests()); n != 0 {
			t.Errorf("%d requests for a holder no agent reaches", n)
		}
	})

	t.Run("a known key goes on its header", func(t *testing.T) {
		k := storeKey(1)
		r := newRig(t, "env-a")
		r.addClassic("env-a", "agent-a", k)
		r.hub.mu.Lock()
		v := r.hub.views["agent-a"]
		v.Facts.State = wire.ScanStateDisabledByHost
		r.hub.views["agent-a"] = v
		r.hub.mu.Unlock()
		r.start()
		w, ev := newWaiter("env-a")
		r.svc.Submit(keyReq(k, "env-a", PriorityPeriodic, w))
		out, _ := awaitOutcome(t, ev)
		if out.State != StateUnscannable || out.Code != ReasonDisabledByHost {
			t.Fatalf("outcome = %+v, want unscannable disabled_by_host", out)
		}
		res, ok, err := r.store.ResultFor(testsupport.Context(t), k, ScopeShared)
		if err != nil || !ok || res.Status != StatusUnscannable || res.LastError != ReasonDisabledByHost {
			t.Errorf("header = %+v, %v, %v; want unscannable, disabled_by_host", res, ok, err)
		}
		if _, ok, _ := r.store.FailureFor(testsupport.Context(t), ScopeShared, k.Digest, k.Platform); ok {
			t.Error("a known key also got a not-yet-keyed failure row")
		}
	})

	t.Run("no live holder at all", func(t *testing.T) {
		k := storeKey(1)
		r := newRig(t, "env-a")
		r.start()
		w, ev := newWaiter("env-a")
		r.svc.Submit(keyReq(k, "env-a", PriorityPeriodic, w))
		out, _ := awaitOutcome(t, ev)
		if out.State != StateUnscannable || out.Code != ReasonNoCapableHolder {
			t.Fatalf("outcome = %+v, want unscannable no_capable_holder", out)
		}
	})
}

func TestServiceRematchWait(t *testing.T) {
	k := storeKey(1)
	r := newRig(t, "env-a")
	r.addClassic("env-a", "agent-a", k)
	r.addClassic("env-a", "agent-b", k)
	// Both agents speak the rematch and hold a DB older than the mirror's, and scanning is on.
	r.setDB("agent-a", ingestDBBuilt.Add(-2*time.Hour))
	r.setDB("agent-b", ingestDBBuilt.Add(-2*time.Hour))
	r.setPolicy("env-a", Overrides{Enabled: ptr(true)})
	ctx := testsupport.Context(t)
	in := saveInput(k, ScopeShared, storeT0, testFinding("CVE-2024-0001"))
	in.Inventory = []byte("inventory")
	if err := r.store.Save(ctx, in); err != nil {
		t.Fatal(err)
	}
	r.start()

	w, ev := newWaiter("env-a")
	r.svc.Submit(Request{Target: Target{Key: &k}, Scope: ScopeShared, EnvID: "env-a", Priority: PriorityRematch, Mode: ModeRematch, Waiter: w})
	var offered []string
	for range 2 {
		offered = append(offered, testsupport.Await(t, "an offer of the DB", r.hub.offerCh))
	}
	slices.Sort(offered)
	if !slices.Equal(offered, []string{"agent-a", "agent-b"}) {
		t.Fatalf("offered to %v, want each agent once", offered)
	}
	if n := len(r.hub.requests()); n != 0 {
		t.Fatalf("%d scans while the DB was being offered", n)
	}

	// A tick that falls inside the wait changes nothing: no second offer, the item stays.
	r.clk.Tick(t, time.Minute)
	r.clk.Tick(t, tunnel.DBInstallWait)
	out, _ := awaitOutcome(t, ev)
	if out.Code != ReasonStaleDB {
		t.Fatalf("outcome = %+v, want stale_db after the install wait", out)
	}
	if got := r.hub.offered(); len(got) != 2 {
		t.Errorf("offers = %v, want exactly one for each agent", got)
	}
	res, ok, err := r.store.ResultFor(ctx, k, ScopeShared)
	if err != nil || !ok || !res.StaleDB || res.Status != StatusScanned {
		t.Errorf("result = %+v, %v, %v; want the scanned result marked stale_db", res, ok, err)
	}
}

func TestServiceOrder(t *testing.T) {
	r := newRig(t, "env-a")
	blocker, low, high := storeKey(1), storeKey(2), storeKey(3)
	r.addClassic("env-a", "agent-a", blocker)
	r.addClassic("env-a", "agent-a", low)
	r.addClassic("env-a", "agent-a", high)
	release := r.hub.holdAgent("agent-a")
	r.start()

	wb, evb := newWaiter("env-a")
	r.svc.Submit(keyReq(blocker, "env-a", PriorityPeriodic, wb))
	testsupport.Await(t, "the blocker to start", r.hub.started)
	for len(r.holders.readCh) > 0 {
		<-r.holders.readCh
	}

	// The dispatcher plans one pass at a time. A pass that began before the on-demand item was queued has
	// not seen it, so the agent is freed only once a pass that began after it has: its read of the holders
	// is the sign.
	wl, evl := newWaiter("env-a")
	wh, evh := newWaiter("env-a")
	r.svc.Submit(keyReq(low, "env-a", PriorityPeriodic, wl))
	testsupport.Await(t, "a pass to plan the periodic item", r.holders.readCh)
	r.svc.Submit(keyReq(high, "env-a", PriorityOnDemand, wh))
	testsupport.Await(t, "a pass to plan both items", r.holders.readCh)
	r.hub.mu.Lock()
	delete(r.hub.holds, "agent-a")
	r.hub.mu.Unlock()
	close(release)

	for _, want := range []Key{high, low} {
		c := testsupport.Await(t, "the next scan to start", r.hub.started)
		if c.Call.Request.Image != want.Digest {
			t.Fatalf("the next scan is of %q, want %q: the on-demand item first", c.Call.Request.Image, want.Digest)
		}
	}
	for _, ev := range []<-chan Event{evb, evl, evh} {
		if out, _ := awaitOutcome(t, ev); out.State != StateScanned {
			t.Errorf("outcome = %+v, want scanned", out)
		}
	}
}
