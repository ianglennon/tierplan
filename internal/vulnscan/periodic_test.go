// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/schedule"
	"github.com/ianglennon/tierplan/proto/scanwire"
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
	// started is told, from inside the round, of each pass the scheduler starts: once a round is settled, an
	// empty channel means no pass was started in it.
	started chan string
	envs    []string
	busy    func(string) bool
	// armed is true when settle has taken the token of the timer the scheduler is waiting on.
	armed bool
}

// newPeriodicFix makes the rig and a Periodic that has not started. The scheduler lists envs; scanning is on
// for none of them yet.
func newPeriodicFix(t *testing.T, envs ...string) *periodicFix {
	t.Helper()
	f := &periodicFix{
		rig: newRig(t, envs...), clk: newTestClock(periodicStart), ended: make(chan []string, 64), started: make(chan string, 64), envs: envs,
	}
	f.p = &Periodic{
		Service: f.svc, Store: f.store, Policy: f.cache, Holders: f.holders,
		Envs:  func(context.Context) ([]string, error) { return f.envs, nil },
		Clock: f.clk, Loc: time.UTC,
		Busy:    func(env string) bool { return f.busy != nil && f.busy(env) },
		Ended:   func(ids []string) { f.ended <- ids },
		Started: func(id string) { f.started <- id },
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

// noPass fails the test if the scheduler started a pass in the round it has just finished or any before it.
func (f *periodicFix) noPass(what string) {
	f.t.Helper()
	f.settle()
	if n := len(f.started); n != 0 {
		f.t.Fatalf("%d passes started %s, want none", n, what)
	}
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
	// A result of the environment's own: it is not a first run, so nothing is scanned before the slot.
	f.seedResult(storeKey(9), nil)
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
	f.noPass("before the slot")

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

// runPass moves the scheduler to the environment's next slot and waits for the pass that starts there to end.
func (f *periodicFix) runPass(env string) {
	f.t.Helper()
	f.settle()
	at, ok := f.p.Next(env)
	if !ok {
		f.t.Fatalf("%s has no next pass", env)
	}
	f.advanceTo(at)
	f.awaitEnded()
}

// setScanner sets the scanner version the agent reports now.
func (f *periodicFix) setScanner(agent, version string) {
	f.hub.mu.Lock()
	defer f.hub.mu.Unlock()
	v := f.hub.views[agent]
	v.Facts.ScannerVersion = version
	f.hub.views[agent] = v
}

// seedResult stores a scanned result of k in scope shared as the agent's current scanner and the mirror's DB
// would have produced it, after mut has changed what to save.
func (f *periodicFix) seedResult(k Key, mut func(*SaveInput)) {
	f.t.Helper()
	in := saveInput(k, ScopeShared, periodicStart.Add(-48*time.Hour), testFinding("CVE-2024-0001"))
	in.Source.EnvID, in.Source.AgentID = "env-a", "agent-a"
	in.Source.ScannerVersion = "0.77.0"
	in.DBSchema, in.DBBuiltAt = 2, ingestDBBuilt
	if mut != nil {
		mut(&in)
	}
	if err := f.store.Save(testsupport.Context(f.t), in); err != nil {
		f.t.Fatal(err)
	}
}

// seedBackoff records a failed attempt on k that is retried at next.
func (f *periodicFix) seedBackoff(k Key, code, scanner string, next time.Time) {
	f.t.Helper()
	err := f.store.RecordAttempt(testsupport.Context(f.t), Attempt{
		Key: k, Scope: ScopeShared, EnvID: "env-a", Code: code, At: periodicStart.Add(-time.Hour), Next: next,
		Attempts: 1, ScannerVersion: scanner, Limits: LimitsString(Limits{}),
	})
	if err != nil {
		f.t.Fatal(err)
	}
}

func TestPeriodicDue(t *testing.T) {
	inventory := []byte("inventory")
	sum := sha256.Sum256(inventory)
	withInventory := func(in *SaveInput) { in.Inventory, in.InventorySHA = inventory, hex.EncodeToString(sum[:]) }
	cases := []struct {
		name   string
		submit bool
		seed   func(f *periodicFix, k Key)
	}{
		{"no_result_yet", true, func(*periodicFix, Key) {}},
		{"current_result", false, func(f *periodicFix, k Key) { f.seedResult(k, nil) }},
		{"failed_inside_backoff", false, func(f *periodicFix, k Key) {
			f.seedBackoff(k, scanwire.ErrTooLarge, "0.77.0", periodicStart.Add(48*time.Hour))
		}},
		{"failed_past_backoff", true, func(f *periodicFix, k Key) {
			f.seedBackoff(k, scanwire.ErrTooLarge, "0.77.0", periodicStart)
		}},
		{"failed_under_another_scanner", true, func(f *periodicFix, k Key) {
			f.seedBackoff(k, scanwire.ErrTooLarge, "0.60.0", periodicStart.Add(48*time.Hour))
		}},
		{"scanner_version_changed", true, func(f *periodicFix, k Key) {
			f.seedResult(k, func(in *SaveInput) { in.Source.ScannerVersion = "0.60.0" })
		}},
		{"no_inventory_and_old_db", true, func(f *periodicFix, k Key) {
			f.seedResult(k, func(in *SaveInput) { in.DBBuiltAt = ingestDBBuilt.Add(-6 * time.Hour) })
		}},
		{"inventory_and_old_db_is_a_rematch", false, func(f *periodicFix, k Key) {
			f.seedResult(k, func(in *SaveInput) {
				withInventory(in)
				in.DBBuiltAt = ingestDBBuilt.Add(-6 * time.Hour)
			})
		}},
		{"source_revoked", true, func(f *periodicFix, k Key) {
			f.seedResult(k, withInventory)
			if _, err := f.store.MarkSourceRevoked(testsupport.Context(f.t), []string{"agent-a"}); err != nil {
				f.t.Fatal(err)
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newPeriodicFix(t, "env-a")
			k := storeKey(1)
			h := f.addUsed("env-a", "agent-a", k)
			f.scanOn("env-a")
			c.seed(f, k)
			f.run()
			f.runPass("env-a")

			calls := f.hub.requests()
			want := 0
			if c.submit {
				want = 1
			}
			if len(calls) != want {
				t.Fatalf("the hub saw %d scans, want %d", len(calls), want)
			}
			for _, call := range calls {
				if req := call.Call.Request; req.Mode == scanwire.ModeRematch || req.Image != h.InspectID {
					t.Errorf("request %+v, want a full scan of %q", req, h.InspectID)
				}
			}
		})
	}

	t.Run("version_change_once_a_day", func(t *testing.T) {
		f := newPeriodicFix(t, "env-a")
		k := storeKey(1)
		f.addUsed("env-a", "agent-a", k)
		// The agent runs a scanner newer than the one that wrote every report, so each pass sees a changed version.
		f.setScanner("agent-a", "0.99.0")
		f.setPolicy("env-a", Overrides{Enabled: ptr(true), Schedule: ptr("0 * * * *")})
		f.run()

		f.runPass("env-a")
		f.runPass("env-a")
		if n := len(f.hub.requests()); n != 1 {
			t.Fatalf("the hub saw %d scans after two hourly passes, want 1: a changed version is scanned once a day", n)
		}
		f.advance(25 * time.Hour)
		f.awaitEnded()
		if n := len(f.hub.requests()); n != 2 {
			t.Fatalf("the hub saw %d scans a day later, want 2", n)
		}
	})
}

func TestPeriodicScope(t *testing.T) {
	f := newPeriodicFix(t, "env-a")
	k := storeKey(1)
	f.addUsed("env-a", "agent-a", k)
	f.setPolicy("env-a", Overrides{Enabled: ptr(true), ShareResults: ptr(false)})
	f.run()
	f.runPass("env-a")

	ctx := testsupport.Context(t)
	if res, ok, err := f.store.ResultFor(ctx, k, "env-a"); err != nil || !ok || res.Status != StatusScanned {
		t.Errorf("result scoped to the environment = %+v, %v, %v; want a scanned one", res, ok, err)
	}
	if _, ok, err := f.store.ResultFor(ctx, k, ScopeShared); err != nil || ok {
		t.Errorf("a shared result exists (%v, %v) for an environment that does not share", ok, err)
	}
}

func TestPeriodicTouchSeen(t *testing.T) {
	f := newPeriodicFix(t, "env-a")
	ctx := testsupport.Context(t)
	// What the pass stamps was last seen a day before the store's clock.
	f.rig.clk.Advance(-24 * time.Hour)

	scanned, unusedKey, hintKey := storeKey(1), storeKey(2), storeKey(3)
	h := f.addUsed("env-a", "agent-a", scanned)
	f.seedResult(scanned, func(in *SaveInput) {
		in.Aliases = []Alias{{Scope: ScopeShared, InspectID: h.InspectID, Platform: h.Platform, StoreKind: "classic"}}
	})
	// An image no container uses is held all the same: its result is seen.
	f.addClassic("env-a", "agent-b", unusedKey)
	f.seedResult(unusedKey, nil)
	// A holder whose key is not known keeps its backoff row alive.
	hint := f.addHint("env-a", "agent-c", "sha256:"+strings.Repeat("c", 64), "layer-c", hintKey)
	f.setUsed("env-a", "agent-c", hint.InspectID, true)
	err := f.store.RecordFailure(ctx, Failure{
		Scope: ScopeShared, InspectID: hint.InspectID, Platform: hint.Platform, EnvID: "env-a", Code: scanwire.ErrTooLarge,
		At: periodicStart, Next: periodicStart.Add(48 * time.Hour), Attempts: 1, ScannerVersion: "0.77.0", Limits: LimitsString(Limits{}),
	})
	if err != nil {
		t.Fatal(err)
	}
	f.scanOn("env-a")
	f.run()
	f.runPass("env-a")
	seen := f.clk.Now()

	for _, k := range []Key{scanned, unusedKey} {
		if res, ok, err := f.store.ResultFor(ctx, k, ScopeShared); err != nil || !ok || !res.LastSeenAt.Equal(seen) {
			t.Errorf("result of %v last seen %v (%v, %v), want %v", k, res.LastSeenAt, ok, err, seen)
		}
	}
	var aliasSeen int64
	row := f.store.St.Write.QueryRow(`SELECT last_seen_at FROM vuln_aliases WHERE scope = ? AND inspect_id = ? AND platform = ?`, string(ScopeShared), h.InspectID, h.Platform)
	if err := row.Scan(&aliasSeen); err != nil || !time.Unix(0, aliasSeen).Equal(seen) {
		t.Errorf("alias last seen %v (%v), want %v", time.Unix(0, aliasSeen).UTC(), err, seen)
	}
	if fl, ok, err := f.store.FailureFor(ctx, ScopeShared, hint.InspectID, hint.Platform); err != nil || !ok || !fl.LastSeenAt.Equal(seen) {
		t.Errorf("failure row last seen %v (%v, %v), want %v", fl.LastSeenAt, ok, err, seen)
	}
}

func TestPeriodicFirstPass(t *testing.T) {
	// results seeds a result the environment produced, so that it is not a fresh install, upgrade or restore.
	results := func(f *periodicFix) { f.seedResult(storeKey(9), nil) }
	setup := func(t *testing.T, seed func(*periodicFix)) (*periodicFix, Holder) {
		f := newPeriodicFix(t, "env-a")
		h := f.addUsed("env-a", "agent-a", storeKey(1))
		f.scanOn("env-a")
		seed(f)
		f.run()
		return f, h
	}
	slotStart := time.Date(2026, 12, 7, 3, 30, 0, 0, time.UTC)

	t.Run("enabled", func(t *testing.T) {
		f, h := setup(t, results)
		f.settle()
		f.p.Enabled("env-a")
		// The jitter window of a slot 30 minutes away is five minutes: well before the slot.
		f.advance(5 * time.Minute)
		f.awaitEnded()
		if calls := f.hub.requests(); len(calls) != 1 || calls[0].Call.Request.Image != h.InspectID {
			t.Fatalf("the hub saw %+v, want one scan of %q", calls, h.InspectID)
		}
		if f.clk.Now().After(slotStart) {
			t.Fatalf("the first pass ran at %v, after the slot at %v", f.clk.Now(), slotStart)
		}
	})
	t.Run("restart_with_no_results", func(t *testing.T) {
		f, h := setup(t, func(*periodicFix) {})
		f.advance(5 * time.Minute)
		f.awaitEnded()
		if calls := f.hub.requests(); len(calls) != 1 || calls[0].Call.Request.Image != h.InspectID {
			t.Fatalf("the hub saw %+v, want one scan of %q", calls, h.InspectID)
		}
		if f.clk.Now().After(slotStart) {
			t.Fatalf("the first pass ran at %v, after the slot at %v", f.clk.Now(), slotStart)
		}
	})
	t.Run("restart_with_results_waits_for_the_slot", func(t *testing.T) {
		f, _ := setup(t, results)
		f.advance(5 * time.Minute)
		f.noPass("before the slot with results present")
		f.runPass("env-a")
		if n := len(f.hub.requests()); n != 1 {
			t.Fatalf("the hub saw %d scans at the slot, want 1", n)
		}
	})
}

func TestPeriodicMaxTwo(t *testing.T) {
	envs := []string{"env-a", "env-b", "env-c"}
	f := newPeriodicFix(t, envs...)
	agents := map[string]string{}
	holds := map[string]chan struct{}{}
	for i, env := range envs {
		agent := "agent-" + env
		agents[env] = agent
		f.addUsed(env, agent, storeKey(i+1))
		holds[agent] = f.hub.holdAgent(agent)
		// A result of the environment's own: it is not a first run, so its pass waits for its slot.
		f.seedResult(storeKey(100+i), func(in *SaveInput) { in.Source.EnvID = env })
	}
	f.scanOn(envs...)
	f.run()
	f.settle()

	// All three slots pass in one tick: the two earliest start.
	type due struct {
		env string
		at  time.Time
	}
	var order []due
	for _, env := range envs {
		at, ok := f.p.Next(env)
		if !ok {
			t.Fatalf("%s has no next pass", env)
		}
		order = append(order, due{env, at})
	}
	slices.SortFunc(order, func(a, b due) int {
		if c := a.at.Compare(b.at); c != 0 {
			return c
		}
		return strings.Compare(a.env, b.env)
	})
	f.advanceTo(order[2].at)
	var started []string
	for range 2 {
		started = append(started, testsupport.Await(t, "a scan to start", f.hub.started).Agent)
	}
	slices.Sort(started)
	want := []string{agents[order[0].env], agents[order[1].env]}
	slices.Sort(want)
	if !slices.Equal(started, want) {
		t.Fatalf("passes started for %v, want the two earliest slots %v", started, want)
	}
	f.settle()
	if n := len(f.started); n != 2 {
		t.Fatalf("%d passes started in the tick, want 2", n)
	}
	for range 2 {
		<-f.started
	}

	// The third waits until one ends.
	close(holds[agents[order[0].env]])
	f.awaitEnded()
	f.advance(DefaultPeriodicTick)
	f.settle()
	if n := len(f.started); n != 1 {
		t.Fatalf("%d passes started once one had ended, want the third", n)
	}
	if third := testsupport.Await(t, "the third scan to start", f.hub.started).Agent; third != agents[order[2].env] {
		t.Fatalf("the third pass scanned on %q, want %q", third, agents[order[2].env])
	}
	close(holds[agents[order[1].env]])
	close(holds[agents[order[2].env]])
	f.awaitEnded()
	f.awaitEnded()
	if peak := f.hub.peakActive(); peak != 2 {
		t.Errorf("at most %d scans ran at once, want 2", peak)
	}
}

func TestPeriodicEmpty(t *testing.T) {
	f := newPeriodicFix(t, "env-a")
	h := f.addClassic("env-a", "agent-a", storeKey(1))
	f.setUsed("env-a", "agent-a", h.InspectID, false)
	f.scanOn("env-a")
	f.run()
	f.runPass("env-a")
	if n := len(f.hub.requests()); n != 0 {
		t.Errorf("the hub saw %d scans of an environment with no used image, want 0", n)
	}
	if n := f.svc.queue.Len(); n != 0 {
		t.Errorf("%d items queued, want 0", n)
	}
}

func TestPeriodicJoinsOnDemand(t *testing.T) {
	f := newPeriodicFix(t, "env-a")
	k := storeKey(1)
	h := f.addUsed("env-a", "agent-a", k)
	hold := f.hub.holdAgent("agent-a")
	f.scanOn("env-a")
	submitted := make(chan Request, 8)
	f.p.Submitted = func(req Request, _ uint64) { submitted <- req }
	f.run()
	f.settle()

	// A person's scan of the key is under way when the slot comes.
	w, ev := newWaiter("env-a")
	f.svc.Submit(keyReq(k, "env-a", PriorityOnDemand, w))
	testsupport.Await(t, "the on-demand scan to start", f.hub.started)

	at, _ := f.p.Next("env-a")
	f.advanceTo(at)
	req := testsupport.Await(t, "the pass to submit", submitted)
	if req.Priority != PriorityPeriodic || req.Mode != ModeScan {
		t.Errorf("the pass submitted %+v, want a periodic scan", req)
	}
	id := ItemIDOf(req)
	f.svc.queue.mu.Lock()
	waiters := len(f.svc.queue.items[id].waiters)
	f.svc.queue.mu.Unlock()
	if waiters != 2 {
		t.Fatalf("the item has %d waiters, want the on-demand one and the pass's", waiters)
	}

	close(hold)
	if out, _ := awaitOutcome(t, ev); out.State != StateScanned {
		t.Errorf("the on-demand waiter's outcome = %+v, want scanned", out)
	}
	f.awaitEnded()
	if calls := f.hub.requests(); len(calls) != 1 || calls[0].Call.Request.Image != h.InspectID {
		t.Errorf("the hub saw %+v, want the one scan both waited for", calls)
	}
}

// A pass does not start while a janitor run or an update check of the environment is going on. It starts after
// that ends plus the environment's own jitter, not at once (D-18).
func TestPeriodicWaitsForBusy(t *testing.T) {
	f := newPeriodicFix(t, "env-a")
	h := f.addUsed("env-a", "agent-a", storeKey(1))
	f.scanOn("env-a")
	// A result of the environment's own: it is not a first run, so its pass waits for its slot.
	f.seedResult(storeKey(9), nil)
	var busy atomic.Bool
	f.busy = func(string) bool { return busy.Load() }
	f.run()
	f.settle()

	// The slot comes while the environment's janitor is running: the pass is held, tick after tick.
	at, _ := f.p.Next("env-a")
	busy.Store(true)
	f.advanceTo(at)
	f.noPass("while the environment was busy")
	f.advance(10 * time.Minute)
	f.noPass("while the environment was still busy")

	// The run ends: the pass is due, but its own jitter comes first.
	busy.Store(false)
	f.advance(DefaultPeriodicTick)
	f.noPass("the moment the environment stopped being busy")
	sched, err := schedule.ParseSchedule(DefaultSchedule, MinInterval)
	if err != nil {
		t.Fatal(err)
	}
	jitter := schedule.Jitter("env-a", sched, f.clk.Now())
	if jitter <= 2*DefaultPeriodicTick {
		t.Fatalf("the jitter of env-a is %v: pick an environment ID whose jitter is longer than two ticks", jitter)
	}
	f.advance(jitter - time.Second)
	f.noPass("before the jitter was over")
	f.advance(time.Second + DefaultPeriodicTick)
	f.awaitEnded()
	if calls := f.hub.requests(); len(calls) != 1 || calls[0].Call.Request.Image != h.InspectID {
		t.Fatalf("the hub saw %+v, want one scan of %q", calls, h.InspectID)
	}
}

// TestPeriodicPassDoneReportsComplete: a pass tells PassDone how it ended, before Ended (D-16a). Items that all end and a
// listing that succeeds with a node unreachable are complete; a failed listing is not.
func TestPeriodicPassDoneReportsComplete(t *testing.T) {
	type done struct {
		env      string
		complete bool
	}
	setup := func(t *testing.T, prep func(f *periodicFix)) (got []done, order []string) {
		t.Helper()
		f := newPeriodicFix(t, "env-a")
		f.addUsed("env-a", "agent-a", storeKey(1))
		f.scanOn("env-a")
		f.seedResult(storeKey(9), nil)
		prep(f)
		var mu sync.Mutex
		f.p.PassDone = func(env string, complete bool) {
			mu.Lock()
			defer mu.Unlock()
			got = append(got, done{env, complete})
			order = append(order, "passdone")
		}
		inner := f.p.Ended
		f.p.Ended = func(ids []string) {
			mu.Lock()
			order = append(order, "ended")
			mu.Unlock()
			inner(ids)
		}
		f.run()
		f.runPass("env-a")
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(got), slices.Clone(order)
	}
	check := func(t *testing.T, got []done, order []string, want bool) {
		t.Helper()
		if len(got) != 1 || got[0] != (done{"env-a", want}) {
			t.Fatalf("PassDone calls = %+v, want one for env-a with complete %v", got, want)
		}
		if !slices.Equal(order, []string{"passdone", "ended"}) {
			t.Fatalf("order = %v, want PassDone before Ended", order)
		}
	}

	t.Run("every item ended", func(t *testing.T) {
		got, order := setup(t, func(*periodicFix) {})
		check(t, got, order, true)
	})
	t.Run("a node unreachable", func(t *testing.T) {
		got, order := setup(t, func(f *periodicFix) { f.holders.markIncomplete("env-a", true) })
		check(t, got, order, true)
	})
	t.Run("the listing failed", func(t *testing.T) {
		got, order := setup(t, func(f *periodicFix) {
			f.holders.mu.Lock()
			f.holders.errs["env-a"] = errBoom
			f.holders.mu.Unlock()
		})
		check(t, got, order, false)
	})
}
