// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulndb

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/registry/registrytest"
	"github.com/ianglennon/tierplan/proto/dbwire"
	"github.com/ianglennon/tierplan/proto/dbwire/dbwiretest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// schedClock is a clock the test moves. After arms a timer and announces it, so a test that moves the clock knows
// the scheduler is waiting on it and never sleeps to find out.
type schedClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []schedTimer
	armed  chan struct{}
}

type schedTimer struct {
	at time.Time
	ch chan time.Time
}

func newSchedClock(now time.Time) *schedClock {
	return &schedClock{now: now, armed: make(chan struct{}, 4096)}
}

func (c *schedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// After delivers at once for a wait of nothing, as time.After does, and otherwise when Advance reaches it.
func (c *schedClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	if d <= 0 {
		ch <- c.now
	} else {
		c.timers = append(c.timers, schedTimer{at: c.now.Add(d), ch: ch})
	}
	c.armed <- struct{}{}
	return ch
}

// Advance moves the clock on by d and fires every timer that is due.
func (c *schedClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	kept := c.timers[:0]
	for _, t := range c.timers {
		if !t.at.After(c.now) {
			t.ch <- c.now
			continue
		}
		kept = append(kept, t)
	}
	c.timers = kept
}

// schedRig is a Scheduler over a rig whose one registry serves schema 2, on a clock the test moves.
type schedRig struct {
	t     *testing.T
	rg    *rig
	reg   *registrytest.Registry
	clk   *schedClock
	s     *Scheduler
	start time.Time
	blob  dbwiretest.Blob

	ended  chan []Outcome
	inUse  atomic.Bool
	jitter atomic.Int64
	done   chan struct{}
}

// newSchedRig builds the rig. With scanningNil the scheduler's ScanningInUse stays nil, the production default;
// otherwise it reads the rig's inUse flag, which starts false.
func newSchedRig(t *testing.T, scanningNil bool) *schedRig {
	t.Helper()
	r := &schedRig{t: t, blob: dbwiretest.FixtureBlob(t), ended: make(chan []Outcome, 16), reg: registrytest.New(t, registrytest.Options{})}
	publish(r.reg, r.blob)
	r.rg = newRig(t, ep(r.reg))
	r.clk = newSchedClock(r.rg.clock.Now())
	r.start = r.clk.Now()
	r.rg.m.Clock = r.clk.Now
	r.s = &Scheduler{
		Mirror: r.rg.m, Clock: r.clk, Log: discardLog(),
		Settings: r.rg.m.Settings,
		Rand:     func(n int64) int64 { return min(r.jitter.Load(), n-1) },
		Ended:    func(o []Outcome) { r.ended <- o },
	}
	if !scanningNil {
		r.s.ScanningInUse = r.inUse.Load
	}
	r.rg.m.Wake = r.s.Kick
	return r
}

// run starts Run and stops it when the test ends.
func (r *schedRig) run() {
	r.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r.done = make(chan struct{})
	go func() {
		defer close(r.done)
		r.s.Run(ctx)
	}()
	r.t.Cleanup(func() {
		cancel()
		<-r.done
	})
}

// awaitArm waits for the scheduler to arm a wait on the clock.
func (r *schedRig) awaitArm() {
	r.t.Helper()
	testsupport.Await(r.t, "the scheduler to arm its next wait", r.clk.armed)
}

func (r *schedRig) awaitEnded() []Outcome {
	r.t.Helper()
	return testsupport.Await(r.t, "a refresh round to end", r.ended)
}

// requireNoRound fails when a round has ended that the test did not take.
func (r *schedRig) requireNoRound() {
	r.t.Helper()
	select {
	case o := <-r.ended:
		r.t.Fatalf("a round ran: %+v", o)
	default:
	}
}

func (r *schedRig) setInterval(d time.Duration) {
	r.rg.mu.Lock()
	defer r.rg.mu.Unlock()
	r.rg.settings.Interval = d
}

func (r *schedRig) requireNext(want time.Time) {
	r.t.Helper()
	got, ok := r.s.NextCheck()
	if !ok || !got.Equal(want) {
		r.t.Fatalf("NextCheck = %v, %v, want %v", got, ok, want)
	}
}

func TestSchedulerDoesNothingWhileScanningIsNotInUse(t *testing.T) {
	r := newSchedRig(t, true)
	r.run()
	// The default predicate answers false: several intervals pass and nothing reaches the registry.
	for range 5 {
		r.awaitArm()
		r.clk.Advance(DefaultInterval + time.Hour)
	}
	r.awaitArm()
	if got := r.reg.Heads() + r.reg.Gets() + r.reg.BlobGets(); got != 0 {
		t.Fatalf("the registry was asked %d times although scanning is not in use", got)
	}
	r.requireNoRound()
	if next, ok := r.s.NextCheck(); ok {
		t.Fatalf("NextCheck = %v while scanning is not in use, want none", next)
	}
	if _, ok := r.rg.m.Latest(2); ok {
		t.Fatal("a DB was mirrored although scanning is not in use")
	}
}

func TestSchedulerFirstRoundIsAtOnceWithJitterWhenNeverChecked(t *testing.T) {
	r := newSchedRig(t, false)
	r.inUse.Store(true)
	r.jitter.Store(int64(7 * time.Minute))
	// An agent reported schema 3 before the server started; its tag exists upstream.
	r.rg.m.NoteSchema(3)
	r.rg.m.Wait()
	publish3(r, r.blob)
	r.run()

	r.awaitArm()
	r.requireNext(r.start.Add(7 * time.Minute))
	r.clk.Advance(7 * time.Minute)
	out := r.awaitEnded()
	if len(out) != 2 || out[0].State != OutcomePromoted || out[1].State != OutcomePromoted {
		t.Fatalf("the round's outcomes = %+v, want schemas 2 and 3 both refreshed", out)
	}
	if got, ok := r.rg.m.Latest(2); !ok || got.Digest != r.blob.Digest {
		t.Fatalf("Latest(2) = %+v, %v", got, ok)
	}
}

// publish3 makes tag 3 name a schema 3 build of the registry's repository.
func publish3(r *schedRig, _ dbwiretest.Blob) {
	b3 := dbwiretest.BuildBlob(r.t, dbwiretest.Options{Version: 3})
	r.reg.SetTag(trivyRepoPath, "3", registrytest.Artifact(ArtifactMediaType, b3.Bytes))
}

func TestSchedulerFirstRoundIsOneIntervalAfterTheLastCheckAndNeverCatchesUp(t *testing.T) {
	r := newSchedRig(t, false)
	r.inUse.Store(true)
	r.jitter.Store(int64(7 * time.Minute))
	ctx := testsupport.Context(t)
	if err := r.rg.ss.Ensure(ctx, 2); err != nil {
		t.Fatal(err)
	}
	if err := r.rg.ss.RecordCheck(ctx, 2, upstreamRef(ep(r.reg)), r.blob.Digest, r.start.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	r.run()

	r.awaitArm()
	r.requireNext(r.start.Add(4*time.Hour + 7*time.Minute))
	r.clk.Advance(4 * time.Hour)
	if got := r.reg.Heads(); got != 0 {
		t.Fatalf("the registry was asked %d times before the round was due", got)
	}
	r.clk.Advance(7 * time.Minute)
	r.awaitEnded()
	r.awaitArm()
	next := r.start.Add(4*time.Hour + 7*time.Minute)
	r.requireNext(next.Add(DefaultInterval + 7*time.Minute))
	heads := r.reg.Heads()

	// The clock jumps three intervals: one round runs, not the three that were missed.
	r.clk.Advance(3 * DefaultInterval)
	r.awaitEnded()
	r.awaitArm()
	r.requireNoRound()
	if got := r.reg.Heads(); got <= heads {
		t.Fatalf("no round asked the registry after the jump (%d before, %d after)", heads, got)
	}
	r.requireNext(r.clk.Now().Add(DefaultInterval + 7*time.Minute))
}

func TestSchedulerNextRoundReadsTheIntervalSettingAgain(t *testing.T) {
	r := newSchedRig(t, false)
	r.inUse.Store(true)
	r.jitter.Store(int64(3 * time.Minute))
	r.setInterval(2 * time.Hour)
	r.run()

	r.awaitArm()
	r.clk.Advance(3 * time.Minute)
	r.awaitEnded()
	r.awaitArm()
	first := r.clk.Now()
	r.requireNext(first.Add(2*time.Hour + 3*time.Minute))

	r.setInterval(time.Hour)
	r.clk.Advance(2*time.Hour + 3*time.Minute)
	r.awaitEnded()
	r.awaitArm()
	r.requireNext(r.clk.Now().Add(time.Hour + 3*time.Minute))
}

func TestSchedulerRefreshNowIgnoresScanningAndJoinsARunningRound(t *testing.T) {
	r := newSchedRig(t, true)
	// A registry that holds its blob half way, so a round is in flight until the test lets it go.
	f := newFakeUpstream(t)
	f.serveBlob(r.blob)
	f.setMode(false, true)
	r.rg.eps = map[string]endpoint{f.endpoint().host: f.endpoint()}
	r.rg.m.Defaults = []string{f.endpoint().host + "/" + trivyRepoPath}
	ctx := testsupport.Context(t)

	running, err := r.s.RefreshNow(ctx)
	if err != nil || running {
		t.Fatalf("RefreshNow = %v, %v, want a round started", running, err)
	}
	testsupport.Await(t, "the download to reach its held half way", f.reached)
	if running, err := r.s.RefreshNow(ctx); err != nil || !running {
		t.Fatalf("a second RefreshNow = %v, %v, want it to join the running round", running, err)
	}
	close(f.release)
	out := r.awaitEnded()
	if len(out) != 1 || out[0].State != OutcomePromoted {
		t.Fatalf("outcomes = %+v, want the one promotion although scanning is not in use", out)
	}
	if n := f.blobGets.Load(); n != 1 {
		t.Fatalf("blob GETs = %d, want 1 for two calls", n)
	}
	r.requireNoRound()

	// The round is over: the next call starts a new one.
	if running, err := r.s.RefreshNow(ctx); err != nil || running {
		t.Fatalf("a RefreshNow after the round = %v, %v, want a new round", running, err)
	}
	if out := r.awaitEnded(); len(out) != 1 || out[0].State != OutcomeUnchanged {
		t.Fatalf("outcomes = %+v, want the HEAD check to find nothing new", out)
	}
}

func TestSchedulerKickRunsARoundSoonOnlyWhileScanningIsInUse(t *testing.T) {
	r := newSchedRig(t, false)
	r.jitter.Store(int64(2 * time.Minute))
	ctx := testsupport.Context(t)
	// The DB was checked a moment ago, so the next round is far away.
	if err := r.rg.ss.Ensure(ctx, 2); err != nil {
		t.Fatal(err)
	}
	if err := r.rg.ss.RecordCheck(ctx, 2, upstreamRef(ep(r.reg)), r.blob.Digest, r.start); err != nil {
		t.Fatal(err)
	}
	publish3(r, r.blob)
	r.run()
	r.awaitArm()

	// Scanning is not in use: a report of a new schema wakes the scheduler and it does nothing.
	r.rg.m.NoteSchema(3)
	r.rg.m.Wait()
	r.awaitArm()
	if got := r.reg.Heads(); got != 0 {
		t.Fatalf("the registry was asked %d times by a kick while scanning is not in use", got)
	}
	r.requireNoRound()

	// Scanning is in use: the next kick runs a round at once plus the jitter.
	r.inUse.Store(true)
	r.s.Kick()
	r.awaitArm()
	r.requireNext(r.start.Add(2 * time.Minute))
	r.clk.Advance(2 * time.Minute)
	out := r.awaitEnded()
	if len(out) != 2 || out[1].State != OutcomePromoted {
		t.Fatalf("outcomes = %+v, want schemas 2 and 3 refreshed after the kick", out)
	}
}

func TestSchedulerDropsTheSchemasNoAgentReportedAfterTheRound(t *testing.T) {
	r := newSchedRig(t, false)
	r.inUse.Store(true)
	ctx := testsupport.Context(t)
	r.rg.m.NoteSchema(3)
	r.rg.m.Wait()
	if _, ok, _ := r.rg.ss.Get(ctx, 3); !ok {
		t.Fatal("the report of schema 3 was not recorded")
	}
	// 15 days pass with no report of schema 3.
	r.clk.Advance(SchemaTTL + 24*time.Hour)
	r.run()

	// Never checked, and no jitter: the first round is due at once.
	r.awaitArm()
	out := r.awaitEnded()
	if len(out) != 1 || out[0].Ref != upstreamRef(ep(r.reg)) {
		t.Fatalf("outcomes = %+v, want only the default schema refreshed", out)
	}
	if _, ok, _ := r.rg.ss.Get(ctx, 3); ok {
		t.Fatal("schema 3 was not dropped after the round")
	}
	rows, err := r.rg.ss.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var schemas []int
	for _, row := range rows {
		schemas = append(schemas, row.Schema)
	}
	if !slices.Equal(schemas, []int{2}) {
		t.Fatalf("state rows = %v, want only schema 2", schemas)
	}
}

// TestSchedulerFirstFetchPending: a scan waits for the mirror's first DB only while a fetch runs or the next round
// is due within DefaultJitter, as after scanning is turned on. A schema never checked whose next round is hours
// away, or with no round scheduled, is not pending (round-2 review WR-02 of the v0.3.0 first-pass fix).
func TestSchedulerFirstFetchPending(t *testing.T) {
	rg := newRig(t)
	clk := newSchedClock(rg.clock.Now())
	s := &Scheduler{Mirror: rg.m, Clock: clk, Log: discardLog()}
	now := clk.Now()

	if s.FirstFetchPending(2) {
		t.Error("pending with no round scheduled (scanning not in use), want not pending")
	}
	inUse := &atomic.Bool{}
	s.ScanningInUse = inUse.Load
	inUse.Store(true)
	if !s.FirstFetchPending(2) {
		t.Error("not pending just after scanning was turned on, before Run looked, want pending")
	}
	s.setNext(now.Add(DefaultJitter), true)
	if !s.FirstFetchPending(2) {
		t.Error("not pending with the first round due within the jitter, want pending")
	}
	s.setNext(now.Add(6*time.Hour), true)
	if s.FirstFetchPending(2) {
		t.Error("pending with the next round six hours away, want not pending")
	}
	rg.m.mu.Lock()
	rg.m.calls = map[int]*call{2: {done: make(chan struct{})}}
	rg.m.mu.Unlock()
	if !s.FirstFetchPending(2) {
		t.Error("not pending while a refresh of the schema runs, want pending")
	}
	rg.m.mu.Lock()
	rg.m.calls = nil
	rg.m.mu.Unlock()

	if err := rg.ss.Ensure(context.Background(), 2); err != nil {
		t.Fatal(err)
	}
	if err := rg.ss.RecordFailure(context.Background(), 2, "ref", dbwire.ErrFetchFailed, "no route", now); err != nil {
		t.Fatal(err)
	}
	s.setNext(now.Add(time.Minute), true)
	if s.FirstFetchPending(2) {
		t.Error("pending after the first fetch failed, want not pending even with a round due")
	}
}
