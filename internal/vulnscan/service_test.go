// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"math"
	"slices"
	"sync"
	"sync/atomic"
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

// TestServiceHugeStoredBudgetKeepsTheDeadline is AP-03: a budget stored past the bound (a row written before the bound
// existed, or by hand) must not overflow time.Duration and fire the hard deadline at once.
func TestServiceHugeStoredBudgetKeepsTheDeadline(t *testing.T) {
	k := storeKey(1)
	r := twoAgents(t, k)
	r.hub.holdAgent("agent-a")
	r.hub.holdAgent("agent-b")
	r.setPolicy("env-a", Overrides{BudgetSeconds: ptr(int64(300))})
	if _, err := r.store.St.Write.ExecContext(testsupport.Context(t), `UPDATE vuln_scan_env_policy SET budget_seconds = ? WHERE env_id = 'env-a'`, int64(math.MaxInt64)); err != nil {
		t.Fatal(err)
	}
	if err := r.cache.Load(testsupport.Context(t)); err != nil {
		t.Fatal(err)
	}
	r.start()
	w, ev := newWaiter("env-a")
	r.svc.Submit(keyReq(k, "env-a", PriorityPeriodic, w))

	first := testsupport.Await(t, "the scan to start", r.hub.started)
	if got := r.hub.requests()[0].Call.Request.BudgetSeconds; got != MaxBudgetSeconds {
		t.Errorf("the request carries a budget of %d s, want it clamped to %d", got, MaxBudgetSeconds)
	}
	// The deadline is the clamped budget and two minutes: the first scan is retried on the other holder only then.
	r.clk.Advance(MaxBudgetSeconds*time.Second + deadlineSlack)
	second := testsupport.Await(t, "the retry to start on another holder", r.hub.started)
	if first.Agent != "agent-a" || second.Agent != "agent-b" {
		t.Fatalf("scans started on %q then %q, want agent-a then agent-b", first.Agent, second.Agent)
	}
	r.clk.Advance(MaxBudgetSeconds*time.Second + deadlineSlack)
	if out, _ := awaitOutcome(t, ev); out.State != StateFailed || out.Code != CodeAgentGone {
		t.Fatalf("outcome = %+v, want failed agent_gone after two deadlines", out)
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

// TestServiceScanWaitsForFirstDB: the first pass after scanning is turned on runs before the agents hold a DB. A
// full scan waits for the mirror's DB to be pushed instead of failing db_missing until the next pass, and is
// placed as before once the push has had tunnel.DBInstallWait to arrive.
func TestServiceScanWaitsForFirstDB(t *testing.T) {
	setup := func(t *testing.T) (*rig, <-chan Event) {
		t.Helper()
		k := storeKey(1)
		r := newRig(t, "env-a")
		r.addClassic("env-a", "agent-a", k)
		r.setDB("agent-a", time.Time{})
		r.setPolicy("env-a", Overrides{Enabled: ptr(true)})
		r.start()
		w, ev := newWaiter("env-a")
		r.svc.Submit(keyReq(k, "env-a", PriorityPeriodic, w))
		if got := testsupport.Await(t, "an offer of the DB", r.hub.offerCh); got != "agent-a" {
			t.Fatalf("offered to %q, want agent-a", got)
		}
		if n := len(r.hub.requests()); n != 0 {
			t.Fatalf("%d scans while the DB was being offered", n)
		}
		return r, ev
	}

	t.Run("the DB arrives", func(t *testing.T) {
		r, ev := setup(t)
		r.clk.Tick(t, time.Minute)
		r.setDB("agent-a", ingestDBBuilt)
		r.clk.Tick(t, DefaultTick)
		out, _ := awaitOutcome(t, ev)
		if out.State != StateScanned {
			t.Fatalf("outcome = %+v, want scanned", out)
		}
		if n, offers := len(r.hub.requests()), r.hub.offered(); n != 1 || len(offers) != 1 {
			t.Errorf("scans = %d, offers = %v; want one scan and one offer", n, offers)
		}
	})

	t.Run("the DB never arrives", func(t *testing.T) {
		r, ev := setup(t)
		r.clk.Tick(t, tunnel.DBInstallWait)
		awaitOutcome(t, ev)
		if n := len(r.hub.requests()); n != 1 {
			t.Errorf("scans = %d, want the scan placed once the install wait is over", n)
		}
	})
}

// TestServiceScanWaitsForMirrorFetch: on a fresh install the first pass runs while the mirror is still fetching its
// first DB. A full scan waits for the DB to land instead of failing db_missing until the next periodic pass, and is
// placed as before once it has waited FirstFetchWait. Found by the v0.3.0 scan check on main's :edge images.
func TestServiceScanWaitsForMirrorFetch(t *testing.T) {
	setup := func(t *testing.T) (*rig, *atomic.Bool, <-chan Event) {
		t.Helper()
		k := storeKey(1)
		r := newRig(t, "env-a")
		landed := &atomic.Bool{}
		r.svc.Mirror = func(int) (time.Time, bool) {
			if landed.Load() {
				return ingestDBBuilt, true
			}
			return time.Time{}, false
		}
		r.svc.MirrorPending = func(int) bool { return !landed.Load() }
		r.addClassic("env-a", "agent-a", k)
		r.setDB("agent-a", time.Time{})
		r.setPolicy("env-a", Overrides{Enabled: ptr(true)})
		r.start()
		w, ev := newWaiter("env-a")
		r.svc.Submit(keyReq(k, "env-a", PriorityPeriodic, w))
		r.clk.Tick(t, DefaultTick)
		r.clk.Tick(t, DefaultTick)
		if n, offers := len(r.hub.requests()), r.hub.offered(); n != 0 || len(offers) != 0 {
			t.Fatalf("scans = %d, offers = %v while the mirror fetches; want none", n, offers)
		}
		return r, landed, ev
	}

	t.Run("the DB lands", func(t *testing.T) {
		r, landed, ev := setup(t)
		landed.Store(true)
		r.clk.Tick(t, DefaultTick)
		if got := testsupport.Await(t, "an offer of the DB", r.hub.offerCh); got != "agent-a" {
			t.Fatalf("offered to %q, want agent-a", got)
		}
		r.setDB("agent-a", ingestDBBuilt)
		r.clk.Tick(t, DefaultTick)
		out, _ := awaitOutcome(t, ev)
		if out.State != StateScanned {
			t.Fatalf("outcome = %+v, want scanned", out)
		}
		if n := len(r.hub.requests()); n != 1 {
			t.Errorf("scans = %d, want one, once the DB was there", n)
		}
	})

	t.Run("the DB never lands", func(t *testing.T) {
		r, _, ev := setup(t)
		r.clk.Tick(t, FirstFetchWait)
		awaitOutcome(t, ev)
		if n, offers := len(r.hub.requests()), r.hub.offered(); n != 1 || len(offers) != 0 {
			t.Errorf("scans = %d, offers = %v; want the scan placed once FirstFetchWait is over, and no offer", n, offers)
		}
	})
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

func TestInFlightDuringScan(t *testing.T) {
	k := storeKey(1)
	r := newRig(t, "env-a")
	h := r.addClassic("env-a", "agent-a", k)
	release := r.hub.holdAgent("agent-a")
	r.start()
	set := r.svc.InFlight()

	w, ev := newWaiter("env-a")
	r.svc.Submit(keyReq(k, "env-a", PriorityPeriodic, w))
	testsupport.Await(t, "the scan to start", r.hub.started)
	if !set.Exporting("env-a", h.NodeID, h.InspectID) {
		t.Error("the image is not exporting while the hub holds its scan open")
	}
	if set.Exporting("env-a", "another-node", h.InspectID) {
		t.Error("the same image on another node reads as exporting")
	}
	close(release)
	if out, _ := awaitOutcome(t, ev); out.State != StateScanned {
		t.Fatalf("outcome = %+v", out)
	}
	if set.Exporting("env-a", h.NodeID, h.InspectID) {
		t.Error("the image still reads as exporting after the scan returned")
	}
}

func TestInFlightRematchNeverEnters(t *testing.T) {
	k := storeKey(1)
	r := newRig(t, "env-a")
	h := r.addClassic("env-a", "agent-a", k)
	ctx := testsupport.Context(t)
	in := saveInput(k, ScopeShared, storeT0, testFinding("CVE-2024-0001"))
	in.Inventory = []byte("inventory")
	if err := r.store.Save(ctx, in); err != nil {
		t.Fatal(err)
	}
	// The agent's DB is older than the mirror's by a build, but the mirror knows no newer one.
	r.svc.Mirror = func(int) (time.Time, bool) { return time.Time{}, false }
	release := r.hub.holdAgent("agent-a")
	r.start()

	w, ev := newWaiter("env-a")
	r.svc.Submit(Request{Target: Target{Key: &k}, Scope: ScopeShared, EnvID: "env-a", Priority: PriorityRematch, Mode: ModeRematch, Waiter: w})
	c := testsupport.Await(t, "the rematch to start", r.hub.started)
	if c.Call.Request.Mode != scanwire.ModeRematch || c.Call.Request.Image != "" {
		t.Fatalf("request = %+v, want a rematch with no image", c.Call.Request)
	}
	if r.svc.InFlight().Exporting("env-a", h.NodeID, h.InspectID) {
		t.Error("a rematch exports nothing, yet the image reads as exporting")
	}
	close(release)
	awaitOutcome(t, ev)
}

func TestImageGoneBenign(t *testing.T) {
	t.Run("another holder takes it without an attempt", func(t *testing.T) {
		k := storeKey(1)
		r := twoAgents(t, k)
		r.hub.script("agent-a", answer(errOutcome(scanwire.ErrImageGone), nil))
		r.start()
		w, ev := newWaiter("env-a")
		r.svc.Submit(keyReq(k, "env-a", PriorityPeriodic, w))
		out, _ := awaitOutcome(t, ev)
		if out.State != StateScanned || !out.Stored {
			t.Fatalf("outcome = %+v, want a stored scan from the other holder", out)
		}
		if got := agentsOf(r.hub.requests()); !slices.Equal(got, []string{"agent-a", "agent-b"}) {
			t.Errorf("agents asked = %v, want agent-a and then agent-b", got)
		}
		if res, ok, _ := r.store.ResultFor(testsupport.Context(t), k, ScopeShared); !ok || res.Attempts != 0 || res.LastError != "" {
			t.Errorf("header = %+v, want no attempt and no error recorded", res)
		}
	})

	t.Run("with no other holder it ends skipped and stores nothing", func(t *testing.T) {
		k := storeKey(1)
		r := newRig(t, "env-a")
		r.addClassic("env-a", "agent-a", k)
		r.hub.script("agent-a", answer(errOutcome(scanwire.ErrImageGone), nil))
		r.start()
		w, ev := newWaiter("env-a")
		r.svc.Submit(keyReq(k, "env-a", PriorityPeriodic, w))
		out, _ := awaitOutcome(t, ev)
		if out.State != StateSkipped || out.Detail != "image removed" || out.Stored {
			t.Fatalf("outcome = %+v, want skipped with the message %q", out, "image removed")
		}
		if res, ok, _ := r.store.ResultFor(testsupport.Context(t), k, ScopeShared); ok {
			t.Errorf("an image that was removed left a header: %+v", res)
		}
		if n := len(r.hub.requests()); n != 1 {
			t.Errorf("%d requests, want 1", n)
		}
	})
}

func TestServiceCancelEnv(t *testing.T) {
	k1, k2 := storeKey(1), storeKey(2)
	r := newRig(t, "env-a", "env-b")
	r.addClassic("env-a", "agent-a", k1)
	r.addClassic("env-a", "agent-a", k2)
	release := r.hub.holdAgent("agent-a")
	r.start()

	// The running item has a waiter from each environment; the queued one only from env-a.
	runA, evRunA := newWaiter("env-a")
	runB, evRunB := newWaiter("env-b")
	r.svc.Submit(keyReq(k1, "env-a", PriorityPeriodic, runA))
	testsupport.Await(t, "the first scan to start", r.hub.started)
	r.svc.Submit(keyReq(k1, "env-b", PriorityPeriodic, runB))
	queued, evQueued := newWaiter("env-a")
	r.svc.Submit(keyReq(k2, "env-a", PriorityPeriodic, queued))

	if n := r.svc.CancelEnv("env-a"); n != 2 {
		t.Fatalf("CancelEnv removed %d waiters, want 2 (env-a's waiter on the running item and the one on the queued item)", n)
	}
	if out, _ := awaitOutcome(t, evQueued); out.State != StateCancelled {
		t.Errorf("the queued item's waiter got %+v, want cancelled", out)
	}
	if out, _ := awaitOutcome(t, evRunA); out.State != StateCancelled {
		t.Errorf("the running item's env-a waiter got %+v, want cancelled", out)
	}
	if live := r.svc.Live("env-a"); len(live) != 1 || live[0].State != ViewScanning {
		t.Errorf("Live(env-a) = %+v, want only the scan that is running", live)
	}

	// The scan that was running finishes and is stored; the other environment's waiter hears of it.
	close(release)
	out, _ := awaitOutcome(t, evRunB)
	if out.State != StateScanned || !out.Stored {
		t.Fatalf("env-b's waiter got %+v, want the stored scan", out)
	}
	ctx := testsupport.Context(t)
	if _, ok, _ := r.store.ResultFor(ctx, k1, ScopeShared); !ok {
		t.Error("the running scan was not stored")
	}
	if _, ok, _ := r.store.ResultFor(ctx, k2, ScopeShared); ok {
		t.Error("a cancelled item was scanned")
	}
	if n := len(r.hub.requests()); n != 1 {
		t.Errorf("%d scans, want only the one that was running", n)
	}
}

// keysOf returns the digests of keys, sorted.
func keysOf(keys []Key) []string {
	var out []string
	for _, k := range keys {
		out = append(out, k.Digest)
	}
	slices.Sort(out)
	return out
}

func TestServiceHintGroupSameInspectID(t *testing.T) {
	k := storeKey(1)
	r := newRig(t, "env-a")
	const inspect = "sha256:00000000000000000000000000000000000000000000000000000000000000a1"
	var holders []Holder
	for _, agent := range []string{"agent-a", "agent-b", "agent-c", "agent-d"} {
		holders = append(holders, r.addHint("env-a", agent, inspect, "layer-1", k))
	}
	r.start()

	w, ev := newWaiter("env-a")
	r.svc.Submit(hintReq(holders[0], "env-a", PriorityPeriodic, w))
	out, _ := awaitOutcome(t, ev)
	if out.State != StateScanned || !out.Stored || !slices.Equal(out.Keys, []Key{k}) || out.Key == nil || *out.Key != k {
		t.Fatalf("outcome = %+v, want one stored key %v", out, k)
	}
	if n := len(r.hub.requests()); n != 1 {
		t.Fatalf("%d requests for four holders of one inspect ID, want exactly 1", n)
	}
	ctx := testsupport.Context(t)
	for _, h := range holders {
		got, ok, err := r.svc.ResolveHolder(ctx, "env-a", h)
		if err != nil || !ok || got != k {
			t.Errorf("holder on %s resolves to %v, %v, %v; want %v through the one alias", h.AgentID, got, ok, err, k)
		}
	}
	if live := r.svc.Live("env-a"); len(live) != 0 {
		t.Errorf("Live = %+v, want nothing left", live)
	}
}

func TestServiceHintGroupSameLayersDifferentConfig(t *testing.T) {
	kA, kB := storeKey(10), storeKey(11)
	const inspectA = "sha256:00000000000000000000000000000000000000000000000000000000000000a1"
	const inspectB = "sha256:00000000000000000000000000000000000000000000000000000000000000b2"
	r := newRig(t, "env-a")
	hA := r.addHint("env-a", "agent-a", inspectA, "same-layers", kA)
	hB := r.addHint("env-a", "agent-b", inspectB, "same-layers", kB)
	if hA.Hint != hB.Hint {
		t.Fatal("the two holders must share a hint")
	}
	// When the second request starts, the first one's result must already be ingested: its alias is stored.
	var first atomic.Pointer[hubCall]
	r.hub.onCall = func(c hubCall) {
		if first.CompareAndSwap(nil, &c) {
			return
		}
		prev := first.Load().Call.Request.Image
		if _, ok, err := r.store.ResolveAlias(context.Background(), "env-a", prev, "linux/amd64"); err != nil || !ok {
			t.Errorf("the second export started before the first one's result was ingested (alias of %s: %v, %v)", prev, ok, err)
		}
	}
	r.start()

	w, ev := newWaiter("env-a")
	r.svc.Submit(hintReq(hA, "env-a", PriorityPeriodic, w))
	out, _ := awaitOutcome(t, ev)
	if out.State != StateScanned || !out.Stored || !slices.Equal(keysOf(out.Keys), keysOf([]Key{kA, kB})) {
		t.Fatalf("outcome = %+v, want both keys %v", out, keysOf([]Key{kA, kB}))
	}
	if out.Key == nil || *out.Key != out.Keys[len(out.Keys)-1] {
		t.Errorf("Key = %v, want the last key stored, %v", out.Key, out.Keys[len(out.Keys)-1])
	}
	if n := len(r.hub.requests()); n != 2 {
		t.Errorf("%d requests, want one for each inspect ID", n)
	}
	if p := r.hub.peakActive(); p != 1 {
		t.Errorf("%d exports at once for one item, want 1", p)
	}
	ctx := testsupport.Context(t)
	for inspect, want := range map[string]Key{inspectA: kA, inspectB: kB} {
		if got, ok, err := r.store.ResolveAlias(ctx, "env-a", inspect, "linux/amd64"); err != nil || !ok || got != want {
			t.Errorf("alias of %s = %v, %v, %v; want %v", inspect, got, ok, err, want)
		}
		if res, ok, _ := r.store.ResultFor(ctx, want, ScopeShared); !ok || res.Status != StatusScanned {
			t.Errorf("no stored result for %v", want)
		}
	}
}

func TestServiceHintGroupUnknownStoreKind(t *testing.T) {
	c := storeKey(20) // the inspect ID of the holder is in fact this config digest
	mk := func(r *rig) Holder {
		h := Holder{
			EnvID: "env-a", AgentID: "agent-u", NodeID: "agent-u", Role: "worker", Connected: true, StoreKind: StoreKindUnknown,
			InspectID: c.Digest, Platform: c.Platform, Hint: HintOf(c.Platform, []string{"layer-u"}),
		}
		r.holders.set("env-a", append(r.holdersOf("env-a"), h)...)
		r.addAgent("agent-u", 1)
		r.hub.mu.Lock()
		r.hub.images[c.Digest] = c
		r.hub.mu.Unlock()
		return h
	}

	t.Run("with no alias it is not classic and gets its own export", func(t *testing.T) {
		r := newRig(t, "env-a")
		h := mk(r)
		if _, ok, err := r.svc.ResolveHolder(testsupport.Context(t), "env-a", h); err != nil || ok {
			t.Fatalf("ResolveHolder = %v, %v; want unknown", ok, err)
		}
		r.start()
		w, ev := newWaiter("env-a")
		r.svc.Submit(hintReq(h, "env-a", PriorityPeriodic, w))
		out, _ := awaitOutcome(t, ev)
		if out.State != StateScanned || !slices.Equal(out.Keys, []Key{c}) {
			t.Fatalf("outcome = %+v, want the key %v from its own export", out, c)
		}
		if calls := r.hub.requests(); len(calls) != 1 || calls[0].Call.Request.Image != c.Digest {
			t.Errorf("requests = %+v, want one for the holder's inspect ID", calls)
		}
	})

	t.Run("an alias from a classic holder of the same ID resolves it with no request", func(t *testing.T) {
		r := newRig(t, "env-a")
		classic := r.addClassic("env-a", "agent-c", c)
		h := mk(r)
		r.start()
		w1, ev1 := newWaiter("env-a")
		r.svc.Submit(keyReq(c, "env-a", PriorityPeriodic, w1))
		if out, _ := awaitOutcome(t, ev1); out.State != StateScanned {
			t.Fatalf("outcome = %+v", out)
		}
		if got := agentsOf(r.hub.requests()); len(got) != 1 || got[0] == "agent-u" {
			t.Fatalf("agents asked = %v; the classic holder should have been the one", got)
		}
		_ = classic

		got, ok, err := r.svc.ResolveHolder(testsupport.Context(t), "env-a", h)
		if err != nil || !ok || got != c {
			t.Fatalf("ResolveHolder = %v, %v, %v; want %v through the alias", got, ok, err, c)
		}
		w2, ev2 := newWaiter("env-a")
		r.svc.Submit(hintReq(h, "env-a", PriorityPeriodic, w2))
		out, _ := awaitOutcome(t, ev2)
		if out.Stored || out.State == StateFailed || out.State == StateUnscannable {
			t.Errorf("outcome = %+v, want the holder settled without a scan or a failure", out)
		}
		if n := len(r.hub.requests()); n != 1 {
			t.Errorf("%d requests, want the one only: the alias resolves the holder", n)
		}
	})
}

func TestServiceHintGroupFailure(t *testing.T) {
	kA, kB := storeKey(30), storeKey(31)
	const inspectA = "sha256:00000000000000000000000000000000000000000000000000000000000000a1"
	const inspectB = "sha256:00000000000000000000000000000000000000000000000000000000000000b2"
	r := newRig(t, "env-a")
	hA := r.addHint("env-a", "agent-a", inspectA, "same-layers", kA)
	r.addHint("env-a", "agent-b", inspectB, "same-layers", kB)
	// Whichever holder is exported first fails.
	r.hub.script("agent-a", answer(errOutcome(scanwire.ErrTooLarge), nil))
	r.hub.script("agent-b", answer(errOutcome(scanwire.ErrTooLarge), nil))
	r.start()

	w, ev := newWaiter("env-a")
	r.svc.Submit(hintReq(hA, "env-a", PriorityPeriodic, w))
	out, _ := awaitOutcome(t, ev)
	if out.State != StateFailed || out.Code != scanwire.ErrTooLarge || out.Stored {
		t.Fatalf("outcome = %+v, want failed too_large", out)
	}
	calls := r.hub.requests()
	if len(calls) != 1 {
		t.Fatalf("%d requests, want 1: the other inspect ID is planned by the next pass, not retried now", len(calls))
	}
	failed := calls[0].Call.Request.Image
	other := inspectA
	if failed == inspectA {
		other = inspectB
	}
	ctx := testsupport.Context(t)
	f, ok, err := r.store.FailureFor(ctx, ScopeShared, failed, "linux/amd64")
	if err != nil || !ok || f.Code != scanwire.ErrTooLarge {
		t.Errorf("failure row of the exported ID = %+v, %v, %v; want too_large", f, ok, err)
	}
	if f, ok, _ := r.store.FailureFor(ctx, ScopeShared, other, "linux/amd64"); ok {
		t.Errorf("the group's other inspect ID was marked failed: %+v", f)
	}
}

// TestServiceHintPlatformCheckReachesIngest goes through execute and not only Ingest: the engine API of the holder
// that exports reaches the job, so a report for another platform than the one requested is refused on an engine that
// honours a platform on save (D-05) and accepted on an older one (review CR-02).
func TestServiceHintPlatformCheckReachesIngest(t *testing.T) {
	reported := Key{Digest: storeKey(1).Digest, Platform: "linux/arm64"}
	for _, c := range []struct {
		name, api string
		refused   bool
	}{
		{"1.48 holds the platform requested", "1.48", true},
		{"a later engine holds it too", "1.52", true},
		{"an older engine reports whatever it exported", "1.47", false},
		{"an engine of unknown version is an old one", "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, "env-a")
			h := hintHolder("env-a", "agent-a", "sha256:00000000000000000000000000000000000000000000000000000000000000a1", "layer-1")
			h.EngineAPI = c.api
			r.holders.set("env-a", h)
			r.addAgent("agent-a", 1)
			// The holder lists linux/amd64; the agent's export reports linux/arm64.
			r.hub.images[h.InspectID] = reported
			r.start()

			w, ev := newWaiter("env-a")
			r.svc.Submit(hintReq(h, "env-a", PriorityPeriodic, w))
			out, _ := awaitOutcome(t, ev)
			_, stored, err := r.store.ResultFor(testsupport.Context(t), reported, ScopeShared)
			if err != nil {
				t.Fatal(err)
			}
			if c.refused && (out.State != StateFailed || out.Code != CodeBadReport || stored) {
				t.Errorf("outcome = %+v, stored = %v; want a bad_report refusal and nothing stored", out, stored)
			}
			if !c.refused && (out.State != StateScanned || !stored) {
				t.Errorf("outcome = %+v, stored = %v; want the reported platform stored", out, stored)
			}
		})
	}
}

// seedRematchable stores a scanned result of k with an inventory, matched against a DB older than the mirror's.
func seedRematchable(t *testing.T, r *rig, k Key, mutate ...func(*SaveInput)) {
	t.Helper()
	in := saveInput(k, ScopeShared, storeT0, testFinding("CVE-OLD"))
	in.DBBuiltAt = ingestDBBuilt.Add(-6 * time.Hour)
	in.Inventory = []byte("inventory")
	for _, m := range mutate {
		m(&in)
	}
	if err := r.store.Save(testsupport.Context(t), in); err != nil {
		t.Fatal(err)
	}
}

// TestServiceForcedScanJoiningARunningRematch: a forced full scan that arrives while a re-match of the key is on an
// agent is not answered with the re-match's outcome: it runs as a scan once the re-match ends (D-11, D-03a; review
// CR-01, AP-01).
func TestServiceForcedScanJoiningARunningRematch(t *testing.T) {
	k := storeKey(1)
	r := newRig(t, "env-a")
	h := r.addClassic("env-a", "agent-a", k)
	r.setPolicy("env-a", Overrides{Enabled: ptr(true)})
	seedRematchable(t, r, k)
	release := r.hub.holdAgent("agent-a")
	r.start()

	rw, rev := newWaiter("env-a")
	r.svc.Submit(Request{Target: Target{Key: &k}, Scope: ScopeShared, EnvID: "env-a", Priority: PriorityRematch, Mode: ModeRematch, Waiter: rw})
	if c := testsupport.Await(t, "the re-match to start", r.hub.started); c.Call.Request.Mode != scanwire.ModeRematch {
		t.Fatalf("the first request is %+v, want the re-match", c.Call.Request)
	}
	fw, fev := newWaiter("env-a")
	r.svc.Submit(Request{Target: Target{Key: &k}, Scope: ScopeShared, EnvID: "env-a", Priority: PriorityOnDemand, Mode: ModeScan, Force: true, Waiter: fw})
	close(release)

	if out, _ := awaitOutcome(t, rev); out.State != StateScanned {
		t.Errorf("the re-match's waiter got %+v", out)
	}
	if out, _ := awaitOutcome(t, fev); out.State != StateScanned || !out.Stored {
		t.Fatalf("the forced scan's waiter got %+v, want its own stored scan", out)
	}
	calls := r.hub.requests()
	if len(calls) != 2 || calls[0].Call.Request.Mode != scanwire.ModeRematch || calls[1].Call.Request.Mode == scanwire.ModeRematch || calls[1].Call.Request.Image != h.InspectID {
		t.Fatalf("the hub saw %+v, want the re-match and then a full export of the image", calls)
	}
	res, _, err := r.store.ResultFor(testsupport.Context(t), k, ScopeShared)
	if err != nil || res.Via != ViaScan {
		t.Errorf("result = via %q, %v; want the full scan to have the last word", res.Via, err)
	}
}

// TestServiceRematchOfARevokedResult: a re-match that reaches the service for a result whose source was revoked
// sends no inventory to any agent, stores nothing and asks for the full scan the revocation needs (D-11.3; review
// CR-01, AP-01).
func TestServiceRematchOfARevokedResult(t *testing.T) {
	k := storeKey(1)
	r := newRig(t, "env-a")
	h := r.addClassic("env-a", "agent-a", k)
	r.setPolicy("env-a", Overrides{Enabled: ptr(true)})
	seedRematchable(t, r, k, func(in *SaveInput) { in.Source.AgentID = "agent-x" })
	ctx := testsupport.Context(t)
	if _, err := r.store.MarkSourceRevoked(ctx, []string{"agent-x"}); err != nil {
		t.Fatal(err)
	}
	r.start()

	w, ev := newWaiter("env-a")
	r.svc.Submit(Request{Target: Target{Key: &k}, Scope: ScopeShared, EnvID: "env-a", Priority: PriorityRematch, Mode: ModeRematch, Waiter: w})
	out, _ := awaitOutcome(t, ev)
	if out.State != StateSkipped || out.Code != ReasonRematchUnsupported {
		t.Fatalf("outcome = %+v, want the re-match skipped, so the caller falls back to a full scan", out)
	}
	if n := len(r.hub.requests()); n != 0 {
		t.Errorf("the hub saw %d requests, want the stored inventory sent nowhere", n)
	}

	// The full scan the fallback asks for replaces the result and ends the revocation.
	fw, fev := newWaiter("env-a")
	r.svc.Submit(Request{Target: Target{Key: &k}, Scope: ScopeShared, EnvID: "env-a", Priority: PriorityPeriodic, Mode: ModeScan, Waiter: fw})
	if out, _ := awaitOutcome(t, fev); out.State != StateScanned {
		t.Fatalf("the full scan ended %+v", out)
	}
	res, _, err := r.store.ResultFor(ctx, k, ScopeShared)
	if err != nil || res.SourceRevoked || res.Via != ViaScan || res.Source.AgentID != h.AgentID {
		t.Errorf("result = %+v, %v; want the mark cleared by the full scan on agent-a", res, err)
	}
}

// TestServiceRematchWithNoHolderMarksStaleDB: D-10 says a result with no capable holder stays as it is, marked
// stale_db, until one exists, whatever the planner's reason is. Only a re-match no agent speaks is left unmarked,
// for the full scan that replaces the result (review WR-01).
func TestServiceRematchWithNoHolderMarksStaleDB(t *testing.T) {
	for _, c := range []struct {
		name   string
		setup  func(r *rig, k Key)
		reason string
		stale  bool
	}{
		{"no live holder", func(*rig, Key) {}, ReasonNoCapableHolder, true},
		{"the host turned scanning off", func(r *rig, k Key) {
			r.addClassic("env-a", "agent-a", k)
			r.hub.mu.Lock()
			v := r.hub.views["agent-a"]
			v.Facts.State = wire.ScanStateDisabledByHost
			r.hub.views["agent-a"] = v
			r.hub.mu.Unlock()
		}, ReasonDisabledByHost, true},
		{"only the local socket holds it", func(r *rig, k Key) {
			h := classicHolder("env-a", "", k)
			h.AgentID, h.Local = "", true
			r.holders.set("env-a", h)
		}, ReasonLocalSocketOnly, true},
		{"the agents predate the re-match", func(r *rig, k Key) {
			r.addClassic("env-a", "agent-a", k)
			r.hub.mu.Lock()
			v := r.hub.views["agent-a"]
			v.Facts.V = 1
			r.hub.views["agent-a"] = v
			r.hub.mu.Unlock()
		}, ReasonRematchUnsupported, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			k := storeKey(1)
			r := newRig(t, "env-a")
			c.setup(r, k)
			r.setPolicy("env-a", Overrides{Enabled: ptr(true)})
			seedRematchable(t, r, k)
			r.start()

			w, ev := newWaiter("env-a")
			r.svc.Submit(Request{Target: Target{Key: &k}, Scope: ScopeShared, EnvID: "env-a", Priority: PriorityRematch, Mode: ModeRematch, Waiter: w})
			out, _ := awaitOutcome(t, ev)
			if out.State != StateSkipped || out.Code != c.reason {
				t.Fatalf("outcome = %+v, want the re-match skipped with %s", out, c.reason)
			}
			res, ok, err := r.store.ResultFor(testsupport.Context(t), k, ScopeShared)
			if err != nil || !ok || res.Status != StatusScanned || res.StaleDB != c.stale {
				t.Errorf("result = %+v, %v, %v; want it scanned with stale_db %v", res, ok, err, c.stale)
			}
		})
	}
}

// TestServiceRematchFailureLeavesTheResultAlone: a re-match that fails records no backoff on the scanned result, so
// the periodic pass is not held off the full scan that D-11 relies on (review WR-05).
func TestServiceRematchFailureLeavesTheResultAlone(t *testing.T) {
	for _, code := range []string{scanwire.ErrTimeout, scanwire.ErrScannerError, scanwire.ErrResourceLimit} {
		t.Run(code, func(t *testing.T) {
			k := storeKey(1)
			r := newRig(t, "env-a")
			r.addClassic("env-a", "agent-a", k)
			r.setPolicy("env-a", Overrides{Enabled: ptr(true)})
			seedRematchable(t, r, k)
			r.hub.script("agent-a", answer(errOutcome(code), nil))
			r.start()

			w, ev := newWaiter("env-a")
			r.svc.Submit(Request{Target: Target{Key: &k}, Scope: ScopeShared, EnvID: "env-a", Priority: PriorityRematch, Mode: ModeRematch, Waiter: w})
			out, _ := awaitOutcome(t, ev)
			if out.State != StateFailed || out.Code != code {
				t.Fatalf("outcome = %+v, want the re-match failed with %s", out, code)
			}
			res, ok, err := r.store.ResultFor(testsupport.Context(t), k, ScopeShared)
			if err != nil || !ok {
				t.Fatalf("ResultFor = %v, %v", ok, err)
			}
			if res.Status != StatusScanned || res.LastError != "" || res.Attempts != 0 || !res.NextAttemptAt.IsZero() || !res.LastAttemptAt.Equal(storeT0) {
				t.Errorf("header = status %q error %q attempts %d next %v last %v; want the scanned result with no backoff", res.Status, res.LastError, res.Attempts, res.NextAttemptAt, res.LastAttemptAt)
			}
		})
	}
}

// TestServiceBadReportIsBackedOff: a report the server refuses is not exported and audited again at every pass: the
// refusal is recorded as a content-bound failure, 24 hours and then doubling, and a later pass finds it not due
// (D-15; review WR-03).
func TestServiceBadReportIsBackedOff(t *testing.T) {
	k, other := storeKey(1), storeKey(2)
	r := newRig(t, "env-a")
	r.addClassic("env-a", "agent-a", k)
	r.hub.script("agent-a", answer(okOutcome(other), nil), answer(okOutcome(other), nil))
	r.start()
	ctx := testsupport.Context(t)

	for attempt, wait := range []time.Duration{24 * time.Hour, 48 * time.Hour} {
		w, ev := newWaiter("env-a")
		r.svc.Submit(keyReq(k, "env-a", PriorityOnDemand, w))
		if out, _ := awaitOutcome(t, ev); out.State != StateFailed || out.Code != CodeBadReport {
			t.Fatalf("attempt %d: outcome = %+v, want a bad_report refusal", attempt+1, out)
		}
		res, ok, err := r.store.ResultFor(ctx, k, ScopeShared)
		if err != nil || !ok || res.LastError != CodeBadReport || res.Attempts != attempt+1 || !res.NextAttemptAt.Equal(storeT0.Add(wait)) {
			t.Fatalf("attempt %d: header = %+v, %v, %v; want bad_report, attempts %d, next %v", attempt+1, res, ok, err, attempt+1, wait)
		}
		due := Due(DueInput{
			Code: res.LastError, Attempts: res.Attempts, NextAttempt: res.NextAttemptAt, ScannerVersion: res.BackoffScannerVersion,
			Limits: res.BackoffLimits, CurrentScannerVersion: res.BackoffScannerVersion, CurrentLimits: res.BackoffLimits, Now: storeT0,
		})
		if due {
			t.Errorf("attempt %d: a pass at once finds the refused key due again", attempt+1)
		}
	}
}

// TestServiceWrongAliasHeals: an alias that names the wrong digest sends the holder to a refusal; the refusal deletes
// the alias, and the next pass plans the holder from its hint and learns the right key (review WR-04).
func TestServiceWrongAliasHeals(t *testing.T) {
	right, wrong := storeKey(1), storeKey(2)
	r := newRig(t, "env-a")
	h := r.addHint("env-a", "agent-a", "sha256:00000000000000000000000000000000000000000000000000000000000000a1", "layer-1", right)
	ctx := testsupport.Context(t)
	in := saveInput(wrong, ScopeShared, storeT0)
	in.Aliases = []Alias{{Scope: ScopeShared, InspectID: h.InspectID, Platform: h.Platform}}
	if err := r.store.Save(ctx, in); err != nil {
		t.Fatal(err)
	}
	r.start()

	// The holder resolves to the wrong key, so a scan of that key goes to it and is refused.
	w, ev := newWaiter("env-a")
	r.svc.Submit(keyReq(wrong, "env-a", PriorityOnDemand, w))
	if out, _ := awaitOutcome(t, ev); out.State != StateFailed || out.Code != CodeBadReport {
		t.Fatalf("outcome = %+v, want the report refused", out)
	}
	if k, ok, err := r.store.ResolveAlias(ctx, "env-a", h.InspectID, h.Platform); err != nil || ok {
		t.Fatalf("the alias still resolves to %v, %v, %v after the refusal", k, ok, err)
	}

	// The holder is a hint item again, and the next scan learns the right key.
	w, ev = newWaiter("env-a")
	r.svc.Submit(hintReq(h, "env-a", PriorityPeriodic, w))
	if out, _ := awaitOutcome(t, ev); out.State != StateScanned || !slices.Equal(out.Keys, []Key{right}) {
		t.Fatalf("outcome = %+v, want the right key stored", out)
	}
	if k, ok, err := r.store.ResolveAlias(ctx, "env-a", h.InspectID, h.Platform); err != nil || !ok || k != right {
		t.Errorf("alias = %v, %v, %v; want it to name %v", k, ok, err, right)
	}
}

// TestServiceRevokedWhileScanning: a scan that was on an agent when it was revoked is not stored as that agent's
// result: it is retried on another holder (review WR-07).
func TestServiceRevokedWhileScanning(t *testing.T) {
	k := storeKey(1)
	r := newRig(t, "env-a")
	r.addClassic("env-a", "agent-a", k)
	r.addClassic("env-a", "agent-b", k)
	// Whichever agent is picked first is revoked while its scan runs.
	var first atomic.Pointer[string]
	r.hub.onCall = func(c hubCall) {
		if first.CompareAndSwap(nil, &c.Agent) {
			r.svc.NoteRevoked(c.Agent)
		}
	}
	r.start()

	w, ev := newWaiter("env-a")
	r.svc.Submit(keyReq(k, "env-a", PriorityPeriodic, w))
	if out, _ := awaitOutcome(t, ev); out.State != StateScanned || !out.Stored {
		t.Fatalf("outcome = %+v, want a stored scan from the other agent", out)
	}
	revoked := *first.Load()
	res, _, err := r.store.ResultFor(testsupport.Context(t), k, ScopeShared)
	if err != nil || res.SourceRevoked || res.Source.AgentID == revoked || res.Source.AgentID == "" {
		t.Errorf("result = revoked %v source %q, %v; want it stored from the agent that was not revoked (not %q)", res.SourceRevoked, res.Source.AgentID, err, revoked)
	}
	if n := len(r.hub.requests()); n != 2 {
		t.Errorf("the hub saw %d scans, want 2", n)
	}
}

// TestServiceRevokedWhileIngesting: an agent revoked after the check but before its result is stored (so the revoke's
// marking may already have run) has its result marked, and the key is scanned again on another holder (review WR-07).
func TestServiceRevokedWhileIngesting(t *testing.T) {
	k := storeKey(1)
	r := newRig(t, "env-a")
	r.addClassic("env-a", "agent-a", k)
	r.addClassic("env-a", "agent-b", k)
	// Whichever agent is picked first is the one revoked; the other one's scan is held until the test lets it go.
	var first atomic.Pointer[string]
	var release chan struct{}
	r.hub.onCall = func(c hubCall) {
		if !first.CompareAndSwap(nil, &c.Agent) {
			return
		}
		other := "agent-a"
		if c.Agent == other {
			other = "agent-b"
		}
		release = r.hub.holdAgent(other)
	}
	// The revoke lands while the report is being stored: Ingest reads the clock then.
	var noted atomic.Bool
	r.svc.Ingest.Now = func() time.Time {
		if f := first.Load(); f != nil && noted.CompareAndSwap(false, true) {
			r.svc.NoteRevoked(*f)
			// The holders now say the agent is revoked, as the environment's inputs do after a revoke.
			hs := r.holdersOf("env-a")
			for i := range hs {
				hs[i].Revoked = hs[i].Revoked || hs[i].AgentID == *f
			}
			r.holders.set("env-a", hs...)
		}
		return r.clk.Now()
	}
	r.start()

	w, ev := newWaiter("env-a")
	r.svc.Submit(keyReq(k, "env-a", PriorityPeriodic, w))
	if out, _ := awaitOutcome(t, ev); out.State != StateScanned || !out.Stored {
		t.Fatalf("outcome = %+v, want the report stored", out)
	}
	revokedAgent := *first.Load()
	ctx := testsupport.Context(t)
	res, _, err := r.store.ResultFor(ctx, k, ScopeShared)
	if err != nil || !res.SourceRevoked || res.Source.AgentID != revokedAgent {
		t.Fatalf("result = revoked %v source %q, %v; want %q's result marked", res.SourceRevoked, res.Source.AgentID, err, revokedAgent)
	}

	// The forced scan on the other agent is under way. A request that joins it gets its outcome.
	testsupport.Await(t, "the first scan's start", r.hub.started)
	second := testsupport.Await(t, "the scan on the other agent", r.hub.started)
	if second.Agent == revokedAgent {
		t.Fatalf("the key was scanned again on the revoked agent %s", revokedAgent)
	}
	jw, jev := newWaiter("env-a")
	r.svc.Submit(keyReq(k, "env-a", PriorityPeriodic, jw))
	close(release)
	if out, _ := awaitOutcome(t, jev); out.State != StateScanned {
		t.Fatalf("the second scan ended %+v", out)
	}
	res, _, err = r.store.ResultFor(ctx, k, ScopeShared)
	if err != nil || res.SourceRevoked || res.Source.AgentID != second.Agent {
		t.Errorf("result = revoked %v source %q, %v; want %q's full scan to have replaced it", res.SourceRevoked, res.Source.AgentID, err, second.Agent)
	}
}

// TestServiceRematchRefusesACorruptInventory: a stored inventory that no longer matches its checksum is not sent to an
// agent; the re-match is skipped for the full scan that replaces it (review IN-03).
func TestServiceRematchRefusesACorruptInventory(t *testing.T) {
	k := storeKey(1)
	r := newRig(t, "env-a")
	r.addClassic("env-a", "agent-a", k)
	r.setPolicy("env-a", Overrides{Enabled: ptr(true)})
	seedRematchable(t, r, k)
	if _, err := r.store.St.Write.Exec(`UPDATE vuln_inventories SET gz = x'00ff00'`); err != nil {
		t.Fatal(err)
	}
	r.start()

	w, ev := newWaiter("env-a")
	r.svc.Submit(Request{Target: Target{Key: &k}, Scope: ScopeShared, EnvID: "env-a", Priority: PriorityRematch, Mode: ModeRematch, Waiter: w})
	out, _ := awaitOutcome(t, ev)
	if out.State != StateSkipped || out.Code != ReasonRematchUnsupported {
		t.Fatalf("outcome = %+v, want the re-match skipped as unsupported, so the caller falls back to a full scan", out)
	}
	if n := len(r.hub.requests()); n != 0 {
		t.Errorf("the hub saw %d requests, want the corrupt inventory sent nowhere", n)
	}
}

// TestServiceOnStoredAfterIngest: a scan whose report is stored calls OnStored once with the key and scope (D-16); a
// refused report and a re-match against an older DB, which store nothing, do not.
func TestServiceOnStoredAfterIngest(t *testing.T) {
	type stored struct {
		k     Key
		scope Scope
	}
	run := func(t *testing.T, setup func(r *rig, k Key) Request, script func(r *rig, k Key)) (string, []stored) {
		t.Helper()
		k := storeKey(1)
		r := newRig(t, "env-a")
		r.addClassic("env-a", "agent-a", k)
		r.setPolicy("env-a", Overrides{Enabled: ptr(true)})
		req := setup(r, k)
		script(r, k)
		var mu sync.Mutex
		var got []stored
		r.svc.OnStored = func(k Key, scope Scope) {
			mu.Lock()
			defer mu.Unlock()
			got = append(got, stored{k, scope})
		}
		r.start()
		w, ev := newWaiter("env-a")
		req.Waiter = w
		r.svc.Submit(req)
		out, _ := awaitOutcome(t, ev)
		r.stop()
		mu.Lock()
		defer mu.Unlock()
		return out.State, slices.Clone(got)
	}

	t.Run("a stored scan", func(t *testing.T) {
		state, got := run(t,
			func(r *rig, k Key) Request { return keyReq(k, "env-a", PriorityOnDemand, Waiter{}) },
			func(r *rig, k Key) { r.hub.script("agent-a", answer(okOutcome(k), nil)) })
		if state != StateScanned || !slices.Equal(got, []stored{{storeKey(1), ScopeShared}}) {
			t.Fatalf("state %v, OnStored calls %+v; want one call with the key and the shared scope", state, got)
		}
	})
	t.Run("a refused report", func(t *testing.T) {
		state, got := run(t,
			func(r *rig, k Key) Request { return keyReq(k, "env-a", PriorityOnDemand, Waiter{}) },
			func(r *rig, k Key) { r.hub.script("agent-a", answer(okOutcome(storeKey(2)), nil)) })
		if state != StateFailed || len(got) != 0 {
			t.Fatalf("state %v, OnStored calls %+v; want a refusal and no call", state, got)
		}
	})
	t.Run("a stale-DB re-match", func(t *testing.T) {
		state, got := run(t,
			func(r *rig, k Key) Request {
				seedRematchable(t, r, k, func(in *SaveInput) { in.DBBuiltAt = ingestDBBuilt.Add(time.Hour) })
				return Request{Target: Target{Key: &k}, Scope: ScopeShared, EnvID: "env-a", Priority: PriorityRematch, Mode: ModeRematch}
			},
			func(r *rig, k Key) { r.hub.script("agent-a", answer(okOutcome(k), nil)) })
		if state != StateSkipped || len(got) != 0 {
			t.Fatalf("state %v, OnStored calls %+v; want the re-match skipped and no call", state, got)
		}
	})
}
