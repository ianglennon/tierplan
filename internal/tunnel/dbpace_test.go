// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package tunnel

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// The sender's pacer (plan 31-09, D-04, D-06) with the law the maintainer chose at the
// 31-01 checkpoint: a ping-RTT AIMD whose additive step is clamp(rate/8, 16 KiB/s,
// 256 KiB/s). Every test runs inside testing/synctest, where the clock is fake and only
// moves when every goroutine is blocked, with a fake pinger. None of them opens a
// connection (Pitfall 5).

const (
	kib = 1 << 10
	mib = 1 << 20
)

// advance moves the fake clock of the bubble forward by d.
func advance(d time.Duration) {
	t := time.NewTimer(d) // wall-clock: synctest's fake clock; no real time passes
	<-t.C
}

// pingScript is a fake pinger that answers from a list, then with its last answer.
type pingScript struct {
	mu    sync.Mutex
	rtts  []time.Duration
	err   error
	calls int
}

func (f *pingScript) ping(context.Context) (time.Duration, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := f.calls
	f.calls++
	if f.err != nil {
		return 0, f.err
	}
	return f.rtts[min(i, len(f.rtts)-1)], nil
}

func (f *pingScript) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// testPacer is a pacer on the bubble's clock whose ceiling the test sets.
func testPacer(ceiling *atomic.Int64, ping func(context.Context) (time.Duration, error)) *pacer {
	return newPacer(time.Now, sleepCtx, ping, func() int64 { return ceiling.Load() })
}

func ceilingOf(v int64) *atomic.Int64 {
	var c atomic.Int64
	c.Store(v)
	return &c
}

func TestPacerTakesTheBaseFromTheMinimumOfThreePings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &pingScript{rtts: []time.Duration{40 * time.Millisecond, 25 * time.Millisecond, 90 * time.Millisecond, 5 * time.Millisecond}}
		p := testPacer(ceilingOf(4*mib), f.ping)
		if err := p.start(t.Context()); err != nil {
			t.Fatal(err)
		}
		if f.count() != BasePings || BasePings != 3 {
			t.Errorf("start took %d pings, want %d (3)", f.count(), BasePings)
		}
		if p.base != 25*time.Millisecond {
			t.Errorf("the base is %v, want the minimum of the three, 25ms", p.base)
		}
		if got := p.currentRate(); got != SlowStartFrom || SlowStartFrom != 128*kib {
			t.Errorf("the rate starts at %v, want 128 KiB/s", got)
		}

		// A ceiling below the start rate holds it down from the first byte.
		low := testPacer(ceilingOf(100*kib), f.ping)
		if err := low.start(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := low.currentRate(); got != 100*kib {
			t.Errorf("under a 100 KiB/s ceiling the rate starts at %v, want 100 KiB/s", got)
		}

		broken := testPacer(ceilingOf(4*mib), (&pingScript{err: errors.New("the session is gone")}).ping)
		if err := broken.start(t.Context()); err == nil {
			t.Error("start with a pinger that fails returned no error")
		}
	})
}

func TestPacerSlowStartDoublesEverySecondSampleUpToTheCeiling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &pingScript{rtts: []time.Duration{20 * time.Millisecond}}
		p := testPacer(ceilingOf(1*mib), f.ping)
		if err := p.start(t.Context()); err != nil {
			t.Fatal(err)
		}
		// A sample every second; the rate doubles when 2 s have passed since it last did.
		for _, step := range []struct {
			at   time.Duration // seconds since start
			want float64
		}{
			{1, 128 * kib}, {2, 256 * kib}, {3, 256 * kib}, {4, 512 * kib}, {5, 512 * kib}, {6, 1 * mib}, {8, 1 * mib}, {10, 1 * mib},
		} {
			advance(step.at*time.Second - time.Duration(time.Since(p.startedAt))) // wall-clock: synctest's fake clock, so time.Since is exact and no real time passes
			p.sample(20 * time.Millisecond)
			if got := p.currentRate(); got != step.want {
				t.Fatalf("after %v of uninflated samples the rate is %v KiB/s, want %v", step.at*time.Second, got/kib, step.want/kib)
			}
		}
	})
}

func TestPacerHalvesOnInflationNeverBelowTheFloor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			base, rtt time.Duration
			inflated  bool
		}{
			// The threshold is base + max(100 ms, base/2), and a sample must be above it.
			{"a short base: at the threshold", 20 * time.Millisecond, 120 * time.Millisecond, false},
			{"a short base: above the threshold", 20 * time.Millisecond, 121 * time.Millisecond, true},
			{"a long base: at the threshold", 400 * time.Millisecond, 600 * time.Millisecond, false},
			{"a long base: above the threshold", 400 * time.Millisecond, 601 * time.Millisecond, true},
			{"a long base: the short threshold would trip", 400 * time.Millisecond, 520 * time.Millisecond, false},
		} {
			p := testPacer(ceilingOf(4*mib), (&pingScript{rtts: []time.Duration{tc.base}}).ping)
			if err := p.start(t.Context()); err != nil {
				t.Fatal(err)
			}
			p.slowStart, p.rate = false, 1*mib
			p.sample(tc.rtt)
			want := float64(1*mib + 128*kib) // an uninflated sample adds rate/8
			if tc.inflated {
				want = 512 * kib
			}
			if got := p.currentRate(); got != want {
				t.Errorf("%s: the rate is %v KiB/s, want %v", tc.name, got/kib, want/kib)
			}
		}

		// Halving stops at the 16 KiB/s floor.
		p := testPacer(ceilingOf(4*mib), (&pingScript{rtts: []time.Duration{20 * time.Millisecond}}).ping)
		if err := p.start(t.Context()); err != nil {
			t.Fatal(err)
		}
		p.slowStart, p.rate = false, 40*kib
		for i, want := range []float64{20 * kib, 16 * kib, 16 * kib, 16 * kib} {
			p.sample(time.Second)
			if got := p.currentRate(); got != want || PaceFloor != 16*kib {
				t.Fatalf("after %d inflated samples the rate is %v KiB/s, want %v (floor 16)", i+1, got/kib, want/kib)
			}
		}

		// The first inflation ends slow start for good: an uninflated sample then adds a
		// step instead of doubling, however long it has been.
		q := testPacer(ceilingOf(4*mib), (&pingScript{rtts: []time.Duration{20 * time.Millisecond}}).ping)
		if err := q.start(t.Context()); err != nil {
			t.Fatal(err)
		}
		q.sample(time.Second) // 128 -> 64 KiB/s
		advance(10 * time.Second)
		q.sample(20 * time.Millisecond)
		if got := q.currentRate(); got != 80*kib {
			t.Errorf("after an inflation and a calm sample the rate is %v KiB/s, want 80 (64 plus the 16 KiB/s minimum step)", got/kib)
		}
	})
}

// The additive step is clamp(rate/8, 16 KiB/s, 256 KiB/s) (31-01, Decisions item 2).
func TestPacerAddsTheScaledStepWithItsMinimumAndItsCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		if PaceStepMin != 16*kib || PaceStep != 256*kib || PaceStepDivisor != 8 {
			t.Fatalf("the step is clamp(rate/%d, %d, %d), want clamp(rate/8, 16 KiB/s, 256 KiB/s)", PaceStepDivisor, PaceStepMin, PaceStep)
		}
		for _, tc := range []struct {
			rate, add float64
			why       string
		}{
			{16 * kib, 16 * kib, "rate/8 is 2 KiB/s, so the minimum step"},
			{64 * kib, 16 * kib, "rate/8 is 8 KiB/s, so the minimum step"},
			{128 * kib, 16 * kib, "rate/8 is exactly the minimum"},
			{136 * kib, 17 * kib, "rate/8 is just above the minimum"},
			{256 * kib, 32 * kib, "rate/8"},
			{1 * mib, 128 * kib, "rate/8"},
			{2 * mib, 256 * kib, "rate/8 is exactly the cap"},
			{2*mib + 8*kib, 256 * kib, "rate/8 is just above the cap"},
			{3 * mib, 256 * kib, "rate/8 is 384 KiB/s, so the cap"},
		} {
			p := testPacer(ceilingOf(8*mib), (&pingScript{rtts: []time.Duration{20 * time.Millisecond}}).ping)
			if err := p.start(t.Context()); err != nil {
				t.Fatal(err)
			}
			p.slowStart, p.rate = false, tc.rate
			p.sample(20 * time.Millisecond)
			if got := p.currentRate() - tc.rate; got != tc.add {
				t.Errorf("at %v KiB/s the step is %v KiB/s, want %v (%s)", tc.rate/kib, got/kib, tc.add/kib, tc.why)
			}
		}

		// The ceiling still caps the sum.
		p := testPacer(ceilingOf(4*mib), (&pingScript{rtts: []time.Duration{20 * time.Millisecond}}).ping)
		if err := p.start(t.Context()); err != nil {
			t.Fatal(err)
		}
		p.slowStart, p.rate = false, 4*mib-100*kib
		p.sample(20 * time.Millisecond)
		if got := p.currentRate(); got != 4*mib {
			t.Errorf("near the ceiling the rate is %v KiB/s, want the 4096 KiB/s ceiling", got/kib)
		}
	})
}

func TestPacerWaitTakesPieceOverRateOfTheClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := testPacer(ceilingOf(4*mib), (&pingScript{rtts: []time.Duration{20 * time.Millisecond}}).ping)
		if err := p.start(t.Context()); err != nil {
			t.Fatal(err)
		}
		if p.piece() != PacePiece || PacePiece != 32*kib {
			t.Fatalf("the piece is %d bytes, want 32 KiB", p.piece())
		}
		// 32 KiB at 128 KiB/s is 250 ms, and four of them in a row are a second.
		t0 := time.Now()
		for range 4 {
			before := time.Now()
			if err := p.wait(t.Context(), PacePiece); err != nil {
				t.Fatal(err)
			}
			if got := time.Since(before); got != 250*time.Millisecond { // wall-clock: synctest's fake clock, so time.Since is exact and no real time passes
				t.Fatalf("a 32 KiB piece at 128 KiB/s took %v, want 250ms", got)
			}
		}
		if got := time.Since(t0); got != time.Second { // wall-clock: synctest's fake clock, so time.Since is exact and no real time passes
			t.Errorf("four pieces took %v, want 1s", got)
		}

		// The time a write itself took counts: 100 ms spent writing leaves 150 ms to wait.
		advance(100 * time.Millisecond)
		before := time.Now()
		if err := p.wait(t.Context(), PacePiece); err != nil {
			t.Fatal(err)
		}
		if got := time.Since(before); got != 150*time.Millisecond { // wall-clock: synctest's fake clock, so time.Since is exact and no real time passes
			t.Errorf("a piece after 100ms of writing waited %v, want 150ms", got)
		}
	})
}

func TestPacerCeilingFallsToTheTrickleWithinOnePieceAndRises(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ceiling := ceilingOf(1 * mib)
		p := testPacer(ceiling, (&pingScript{rtts: []time.Duration{20 * time.Millisecond}}).ping)
		if err := p.start(t.Context()); err != nil {
			t.Fatal(err)
		}
		p.slowStart, p.rate = false, 1*mib
		took := func() time.Duration {
			before := time.Now()
			if err := p.wait(t.Context(), PacePiece); err != nil {
				t.Fatal(err)
			}
			return time.Since(before) // wall-clock: synctest's fake clock, so time.Since is exact and no real time passes
		}
		if got := took(); got != 31250*time.Microsecond {
			t.Fatalf("a piece at 1 MiB/s took %v, want 31.25ms", got)
		}
		// A shell opens: the very next piece is paced at the trickle.
		ceiling.Store(TrickleCeiling)
		if got := took(); got != 125*time.Millisecond {
			t.Fatalf("the next piece took %v, want 125ms (32 KiB at 256 KiB/s)", got)
		}
		p.sample(20 * time.Millisecond)
		if got := p.currentRate(); got != TrickleCeiling {
			t.Fatalf("the rate under the trickle is %v KiB/s, want 256", got/kib)
		}
		// The last interactive stream closes: the law climbs again by its step.
		ceiling.Store(4 * mib)
		p.sample(20 * time.Millisecond)
		if got := p.currentRate(); got != 288*kib {
			t.Fatalf("the first sample after the trickle gives %v KiB/s, want 288 (256 plus the step of 32)", got/kib)
		}
		p.sample(20 * time.Millisecond)
		if got := p.currentRate(); got != 324*kib {
			t.Fatalf("the second sample gives %v KiB/s, want 324 (288 plus the step of 36)", got/kib)
		}
	})
}

func TestPacerWaitEndsAtOnceWhenTheContextIsCancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := testPacer(ceilingOf(4*mib), (&pingScript{rtts: []time.Duration{20 * time.Millisecond}}).ping)
		if err := p.start(t.Context()); err != nil {
			t.Fatal(err)
		}
		p.slowStart, p.rate = false, PaceFloor // a 32 KiB piece would take 2 s

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		before := time.Now()
		if err := p.wait(ctx, PacePiece); !errors.Is(err, context.Canceled) {
			t.Errorf("wait on a cancelled context = %v, want context.Canceled", err)
		}
		if got := time.Since(before); got != 0 { // wall-clock: synctest's fake clock, so time.Since is exact and no real time passes
			t.Errorf("wait on a cancelled context took %v, want no time", got)
		}

		// Cancelled while asleep.
		ctx, cancel = context.WithCancel(t.Context())
		done := make(chan error, 1)
		before = time.Now()
		go func() { done <- p.wait(ctx, PacePiece) }()
		advance(100 * time.Millisecond)
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("wait cancelled while asleep = %v, want context.Canceled", err)
		}
		if got := time.Since(before); got != 100*time.Millisecond { // wall-clock: synctest's fake clock, so time.Since is exact and no real time passes
			t.Errorf("wait cancelled after 100ms returned after %v", got)
		}
	})
}

// run samples the link once a second, and a ping that fails is an inflated sample.
func TestPacerRunSamplesEverySecond(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &pingScript{rtts: []time.Duration{20 * time.Millisecond}}
		p := testPacer(ceilingOf(4*mib), f.ping)
		ctx, cancel := context.WithCancel(t.Context())
		if err := p.start(ctx); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { defer close(done); p.run(ctx) }()

		advance(time.Second)
		synctest.Wait()
		if f.count() != BasePings+1 || p.currentRate() != 128*kib {
			t.Errorf("after 1s: %d pings, %v KiB/s; want %d pings and 128", f.count(), p.currentRate()/kib, BasePings+1)
		}
		advance(time.Second)
		synctest.Wait()
		if f.count() != BasePings+2 || p.currentRate() != 256*kib {
			t.Errorf("after 2s: %d pings, %v KiB/s; want %d pings and 256", f.count(), p.currentRate()/kib, BasePings+2)
		}
		f.mu.Lock()
		f.err = errors.New("no pong")
		f.mu.Unlock()
		advance(time.Second)
		synctest.Wait()
		if got := p.currentRate(); got != 128*kib {
			t.Errorf("after a ping that failed the rate is %v KiB/s, want 128 (an inflated sample halves it)", got/kib)
		}
		cancel()
		<-done
		n := f.count()
		advance(10 * time.Second)
		if f.count() != n {
			t.Errorf("run kept pinging after its context ended: %d pings, then %d", n, f.count())
		}
	})
}

// The ceiling may reach the database, and the data path asks for it at every piece, so
// the pacer never reads it under its own lock (B-WR-05): a slow read would stall every
// other caller of the pacer for as long as it took.
func TestPacerReadsTheCeilingOutsideItsLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &pingScript{rtts: []time.Duration{10 * time.Millisecond}}
		var p *pacer
		var reads atomic.Int32
		var heldDuringRead atomic.Bool
		p = newPacer(time.Now, sleepCtx, f.ping, func() int64 {
			reads.Add(1)
			if p.mu.TryLock() {
				p.mu.Unlock()
			} else {
				heldDuringRead.Store(true)
			}
			return 4 * mib
		})
		if err := p.start(t.Context()); err != nil {
			t.Fatal(err)
		}
		p.step(false)
		p.step(true)
		if err := p.wait(t.Context(), PacePiece); err != nil {
			t.Fatal(err)
		}
		if reads.Load() < 3 {
			t.Fatalf("the ceiling was read %d times by start, step and wait, want at least 3", reads.Load())
		}
		if heldDuringRead.Load() {
			t.Error("the ceiling was read while the pacer's lock was held")
		}
	})
}

// The settings behind the ceiling are read at most once a second, however many pieces
// ask (B-WR-05), and a later change applies once the second is over.
func TestCachedDBSettingsReadsOncePerSecond(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	var reads int
	cur := DBSyncSettings{Ceiling: 1 * mib}
	get := cachedDBSettings(func() time.Time { return now }, func() DBSyncSettings { reads++; return cur })
	for range 500 {
		if got := get().Ceiling; got != 1*mib {
			t.Fatalf("the ceiling is %d, want %d", got, 1*mib)
		}
	}
	if reads != 1 {
		t.Fatalf("500 asks within the second read the settings %d times, want 1", reads)
	}
	cur.Ceiling = 2 * mib
	now = now.Add(dbSettingsTTL - time.Nanosecond)
	if got := get().Ceiling; got != 1*mib || reads != 1 {
		t.Fatalf("just before the second ends: ceiling %d after %d reads, want the cached %d after 1", got, reads, 1*mib)
	}
	now = now.Add(time.Nanosecond)
	if got := get().Ceiling; got != 2*mib || reads != 2 {
		t.Fatalf("once the second is over: ceiling %d after %d reads, want the new %d after 2", got, reads, 2*mib)
	}
}

// The ceiling the session's pacer reads is the settings' ceiling, and the trickle while
// a shell or a log follow is open (D-06).
func TestPacerCeilingReadsInteractiveOpen(t *testing.T) {
	s := &Session{interactive: make(chan struct{}, MaxInteractiveStreams)}
	ceiling := int64(4 * mib)
	p := newSessionPacer(s, func() DBSyncSettings { return DBSyncSettings{Ceiling: ceiling} })
	if got := p.ceiling(); got != 4*mib {
		t.Fatalf("with nothing open the ceiling is %d, want the settings' %d", got, 4*mib)
	}
	if !s.acquireInteractive() {
		t.Fatal("could not open an interactive stream")
	}
	if got := p.ceiling(); got != TrickleCeiling {
		t.Fatalf("with a shell open the ceiling is %d, want the trickle %d", got, TrickleCeiling)
	}
	if !s.acquireInteractive() {
		t.Fatal("could not open a second interactive stream")
	}
	s.releaseInteractive()
	if got := p.ceiling(); got != TrickleCeiling {
		t.Fatalf("with one of two still open the ceiling is %d, want the trickle", got)
	}
	s.releaseInteractive()
	if got := p.ceiling(); got != 4*mib {
		t.Fatalf("with the last closed the ceiling is %d, want the settings' %d again", got, 4*mib)
	}
	// The trickle never lifts a ceiling the settings put lower.
	ceiling = 100 * kib
	s.acquireInteractive()
	if got := p.ceiling(); got != 100*kib {
		t.Fatalf("under a 100 KiB/s setting with a shell open the ceiling is %d, want 100 KiB/s", got)
	}
}
