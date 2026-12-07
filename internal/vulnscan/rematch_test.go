// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"bytes"
	"context"
	"slices"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/proto/scanwire"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// rematchFix is a Rematch over a rig, on a clock of its own: the rig's clock also times the dispatcher, and a
// test that moves the scheduler's must not race the service's timers.
type rematchFix struct {
	*rig
	rm    *Rematch
	clk   *testClock
	ended chan struct{}
}

// newRematchFix builds the fixture with the environments named. Rand picks the offset inside each slot: it
// is half a slot, so no start is at the instant of the promotion. The service is running; the scheduler is started by run.
func newRematchFix(t *testing.T, envs ...string) *rematchFix {
	t.Helper()
	r := newRig(t, envs...)
	f := &rematchFix{rig: r, clk: newTestClock(storeT0), ended: make(chan struct{}, 64)}
	f.rm = &Rematch{
		Service: r.svc, Store: r.store, Policy: r.cache, Clock: f.clk,
		Rand:  func(n int64) int64 { return n / 2 },
		Ended: func() { f.ended <- struct{}{} },
	}
	r.start()
	return f
}

// run starts the scheduler until the test ends.
func (f *rematchFix) run() {
	f.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.rm.Run(ctx)
	}()
	f.t.Cleanup(func() {
		cancel()
		testsupport.Await(f.t, "the re-match scheduler to stop", done)
	})
}

// seed stores a scanned result of k in scope, produced by env, with an inventory, matched against a DB older than
// the mirror's.
func (f *rematchFix) seed(k Key, scope Scope, env string, mutate ...func(*SaveInput)) {
	f.t.Helper()
	in := saveInput(k, scope, storeT0.Add(-30*time.Hour), testFinding("CVE-OLD"))
	in.Source.EnvID = env
	in.DBBuiltAt = ingestDBBuilt.Add(-6 * time.Hour)
	in.Inventory = []byte("inventory-of-" + k.Digest)
	for _, m := range mutate {
		m(&in)
	}
	if err := f.store.Save(testsupport.Context(f.t), in); err != nil {
		f.t.Fatal(err)
	}
}

// fire waits for the scheduler to arm its timer and moves its clock on by d.
func (f *rematchFix) fire(d time.Duration) { f.clk.Tick(f.t, d) }

// awaitEnded waits for the scheduler to go idle.
func (f *rematchFix) awaitEnded() {
	testsupport.Await(f.t, "the re-match scheduler to go idle", f.ended)
}

// rematches are the requests the hub saw that were re-matches.
func (f *rematchFix) rematches() []hubCall {
	var out []hubCall
	for _, c := range f.hub.requests() {
		if c.Call.Request.Mode == scanwire.ModeRematch {
			out = append(out, c)
		}
	}
	return out
}

func TestRematchAfterPromote(t *testing.T) {
	f := newRematchFix(t, "env-a")
	k := storeKey(1)
	f.addClassic("env-a", "agent-a", k)
	f.setPolicy("env-a", Overrides{Enabled: ptr(true)})
	f.seed(k, ScopeShared, "env-a")
	// The agent finds one more CVE with the newer DB.
	f.hub.script("agent-a", answer(ingestOutcome(ingestReport(k, testFinding("CVE-OLD"), testFinding("CVE-NEW")), nil), nil))
	f.run()

	f.rm.OnPromote(2)
	f.fire(DefaultRematchWindow)
	f.awaitEnded()

	calls := f.hub.requests()
	if len(calls) != 1 {
		t.Fatalf("the hub saw %d requests, want one re-match", len(calls))
	}
	req := calls[0].Call.Request
	if req.Mode != scanwire.ModeRematch || req.ConfigDigest != k.Digest || req.Platform != k.Platform || req.Image != "" {
		t.Errorf("request = %+v, want a re-match of %v and no image", req, k)
	}
	if want := []byte("inventory-of-" + k.Digest); !bytes.Equal(calls[0].Call.Inventory, want) {
		t.Errorf("the re-match carried %q, want the stored inventory %q", calls[0].Call.Inventory, want)
	}
	for _, c := range calls {
		if c.Call.Request.Mode != scanwire.ModeRematch {
			t.Errorf("the hub saw a request that is not a re-match: %+v", c.Call.Request)
		}
	}
	res, ok, err := f.store.ResultFor(testsupport.Context(t), k, ScopeShared)
	if err != nil || !ok {
		t.Fatalf("ResultFor = %v, %v", ok, err)
	}
	if !res.DBBuiltAt.Equal(ingestDBBuilt) || res.Via != ViaRematch {
		t.Errorf("db_built_at %v via %q, want %v via rematch", res.DBBuiltAt, res.Via, ingestDBBuilt)
	}
	if got := findingIDs(t, f.store, k, ""); !slices.Equal(got, []string{"CVE-NEW", "CVE-OLD"}) && !slices.Equal(got, []string{"CVE-OLD", "CVE-NEW"}) {
		t.Errorf("findings = %v, want the old CVE and the new one", got)
	}
	if _, _, ok, _ := f.store.Inventory(testsupport.Context(t), res.ID); !ok {
		t.Error("the re-match dropped the stored inventory")
	}
}
