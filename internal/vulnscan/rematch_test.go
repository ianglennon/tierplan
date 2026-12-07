// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"bytes"
	"context"
	"slices"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/tunnel"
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

// TestRematchSkipsARevokedResult: a result whose source was revoked after the plan made it due is not re-matched
// when its start comes (D-11.3): its inventory came from a revoked agent, and only a full scan replaces it (review
// CR-01, AP-01).
func TestRematchSkipsARevokedResult(t *testing.T) {
	f := newRematchFix(t, "env-a")
	k := storeKey(1)
	f.addClassic("env-a", "agent-a", k)
	f.setPolicy("env-a", Overrides{Enabled: ptr(true)})
	f.seed(k, ScopeShared, "env-a", func(in *SaveInput) { in.Source.AgentID = "agent-x" })
	ctx := testsupport.Context(t)

	f.rm.OnPromote(2)
	f.rm.plan(ctx)
	if len(f.rm.pending) != 1 {
		t.Fatalf("%d starts planned, want the one result that is due", len(f.rm.pending))
	}
	// The revoke arrives between the plan and the start.
	if _, err := f.store.MarkSourceRevoked(ctx, []string{"agent-x"}); err != nil {
		t.Fatal(err)
	}
	f.clk.Advance(DefaultRematchWindow)
	f.rm.startDue(ctx)

	// Nothing was submitted: the scheduler is idle at once, and the hub never saw a request.
	select {
	case <-f.ended:
	default:
		t.Fatal("the scheduler has work outstanding: a re-match was submitted for a revoked result")
	}
	if n := len(f.hub.requests()); n != 0 {
		t.Errorf("the hub saw %d requests, want none", n)
	}
	res, _, err := f.store.ResultFor(ctx, k, ScopeShared)
	if err != nil || !res.SourceRevoked || res.Source.AgentID != "agent-x" || res.Via != ViaScan {
		t.Errorf("result = %+v, %v; want the revoked full-scan result untouched", res, err)
	}
}

// TestRematchFailureIsPaced: a re-match that fails uses up the key's one re-match of the day, so the next promotion
// does not list it again (D-10; review WR-02). A key with no holder did no work and is listed again.
func TestRematchFailureIsPaced(t *testing.T) {
	f := newRematchFix(t, "env-a")
	failing, orphan := storeKey(1), storeKey(2)
	f.addClassic("env-a", "agent-a", failing)
	f.setPolicy("env-a", Overrides{Enabled: ptr(true)})
	f.seed(failing, ScopeShared, "env-a")
	f.seed(orphan, ScopeShared, "env-a") // nobody holds it
	f.hub.script("agent-a", answer(errOutcome(scanwire.ErrTimeout), nil))
	f.run()
	ctx := testsupport.Context(t)

	f.rm.OnPromote(2)
	f.fire(DefaultRematchWindow)
	f.awaitEnded()
	if n := len(f.rematches()); n != 1 {
		t.Fatalf("the hub saw %d re-matches, want the failing key's one", n)
	}
	due, err := f.store.DueRematch(ctx, ingestDBBuilt, f.clk.Now().Add(-rematchGap), rematchBatch)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 1 || due[0].Key != orphan {
		t.Errorf("due after the failed re-match = %v, want only the key nobody held", keysOfResults(due))
	}
	res, _, err := f.store.ResultFor(ctx, failing, ScopeShared)
	if err != nil || !res.LastRematchAt.Equal(f.clk.Now()) || res.Via != ViaScan || res.StaleDB {
		t.Errorf("failed key = rematched at %v via %q stale %v, %v; want the clock moved and nothing else", res.LastRematchAt, res.Via, res.StaleDB, err)
	}
}

// TestRematchAgainstAnOlderDBIsPaced: a re-match that ends stale_db after the agent ran it is paced too.
func TestRematchAgainstAnOlderDBIsPaced(t *testing.T) {
	f := newRematchFix(t, "env-a")
	k := storeKey(1)
	f.addClassic("env-a", "agent-a", k)
	f.setPolicy("env-a", Overrides{Enabled: ptr(true)})
	f.seed(k, ScopeShared, "env-a", func(in *SaveInput) { in.DBBuiltAt = ingestDBBuilt.Add(-time.Hour) })
	older := ingestReport(k, testFinding("CVE-OLD"))
	older.DB.UpdatedAt = ingestDBBuilt.Add(-2 * time.Hour) // the agent's DB is older than the stored result's
	f.hub.script("agent-a", answer(ingestOutcome(older, nil), nil))
	f.run()

	f.rm.OnPromote(2)
	f.fire(DefaultRematchWindow)
	f.awaitEnded()

	ctx := testsupport.Context(t)
	res, _, err := f.store.ResultFor(ctx, k, ScopeShared)
	if err != nil || !res.StaleDB || !res.LastRematchAt.Equal(f.clk.Now()) {
		t.Fatalf("result = stale %v rematched %v, %v; want it marked stale_db and paced", res.StaleDB, res.LastRematchAt, err)
	}
	if due, err := f.store.DueRematch(ctx, ingestDBBuilt, f.clk.Now().Add(-rematchGap), rematchBatch); err != nil || len(due) != 0 {
		t.Errorf("due = %v, %v; want none within the day", keysOfResults(due), err)
	}
}

func keysOfResults(rs []Result) []Key {
	var out []Key
	for _, r := range rs {
		out = append(out, r.Key)
	}
	return out
}

// setProto sets the scan protocol version an agent reports; 1 is an agent that predates the re-match.
func (f *rematchFix) setProto(agent string, v int) {
	f.hub.mu.Lock()
	defer f.hub.mu.Unlock()
	view := f.hub.views[agent]
	view.Facts.V = v
	f.hub.views[agent] = view
}

// seedByEnv seeds counts[i] shared results produced by envs[i], numbering the keys from 1, and returns the
// environment each key came from.
func (f *rematchFix) seedByEnv(envs []string, counts []int) map[Key]string {
	f.t.Helper()
	envOf := map[Key]string{}
	n := 0
	for i, env := range envs {
		for range counts[i] {
			n++
			k := storeKey(n)
			envOf[k] = env
			f.seed(k, ScopeShared, env)
		}
	}
	return envOf
}

// checkSpread checks what a promotion planned for results that came from the environments in envOf: every start
// is inside the window, the starts strictly increase, and two keys of one environment follow each other only when
// no other environment has a key left.
func checkSpread(t *testing.T, pending []rematchSlot, envOf map[Key]string) {
	t.Helper()
	if len(pending) != len(envOf) {
		t.Fatalf("%d starts planned, want %d", len(pending), len(envOf))
	}
	for i, s := range pending {
		if s.at.Before(storeT0) || !s.at.Before(storeT0.Add(DefaultRematchWindow)) {
			t.Errorf("start %d is at %v, want it within the hour after %v", i, s.at, storeT0)
		}
		if i > 0 && !s.at.After(pending[i-1].at) {
			t.Errorf("start %d (%v) is not after start %d (%v)", i, s.at, i-1, pending[i-1].at)
		}
		if i == 0 || envOf[s.ref.Key] != envOf[pending[i-1].ref.Key] {
			continue
		}
		for _, later := range pending[i:] {
			if envOf[later.ref.Key] != envOf[s.ref.Key] {
				t.Errorf("keys %d and %d are both from %s while %s still has keys left", i-1, i, envOf[s.ref.Key], envOf[later.ref.Key])
				break
			}
		}
	}
}

func envOrder(pending []rematchSlot, envOf map[Key]string) []string {
	var out []string
	for _, s := range pending {
		out = append(out, envOf[s.ref.Key])
	}
	return out
}

// spreadRand is a repeatable stand-in for a random offset: a different one on each call, always below n.
func spreadRand() func(int64) int64 {
	var calls int64
	return func(n int64) int64 {
		calls++
		return (calls*7919 + 13) % n
	}
}

func TestRematchSpread(t *testing.T) {
	f := newRematchFix(t, "env-a", "env-b", "env-c")
	envOf := f.seedByEnv([]string{"env-a", "env-b", "env-c"}, []int{3, 2, 1})
	f.rm.Rand = spreadRand()

	f.rm.OnPromote(2)
	f.rm.plan(testsupport.Context(t))
	checkSpread(t, f.rm.pending, envOf)
	if got, want := envOrder(f.rm.pending, envOf), []string{"env-a", "env-b", "env-c", "env-a", "env-b", "env-a"}; !slices.Equal(got, want) {
		t.Errorf("the keys are taken in the order %v, want %v: one from each environment in turn", got, want)
	}
}

func TestRematchSpreadSkewed(t *testing.T) {
	f := newRematchFix(t, "env-a", "env-b", "env-c")
	envOf := f.seedByEnv([]string{"env-a", "env-b", "env-c"}, []int{1, 1, 4})
	f.rm.Rand = spreadRand()

	f.rm.OnPromote(2)
	f.rm.plan(testsupport.Context(t))
	checkSpread(t, f.rm.pending, envOf)
	if got, want := envOrder(f.rm.pending, envOf), []string{"env-a", "env-b", "env-c", "env-c", "env-c", "env-c"}; !slices.Equal(got, want) {
		t.Errorf("the keys are taken in the order %v, want %v: the last environment's keys follow each other only at the end", got, want)
	}
}

func TestRematchPacing(t *testing.T) {
	t.Run("in flight", func(t *testing.T) {
		f := newRematchFix(t, "env-a")
		f.liftCaps()
		holds := map[string]chan struct{}{}
		for i := 1; i <= 4; i++ {
			k, agent := storeKey(i), "agent-"+string(rune('a'+i-1))
			f.addClassic("env-a", agent, k)
			f.seed(k, ScopeShared, "env-a")
			holds[agent] = f.hub.holdAgent(agent)
		}
		f.setPolicy("env-a", Overrides{Enabled: ptr(true)})
		f.run()

		f.rm.OnPromote(2)
		f.fire(DefaultRematchWindow)
		var running []string
		for range 2 {
			running = append(running, testsupport.Await(t, "a re-match to start", f.hub.started).Agent)
		}
		// Each time one ends, the next goes: never more than two at once.
		for left := 2; left > 0; left-- {
			close(holds[running[0]])
			running = running[1:]
			running = append(running, testsupport.Await(t, "the next re-match to start", f.hub.started).Agent)
		}
		for _, a := range running {
			close(holds[a])
		}
		f.awaitEnded()
		if got := f.hub.peakActive(); got != 2 {
			t.Errorf("%d re-matches were in flight at once, want the cap of 2", got)
		}
		if n := len(f.rematches()); n != 4 {
			t.Errorf("%d re-matches ran, want 4", n)
		}
	})

	t.Run("once a day", func(t *testing.T) {
		s, _ := newTestStore(t)
		ctx := testsupport.Context(t)
		rematchedAgo := map[Key]time.Duration{
			storeKey(1): 23 * time.Hour,
			storeKey(2): 24 * time.Hour,
			storeKey(3): 24*time.Hour + time.Second,
		}
		for k, ago := range rematchedAgo {
			in := saveInput(k, ScopeShared, storeT0.Add(-ago))
			in.Via, in.DBBuiltAt = ViaRematch, ingestDBBuilt.Add(-6*time.Hour)
			if err := s.Save(ctx, in); err != nil {
				t.Fatal(err)
			}
		}
		due, err := s.DueRematch(ctx, ingestDBBuilt, storeT0.Add(-rematchGap), rematchBatch)
		if err != nil {
			t.Fatal(err)
		}
		if len(due) != 1 || due[0].Key != storeKey(3) {
			t.Errorf("due = %v, want only the key re-matched 24 hours and one second ago", due)
		}
	})
}

// liftCaps lifts the per-environment and global caps so only the re-match concurrency holds work back.
func (f *rematchFix) liftCaps() { f.svc.SetCaps(Caps{Env: 8, Global: 8, RematchGlobal: 2}) }

func TestRematchUnsupported(t *testing.T) {
	f := newRematchFix(t, "env-a")
	k := storeKey(1)
	h := f.addClassic("env-a", "agent-a", k)
	f.setProto("agent-a", 1) // predates the re-match
	f.setPolicy("env-a", Overrides{Enabled: ptr(true)})
	f.seed(k, ScopeShared, "env-a")
	release := f.hub.holdAgent("agent-a")
	f.run()

	f.rm.OnPromote(2)
	f.fire(DefaultRematchWindow)
	started := testsupport.Await(t, "the full scan to start", f.hub.started)
	if started.Call.Request.Mode == scanwire.ModeRematch || started.Call.Request.Image != h.InspectID {
		t.Errorf("request = %+v, want a full scan of the holder's image", started.Call.Request)
	}
	live := f.svc.Live("env-a")
	if len(live) != 1 || live[0].Mode != ModeScan || live[0].Priority != PriorityPeriodic {
		t.Errorf("live = %+v, want one full scan at periodic priority", live)
	}
	close(release)
	f.awaitEnded()

	if n := len(f.hub.requests()); n != 1 {
		t.Errorf("the hub saw %d requests, want the one full scan", n)
	}
	res, _, err := f.store.ResultFor(testsupport.Context(t), k, ScopeShared)
	if err != nil || res.Via != ViaScan || !res.DBBuiltAt.Equal(ingestDBBuilt) {
		t.Errorf("result = %+v, %v; want a full scan on the newer DB", res, err)
	}
}

func TestRematchStaleDB(t *testing.T) {
	setup := func(t *testing.T, scanning bool) (*rematchFix, Key) {
		f := newRematchFix(t, "env-a")
		k := storeKey(1)
		f.addClassic("env-a", "agent-a", k)
		f.setDB("agent-a", ingestDBBuilt.Add(-2*time.Hour)) // older than the mirror's
		f.setPolicy("env-a", Overrides{Enabled: ptr(scanning)})
		f.seed(k, ScopeShared, "env-a")
		f.run()
		return f, k
	}
	check := func(t *testing.T, f *rematchFix, k Key) {
		t.Helper()
		if n := len(f.hub.requests()); n != 0 {
			t.Errorf("the hub saw %d requests, want none", n)
		}
		res, _, err := f.store.ResultFor(testsupport.Context(t), k, ScopeShared)
		if err != nil || !res.StaleDB || res.Status != StatusScanned || !res.DBBuiltAt.Equal(ingestDBBuilt.Add(-6*time.Hour)) {
			t.Errorf("result = %+v, %v; want it marked stale_db with its build unchanged", res, err)
		}
	}

	t.Run("scanning off", func(t *testing.T) {
		f, k := setup(t, false)
		f.rm.OnPromote(2)
		f.fire(DefaultRematchWindow)
		f.awaitEnded()
		check(t, f, k)
	})

	t.Run("scanning on", func(t *testing.T) {
		f, k := setup(t, true)
		f.rm.OnPromote(2)
		f.fire(DefaultRematchWindow)
		testsupport.Await(t, "an offer of the DB", f.hub.offerCh)
		f.rig.clk.Tick(t, time.Minute)
		f.rig.clk.Tick(t, tunnel.DBInstallWait)
		f.awaitEnded()
		check(t, f, k)
	})
}

func TestRematchEmpty(t *testing.T) {
	f := newRematchFix(t, "env-a")
	f.run()
	f.rm.OnPromote(2)
	f.awaitEnded()
	if n := len(f.hub.requests()); n != 0 {
		t.Errorf("the hub saw %d requests, want none", n)
	}
	if len(f.svc.Live("env-a")) != 0 {
		t.Error("something is queued for a promotion with nothing due")
	}
}

func TestRematchSkipsNoInventory(t *testing.T) {
	f := newRematchFix(t, "env-a")
	without, with := storeKey(1), storeKey(2)
	f.addClassic("env-a", "agent-a", without)
	f.addClassic("env-a", "agent-a", with)
	f.setPolicy("env-a", Overrides{Enabled: ptr(true)})
	f.seed(without, ScopeShared, "env-a", func(in *SaveInput) { in.Inventory = nil })
	f.seed(with, ScopeShared, "env-a")
	f.run()

	f.rm.OnPromote(2)
	f.fire(DefaultRematchWindow)
	f.awaitEnded()
	got := f.rematches()
	if len(got) != 1 || got[0].Call.Request.ConfigDigest != with.Digest {
		t.Errorf("re-matches = %+v, want only the result that has an inventory", got)
	}
	if n := len(f.hub.requests()); n != 1 {
		t.Errorf("the hub saw %d requests, want one", n)
	}
}

func TestRematchScope(t *testing.T) {
	f := newRematchFix(t, "env-a", "env-b")
	shared, own := storeKey(1), storeKey(2)
	for _, k := range []Key{shared, own} {
		f.addClassic("env-a", "agent-a", k)
		f.addClassic("env-b", "agent-b", k)
	}
	f.setPolicy("env-a", Overrides{Enabled: ptr(true)})
	f.setPolicy("env-b", Overrides{Enabled: ptr(true), ShareResults: ptr(false)})
	f.seed(shared, ScopeShared, "env-a")
	f.seed(own, Scope("env-b"), "env-b")
	f.run()

	f.rm.OnPromote(2)
	f.fire(DefaultRematchWindow)
	f.awaitEnded()
	agentOf := map[string]string{}
	for _, c := range f.rematches() {
		agentOf[c.Call.Request.ConfigDigest] = c.Agent
	}
	if len(agentOf) != 2 || agentOf[shared.Digest] != "agent-a" || agentOf[own.Digest] != "agent-b" {
		t.Errorf("re-matched on %v, want the shared result on env-a's agent (env-b does not share) and env-b's own on its own", agentOf)
	}
}
