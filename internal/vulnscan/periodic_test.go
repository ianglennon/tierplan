// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/schedule"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The periodic scans (plan 32-16, D-18): the scheduler runs on a clock of its own that the test moves, so
// that Tick waits for a round to be done and not for the service's own timers; the service runs on the rig's
// clock, which nothing here needs to move.

// periodicStart is 03:00 on the day of the first slot, in UTC.
var periodicStart = time.Date(2026, 12, 7, 3, 0, 0, 0, time.UTC)

// periodicFix is a Periodic over a rig, on a clock the test moves.
type periodicFix struct {
	*rig
	p     *Periodic
	clk   *testClock
	ended chan []string
	envs  []string
	busy  func(string) bool
	// armed is true when settle has taken the token of the timer the scheduler is waiting on.
	armed bool
}

// newPeriodicFix makes the rig and a Periodic that has not started. The scheduler lists envs; scanning is on
// for none of them yet.
func newPeriodicFix(t *testing.T, envs ...string) *periodicFix {
	t.Helper()
	f := &periodicFix{rig: newRig(t, envs...), clk: newTestClock(periodicStart), ended: make(chan []string, 64), envs: envs}
	f.p = &Periodic{
		Service: f.svc, Store: f.store, Policy: f.cache, Holders: f.holders,
		Envs:  func(context.Context) ([]string, error) { return f.envs, nil },
		Clock: f.clk, Loc: time.UTC,
		Busy:  func(env string) bool { return f.busy != nil && f.busy(env) },
		Ended: func(ids []string) { f.ended <- ids },
	}
	return f
}

// run starts the service and the scheduler until the test ends.
func (f *periodicFix) run() {
	f.t.Helper()
	f.start()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.p.Run(ctx)
	}()
	f.t.Cleanup(func() {
		cancel()
		testsupport.Await(f.t, "the scheduler to stop", done)
	})
}

// scanOn turns scanning on for the environments.
func (f *periodicFix) scanOn(envs ...string) {
	f.t.Helper()
	for _, env := range envs {
		f.setPolicy(env, Overrides{Enabled: ptr(true)})
	}
}

// setUsed says whether a container uses the image the agent holds in env.
func (f *periodicFix) setUsed(env, agent string, inspectID string, used bool) {
	f.t.Helper()
	hs := f.holdersOf(env)
	for i := range hs {
		if hs[i].AgentID == agent && hs[i].InspectID == inspectID {
			hs[i].Used = used
		}
	}
	f.holders.set(env, hs...)
}

// addUsed puts a used classic holder of k on an agent in env.
func (f *periodicFix) addUsed(env, agent string, k Key) Holder {
	f.t.Helper()
	h := f.addClassic(env, agent, k)
	f.setUsed(env, agent, h.InspectID, true)
	h.Used = true
	return h
}

// settle waits for the scheduler to finish the round it is in, which it does by arming its next timer. It
// does not move the clock.
func (f *periodicFix) settle() {
	f.t.Helper()
	if !f.armed {
		testsupport.Await(f.t, "the scheduler to finish its round", f.clk.armed)
		f.armed = true
	}
}

// advance moves the scheduler's clock on by d, once the round it is in is done. The timer it waits on is a
// tick long, so a shorter d is a tick: the scheduler always looks again.
func (f *periodicFix) advance(d time.Duration) {
	f.t.Helper()
	f.settle()
	f.armed = false
	f.clk.Advance(max(d, DefaultPeriodicTick))
}

// advanceTo moves the scheduler's clock to at, or a tick on when that is nearer.
func (f *periodicFix) advanceTo(at time.Time) {
	f.t.Helper()
	f.advance(at.Sub(f.clk.Now()))
}

// awaitEnded waits for the end of one pass and returns the environments it covered.
func (f *periodicFix) awaitEnded() []string {
	f.t.Helper()
	return testsupport.Await(f.t, "a scan pass to end", f.ended)
}

func TestPeriodicDailySlot(t *testing.T) {
	f := newPeriodicFix(t, "env-a")
	used, unused := storeKey(1), storeKey(2)
	h := f.addUsed("env-a", "agent-a", used)
	other := f.addClassic("env-a", "agent-a", unused)
	f.setUsed("env-a", "agent-a", other.InspectID, false)
	f.scanOn("env-a")
	f.run()

	// 03:00: the first look works out the slot and starts nothing.
	f.advanceTo(periodicStart.Add(20 * time.Minute))
	f.settle()
	at, ok := f.p.Next("env-a")
	if !ok {
		t.Fatal("the environment has no next pass")
	}
	slotStart := time.Date(2026, 12, 7, 3, 30, 0, 0, time.UTC)
	if at.Before(slotStart) || !at.Before(slotStart.Add(schedule.MaxJitter)) {
		t.Fatalf("next pass at %v, want from 03:30 up to the jitter %v later", at, schedule.MaxJitter)
	}
	if n := len(f.hub.requests()); n != 0 {
		t.Fatalf("%d scans before the slot, want 0", n)
	}

	// The slot and the environment's jitter: the pass submits the used image only.
	f.advanceTo(at)
	if got := f.awaitEnded(); len(got) != 1 || got[0] != "env-a" {
		t.Fatalf("a pass ended for %v, want [env-a]", got)
	}
	calls := f.hub.requests()
	if len(calls) != 1 || calls[0].Call.Request.Image != h.InspectID {
		t.Fatalf("the hub saw %+v, want one scan of the used image %q", calls, h.InspectID)
	}
	ctx := testsupport.Context(t)
	if res, ok, err := f.store.ResultFor(ctx, used, ScopeShared); err != nil || !ok || res.Status != StatusScanned {
		t.Errorf("the used image's result = %+v, %v, %v; want a scanned one", res, ok, err)
	}
	if _, ok, err := f.store.ResultFor(ctx, unused, ScopeShared); err != nil || ok {
		t.Errorf("the unused image has a result (%v, %v), want none", ok, err)
	}
	if next, _ := f.p.Next("env-a"); !next.After(at) {
		t.Errorf("next pass = %v, want one after %v", next, at)
	}
}
