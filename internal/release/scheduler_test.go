// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/regclient/regclient/types/errs"
	"github.com/sigstore/sigstore-go/pkg/root"

	"github.com/ianglennon/tierplan/internal/release/releasetest"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// schedClock is a clock the test moves. After arms a timer and announces how long it is for, the
// limit of a round apart from the rest, so that a test knows what is waited for and never sleeps to
// find out.
type schedClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []schedTimer
	waits  chan time.Duration
	limits chan time.Duration
}

type schedTimer struct {
	at time.Time
	ch chan time.Time
}

func newSchedClock() *schedClock {
	return &schedClock{
		now:   time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC),
		waits: make(chan time.Duration, 4096), limits: make(chan time.Duration, 4096),
	}
}

func (c *schedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// After delivers at once for a wait of nothing, and otherwise when advance reaches it.
func (c *schedClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	if d <= 0 {
		ch <- c.now
	} else {
		c.timers = append(c.timers, schedTimer{at: c.now.Add(d), ch: ch})
	}
	if d == roundLimit {
		c.limits <- d
	} else {
		c.waits <- d
	}
	return ch
}

// advance moves the clock on by d and fires every timer that is due.
func (c *schedClock) advance(d time.Duration) {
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

// schedRig is a service and its scheduler over the fakes of the source and the verifier, on a clock
// the test moves. It sends nothing but the requests for release notes, which GitHub does not know
// here, unless the test takes the fake source away.
type schedRig struct {
	t         *testing.T
	s         *Service
	scheduler *Scheduler
	clock     *schedClock
	source    *releasetest.Source
	ends      chan Outcome
	off       atomic.Bool
	// jitter is what the scheduler draws next.
	jitter atomic.Int64
}

func newSchedRig(t *testing.T, version string) *schedRig {
	t.Helper()
	r := &schedRig{
		t: t, clock: newSchedClock(), source: releasetest.NewSource(ErrNoTag, "v0.4.0"), ends: make(chan Outcome, 64),
	}
	r.s = New(Options{
		Store: newTestStore(t), Version: version, SourceURL: repositoryURL, Clock: r.clock,
		Enabled:   func() bool { return !r.off.Load() },
		Transport: notesOnly(t, releasetest.NewRegistry().RoundTrip),
		Log:       slog.New(slog.DiscardHandler),
		Ended:     func(o Outcome) { r.ends <- o },
	})
	r.s.source = func(context.Context) Source { return r.source }
	r.s.verifier = releasetest.NewVerifier(ErrUnverified)
	r.s.trust = trustFunc(func(context.Context) (root.TrustedMaterial, error) { return nil, nil })
	r.scheduler = &Scheduler{Service: r.s, Rand: func(n int64) int64 {
		if n != int64(Jitter)+1 {
			t.Errorf("the jitter is drawn below %d, want %d so that both ends can be drawn", n, int64(Jitter)+1)
		}
		return r.jitter.Load()
	}}
	return r
}

// serve starts the loop that makes the rounds, and schedule the scheduler. Each ends with the
// returned function, which waits for it, and with the test.
func (r *schedRig) serve() (stop func()) { return r.start(r.s.Run) }

func (r *schedRig) schedule() (stop func()) { return r.start(r.scheduler.Run) }

func (r *schedRig) run() {
	r.t.Helper()
	r.serve()
	r.schedule()
}

func (r *schedRig) start(run func(context.Context)) func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		run(ctx)
	}()
	stop := func() {
		r.t.Helper()
		cancel()
		testsupport.Await(r.t, "Run to return", done)
	}
	r.t.Cleanup(stop)
	return stop
}

// waitsFor reads the waits that are armed until one of d is.
func (r *schedRig) waitsFor(d time.Duration) {
	r.t.Helper()
	for testsupport.Await(r.t, "a wait of "+d.String(), r.clock.waits) != d {
		continue
	}
}

func (r *schedRig) awaitRound() Outcome {
	r.t.Helper()
	return testsupport.Await(r.t, "a round to end", r.ends)
}

// rounds is how many rounds have asked for the tags.
func (r *schedRig) rounds() int {
	n := 0
	for _, call := range r.source.Calls() {
		if call == releasetest.StepTags+" "+ServerRepository {
			n++
		}
	}
	return n
}

func (r *schedRig) state() State {
	r.t.Helper()
	st, err := r.s.State(testsupport.Context(r.t))
	if err != nil {
		r.t.Fatal(err)
	}
	return st
}

// quiet wants n rounds begun so far and none waiting or running. Read it after a wait of the
// scheduler: by then it has asked for whatever it was going to ask for.
func (r *schedRig) quiet(n int) {
	r.t.Helper()
	if r.state().Checking || r.rounds() != n {
		r.t.Fatalf("%d rounds begun, checking %v; want %d and none under way", r.rounds(), r.state().Checking, n)
	}
}

// checked stores a successful check that ended at from now.
func (r *schedRig) checked(from time.Duration) {
	r.t.Helper()
	if err := r.s.store.Q.SaveReleaseCheck(testsupport.Context(r.t),
		sqlc.SaveReleaseCheckParams{CheckedAt: r.clock.Now().Add(from).UnixNano()}); err != nil {
		r.t.Fatal(err)
	}
}

// hold makes the n-th call of the step wait, without looking at its round's context, until release.
func (r *schedRig) hold(step string, n int) (entered <-chan struct{}, release func()) {
	arrived, gate := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	hook := func(s string) error {
		if s == step && int(calls.Add(1)) == n {
			close(arrived)
			<-gate
		}
		return nil
	}
	if step == releasetest.StepVerify {
		verifier := releasetest.NewVerifier(ErrUnverified)
		verifier.Before(hook)
		r.s.verifier = verifier
	} else {
		r.source.Before(hook)
	}
	var once sync.Once
	release = func() { once.Do(func() { close(gate) }) }
	r.t.Cleanup(release)
	return arrived, release
}

// heldSource is the fake source whose first list of tags does not come: it answers when the round's
// context ends, with that context's error or with answer.
type heldSource struct {
	*releasetest.Source
	entered chan struct{}
	answer  error
	calls   *atomic.Int32
}

func (h heldSource) Tags(ctx context.Context, repository string) ([]string, error) {
	tags, err := h.Source.Tags(ctx, repository)
	if h.calls.Add(1) != 1 {
		return tags, err
	}
	close(h.entered)
	<-ctx.Done()
	if h.answer != nil {
		return nil, h.answer
	}
	return nil, ctx.Err()
}

// holdTags puts a heldSource in the rig's place.
func (r *schedRig) holdTags(answer error) <-chan struct{} {
	h := heldSource{Source: r.source, entered: make(chan struct{}), answer: answer, calls: &atomic.Int32{}}
	r.s.source = func(context.Context) Source { return h }
	return h.entered
}

// TestSchedulerFirstDue is when the first round after a start is due, and the one after it (D-02).
func TestSchedulerFirstDue(t *testing.T) {
	const drawn = 3 * time.Minute
	for _, tc := range []struct {
		name string
		// checked is when the stored check ended, from now; zero is never.
		checked time.Duration
		// first is how long the first round is away, the jitter left out.
		first time.Duration
	}{
		{"never checked", 0, 0},
		{"checked 2 hours ago", -2 * time.Hour, 4 * time.Hour},
		{"checked 6 hours ago", -Interval, 0},
		{"checked a week ago", -7 * 24 * time.Hour, 0},
		{"checked in the future, the clock was set back", time.Hour, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSchedRig(t, "v0.3.0")
			r.jitter.Store(int64(drawn))
			if tc.checked != 0 {
				r.checked(tc.checked)
			}
			r.run()

			r.waitsFor(tc.first + drawn)
			r.quiet(0)
			r.clock.advance(tc.first + drawn - time.Nanosecond)
			r.quiet(0)
			// Due at exactly now runs, once.
			r.clock.advance(time.Nanosecond)
			if out := r.awaitRound(); out.Err != nil || out.Offer != "v0.4.0" {
				t.Fatalf("round: %+v", out)
			}
			r.waitsFor(Interval + drawn)
			r.quiet(1)

			// A clock that jumps over two intervals makes one round, not two.
			r.clock.advance(13 * time.Hour)
			r.awaitRound()
			r.waitsFor(Interval + drawn)
			r.quiet(2)
		})
	}

	t.Run("the jitter is drawn for each round", func(t *testing.T) {
		r := newSchedRig(t, "v0.3.0")
		r.jitter.Store(int64(Jitter))
		r.run()
		r.waitsFor(10 * time.Minute)
		r.jitter.Store(0)
		r.clock.advance(10 * time.Minute)
		r.awaitRound()
		r.waitsFor(6 * time.Hour)
		r.jitter.Store(int64(Jitter))
		r.clock.advance(6 * time.Hour)
		r.awaitRound()
		r.waitsFor(6*time.Hour + 10*time.Minute)
		r.quiet(2)
	})

	t.Run("a jitter of nothing on a server that never checked", func(t *testing.T) {
		r := newSchedRig(t, "v0.3.0")
		r.run()
		r.awaitRound()
		r.waitsFor(Interval)
		r.quiet(1)
	})
}

// TestSchedulerOff: while the check is off, and on a build that never checks, no round starts and
// nothing is written; the scheduler looks again each minute (D-20, D-01).
func TestSchedulerOff(t *testing.T) {
	for _, tc := range []struct {
		name, version string
		off           bool
	}{
		{"turned off", "v0.3.0", true},
		{"a development build", "dev", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSchedRig(t, tc.version)
			r.off.Store(tc.off)
			r.run()
			before := tables(t, r.s.store)
			for _, d := range []time.Duration{idleRecheck, idleRecheck, 7 * 24 * time.Hour} {
				r.waitsFor(idleRecheck)
				r.clock.advance(d)
			}
			r.waitsFor(idleRecheck)
			r.quiet(0)
			if now := tables(t, r.s.store); now != before || len(r.ends) != 0 {
				t.Fatalf("%d rounds ended; the tables were\n%s\nand are\n%s", len(r.ends), before, now)
			}
			if !tc.off {
				return
			}
			// Turned on by another process, which tells the service nothing: the next look finds it.
			r.off.Store(false)
			r.clock.advance(idleRecheck)
			r.awaitRound()
			r.waitsFor(Interval)
			r.quiet(1)
		})
	}

	t.Run("turned on by the switch", func(t *testing.T) {
		r := newSchedRig(t, "v0.3.0")
		r.off.Store(true)
		r.jitter.Store(int64(5 * time.Minute))
		r.run()
		r.waitsFor(idleRecheck)
		r.off.Store(false)
		r.s.SwitchChanged(true)
		// The clock has not moved.
		r.awaitRound()
		r.waitsFor(Interval + 5*time.Minute)
		r.quiet(1)
	})
}

// TestSchedulerSingleFlight: a due time and two calls of CheckNow during a round give one round, and
// all three see its result (D-03).
func TestSchedulerSingleFlight(t *testing.T) {
	for _, byHand := range []bool{false, true} {
		name := map[bool]string{false: "the schedule started it", true: "Check now started it"}[byHand]
		t.Run(name, func(t *testing.T) {
			r := newSchedRig(t, "v0.3.0")
			r.jitter.Store(int64(time.Minute))
			entered, release := r.hold(releasetest.StepTags, 1)
			r.run()
			r.waitsFor(time.Minute)
			joins := 2
			if byHand {
				if result, _, err := r.s.CheckNow(testsupport.Context(t)); err != nil || result != CheckStarted {
					t.Fatalf("CheckNow: %v, %v", result, err)
				}
				testsupport.Await(t, "the round", entered)
				// The schedule's round falls due while this one runs.
				r.clock.advance(time.Minute)
				r.waitsFor(idleRecheck)
				joins = 1
			} else {
				r.clock.advance(time.Minute)
				testsupport.Await(t, "the round", entered)
			}
			for range joins {
				if result, wait, err := r.s.CheckNow(testsupport.Context(t)); err != nil || result != CheckJoined || wait != 0 {
					t.Fatalf("CheckNow during a round: %v, %v, %v, want joined", result, wait, err)
				}
			}
			release()
			r.awaitRound()
			r.waitsFor(Interval + time.Minute)
			r.quiet(1)
			if st := r.state(); st.Offer != "v0.4.0" || len(r.ends) != 0 {
				t.Fatalf("state %+v with %d more rounds ended", st, len(r.ends))
			}
		})
	}
}

// TestSchedulerFailure: after a failed round the next is a full interval away, or later when ghcr.io
// asked for more (D-08, D-23).
func TestSchedulerFailure(t *testing.T) {
	// No 2 minutes: that is how the clock knows the limit of a round.
	const drawn = 3 * time.Minute
	eightHours := &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"28800"}}}
	fault := errors.New("a fault of the test")
	for _, tc := range []struct {
		name  string
		block string
		next  time.Duration
	}{
		{"the round fails", "", Interval},
		{"ghcr.io asks for 8 hours", registryHost, 8 * time.Hour},
		{"api.github.com asks for 8 hours", notesHost, Interval},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSchedRig(t, "v0.3.0")
			r.jitter.Store(int64(drawn))
			var failing atomic.Bool
			failing.Store(true)
			r.source.Before(func(string) error {
				if !failing.Load() {
					return nil
				}
				if tc.block != "" {
					r.s.guard.blocks.Note(tc.block, eightHours)
				}
				return fault
			})
			r.run()
			r.waitsFor(drawn)
			r.clock.advance(drawn)
			if out := r.awaitRound(); out.Code == "" || out.Cancelled {
				t.Fatalf("round: %+v, want it failed", out)
			}
			r.waitsFor(tc.next + drawn)
			r.quiet(1)
			failing.Store(false)
			r.clock.advance(tc.next + drawn - time.Nanosecond)
			r.quiet(1)
			r.clock.advance(time.Nanosecond)
			if out := r.awaitRound(); out.Err != nil {
				t.Fatalf("the round after: %+v", out)
			}
			r.waitsFor(Interval + drawn)
			r.quiet(2)
		})
	}

	t.Run("Check now inside a block of ghcr.io", func(t *testing.T) {
		r := newSchedRig(t, "v0.3.0")
		var noted atomic.Bool
		r.source.Before(func(string) error {
			if noted.CompareAndSwap(false, true) {
				r.s.guard.blocks.Note(registryHost, eightHours)
			}
			return ErrRateLimited
		})
		r.run()
		r.awaitRound()
		r.waitsFor(8 * time.Hour)
		r.clock.advance(time.Minute)
		if result, _, err := r.s.CheckNow(testsupport.Context(t)); err != nil || result != CheckStarted {
			t.Fatalf("CheckNow: %v, %v", result, err)
		}
		r.awaitRound()
		r.waitsFor(8*time.Hour - time.Minute)
		r.quiet(2)
	})

	// A round whose result cannot be stored leaves the stored time of the last check old. The next
	// one is not to follow at once, over and over.
	t.Run("the result cannot be stored", func(t *testing.T) {
		r := newSchedRig(t, "v0.3.0")
		r.jitter.Store(int64(drawn))
		r.checked(-7 * 24 * time.Hour)
		if _, err := r.s.store.Write.ExecContext(testsupport.Context(t),
			`CREATE TRIGGER no_store BEFORE INSERT ON release_check_state BEGIN SELECT RAISE(ABORT, 'no room'); END`); err != nil {
			t.Fatal(err)
		}
		r.run()
		r.waitsFor(drawn)
		r.clock.advance(drawn)
		if out := r.awaitRound(); out.Code != CodeUnexpectedAnswer || out.Cancelled {
			t.Fatalf("round: %+v, want it failed", out)
		}
		r.waitsFor(Interval + drawn)
		r.quiet(1)
	})
}

// TestSchedulerCancel: turning the check off ends the round under way, and so does the server's
// stop; neither stores anything or calls it a failure (D-20).
func TestSchedulerCancel(t *testing.T) {
	// cancelled wants a round that stored nothing and is no failed check.
	cancelled := func(t *testing.T, r *schedRig, before string) {
		t.Helper()
		if out := r.awaitRound(); !out.Cancelled || out.Code != "" || out.Offer != "" {
			t.Fatalf("round: %+v, want it cancelled", out)
		}
		if now := tables(t, r.s.store); now != before {
			t.Fatalf("the cancelled round wrote: before\n%s\nafter\n%s", before, now)
		}
	}
	// offered is a rig with an offer stored an hour ago, and the two tables as they are then.
	offered := func(t *testing.T) (*schedRig, string) {
		t.Helper()
		r := newSchedRig(t, "v0.3.0")
		seedOffer(t, r.s.store, r.clock.Now().Add(-time.Hour))
		return r, tables(t, r.s.store)
	}
	start := func(t *testing.T, r *schedRig) {
		t.Helper()
		if result, _, err := r.s.CheckNow(testsupport.Context(t)); err != nil || result != CheckStarted {
			t.Fatalf("CheckNow: %v, %v", result, err)
		}
	}

	t.Run("turned off during a request", func(t *testing.T) {
		r, before := offered(t)
		entered := r.holdTags(nil)
		r.run()
		start(t, r)
		testsupport.Await(t, "the round", entered)
		r.off.Store(true)
		r.s.SwitchChanged(false)
		cancelled(t, r, before)
		r.off.Store(false)
		if st := r.state(); st.LastErrorCode != "" || st.Checking || st.Offer != "v0.3.5" {
			t.Fatalf("state once on again: %+v", st)
		}
	})

	t.Run("turned off after the last answer", func(t *testing.T) {
		r, before := offered(t)
		// The fourth signature: nothing is left to ask after it.
		entered, release := r.hold(releasetest.StepVerify, len(Images))
		r.run()
		start(t, r)
		testsupport.Await(t, "the round", entered)
		r.s.SwitchChanged(false)
		release()
		cancelled(t, r, before)
	})

	t.Run("turned off and on again during a round", func(t *testing.T) {
		r, before := offered(t)
		entered, release := r.hold(releasetest.StepVerify, len(Images))
		// The round after it is held before it reads anything, so that the tables are the cancelled
		// one's when they are compared.
		next, releaseNext := r.hold(releasetest.StepTags, 2)
		r.serve()
		start(t, r)
		testsupport.Await(t, "the round", entered)
		r.clock.advance(time.Minute)
		r.s.SwitchChanged(false)
		r.s.SwitchChanged(true)
		if !r.state().Checking {
			t.Fatal("no check is under way once the check is on again")
		}
		release()
		cancelled(t, r, before)
		testsupport.Await(t, "the round asked for by turning it on", next)
		releaseNext()
		if out := r.awaitRound(); out.Cancelled || out.Offer != "v0.4.0" {
			t.Fatalf("the round asked for by turning it on: %+v", out)
		}
	})

	t.Run("the server stops", func(t *testing.T) {
		r, before := offered(t)
		entered := r.holdTags(nil)
		stopRounds := r.serve()
		stopScheduler := r.schedule()
		r.waitsFor(5 * time.Hour)
		start(t, r)
		testsupport.Await(t, "the round", entered)
		stopScheduler()
		stopRounds()
		cancelled(t, r, before)
	})
}

// TestRoundTimeout: at 2 minutes a round ends and is stored as timed out, whatever the call that was
// cut short answers.
func TestRoundTimeout(t *testing.T) {
	for _, tc := range []struct {
		name string
		hold func(*schedRig) <-chan struct{}
	}{
		{"the call answers with its context's error", func(r *schedRig) <-chan struct{} { return r.holdTags(nil) }},
		{"the call hides it, as regclient can", func(r *schedRig) <-chan struct{} { return r.holdTags(errs.ErrCanceled) }},
		{"the trusted root does not come", func(r *schedRig) <-chan struct{} {
			entered := make(chan struct{})
			r.s.trust = trustFunc(func(ctx context.Context) (root.TrustedMaterial, error) {
				close(entered)
				<-ctx.Done()
				return nil, ctx.Err()
			})
			return entered
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSchedRig(t, "v0.3.0")
			seedOffer(t, r.s.store, r.clock.Now().Add(-time.Hour))
			entered := tc.hold(r)
			r.serve()
			if result, _, err := r.s.CheckNow(testsupport.Context(t)); err != nil || result != CheckStarted {
				t.Fatalf("CheckNow: %v, %v", result, err)
			}
			testsupport.Await(t, "the round", entered)
			if limit := testsupport.Await(t, "the limit of the round", r.clock.limits); limit != 2*time.Minute {
				t.Fatalf("the round is limited to %v, want 2 minutes", limit)
			}
			r.clock.advance(2*time.Minute - time.Nanosecond)
			if len(r.ends) != 0 || !r.state().Checking {
				t.Fatal("the round ended before its limit")
			}
			r.clock.advance(time.Nanosecond)
			if out := r.awaitRound(); out.Cancelled || out.Code != CodeTimedOut {
				t.Fatalf("round: %+v, want timed_out", out)
			}
			st := r.state()
			if st.LastErrorCode != CodeTimedOut || !st.LastCheckAt.Equal(r.clock.Now()) || st.Offer != "v0.3.5" {
				t.Fatalf("state: %+v, want timed_out now and the offer kept", st)
			}
		})
	}
}

// TestRoundEndsItsRequests: what ends a round ends its request under way at once over the real source
// too, and the one for the token is no exception, for which regclient has no context (D-20). A request
// that ended at the client's own limit would answer with a deadline and not as cancelled.
func TestRoundEndsItsRequests(t *testing.T) {
	requests := []struct {
		name string
		skip int
	}{{"the tags", 0}, {"the token", 1}}
	for _, tc := range []struct {
		name string
		end  func(r *schedRig, stopRounds func())
		code string
	}{
		{"turned off", func(r *schedRig, _ func()) { r.off.Store(true); r.s.SwitchChanged(false) }, ""},
		{"the server stops", func(_ *schedRig, stopRounds func()) { stopRounds() }, ""},
		{"at the limit", func(r *schedRig, _ func()) {
			testsupport.Await(r.t, "the limit of the round", r.clock.limits)
			r.clock.advance(roundLimit)
		}, CodeTimedOut},
	} {
		for _, held := range requests {
			t.Run(tc.name+" during "+held.name, func(t *testing.T) {
				registry := releasetest.NewRegistry()
				arrived, release := registry.Hold(held.skip)
				defer release()
				r := newSchedRig(t, "v0.3.0")
				r.s = New(Options{
					Store: r.s.store, Version: "v0.3.0", SourceURL: repositoryURL, Clock: r.clock, Transport: registry,
					Enabled:      func() bool { return !r.off.Load() },
					EmbeddedRoot: releasetest.TrustedRoot(), Log: slog.New(slog.DiscardHandler),
					Ended: func(o Outcome) { r.ends <- o },
				})
				stopRounds := r.serve()
				if result, _, err := r.s.CheckNow(testsupport.Context(t)); err != nil || result != CheckStarted {
					t.Fatalf("CheckNow: %v, %v", result, err)
				}
				testsupport.Await(t, "the request", arrived)
				if asked := registry.Requests(); (asked[len(asked)-1].Path == "/token") != (held.name == "the token") {
					t.Fatalf("held %s, want %s; regclient asks in another order", asked[len(asked)-1].Path, held.name)
				}
				tc.end(r, stopRounds)
				out := r.awaitRound()
				if out.Cancelled != (tc.code == "") || out.Code != tc.code || !errors.Is(out.Err, context.Canceled) {
					t.Fatalf("round: %+v, want the code %q and the request cancelled", out, tc.code)
				}
			})
		}
	}
}

// TestCheckNow is the one round a minute for the whole install, which joining does not use up (D-03).
func TestCheckNow(t *testing.T) {
	check := func(t *testing.T, r *schedRig, result CheckResult, wait time.Duration) {
		t.Helper()
		got, left, err := r.s.CheckNow(testsupport.Context(t))
		if err != nil || got != result || left != wait {
			t.Fatalf("CheckNow: %v, %v, %v; want %v with %v left", got, left, err, result, wait)
		}
	}

	t.Run("one a minute", func(t *testing.T) {
		r := newSchedRig(t, "v0.3.0")
		entered, release := r.hold(releasetest.StepTags, 1)
		r.serve()
		check(t, r, CheckStarted, 0)
		testsupport.Await(t, "the round", entered)
		for range 3 {
			check(t, r, CheckJoined, 0)
		}
		r.clock.advance(30 * time.Second)
		check(t, r, CheckJoined, 0)
		release()
		r.awaitRound()
		// The minute runs from the start of the round, which the joining did not move.
		check(t, r, CheckRefused, 30*time.Second)
		r.clock.advance(30*time.Second - time.Nanosecond)
		check(t, r, CheckRefused, time.Nanosecond)
		r.clock.advance(time.Nanosecond)
		check(t, r, CheckStarted, 0)
		r.awaitRound()
		if r.rounds() != 2 {
			t.Fatalf("%d rounds, want 2", r.rounds())
		}
	})

	t.Run("a clock that went back", func(t *testing.T) {
		r := newSchedRig(t, "v0.3.0")
		r.serve()
		check(t, r, CheckStarted, 0)
		r.awaitRound()
		r.clock.advance(-time.Hour)
		check(t, r, CheckStarted, 0)
		r.awaitRound()
	})

	t.Run("off uses nothing up", func(t *testing.T) {
		r := newSchedRig(t, "v0.3.0")
		r.serve()
		r.off.Store(true)
		if result, wait, err := r.s.CheckNow(testsupport.Context(t)); !errors.Is(err, ErrOff) || result != 0 || wait != 0 {
			t.Fatalf("CheckNow while off: %v, %v, %v", result, wait, err)
		}
		r.s.SwitchChanged(true) // told on, though the check is not
		r.off.Store(false)
		check(t, r, CheckStarted, 0)
		r.awaitRound()
		if r.rounds() != 1 {
			t.Fatalf("%d rounds, want 1", r.rounds())
		}
	})

	t.Run("a build that never checks", func(t *testing.T) {
		r := newSchedRig(t, "dev")
		r.serve()
		for range 2 {
			if result, wait, err := r.s.CheckNow(testsupport.Context(t)); !errors.Is(err, ErrUnavailable) || result != 0 || wait != 0 {
				t.Fatalf("CheckNow: %v, %v, %v", result, wait, err)
			}
		}
		r.s.SwitchChanged(true)
		r.quiet(0)
	})

	t.Run("the switch is under the same limit", func(t *testing.T) {
		r := newSchedRig(t, "v0.3.0")
		r.serve()
		check(t, r, CheckStarted, 0)
		r.awaitRound()
		r.off.Store(true)
		r.s.SwitchChanged(false)
		r.off.Store(false)
		r.s.SwitchChanged(true)
		r.quiet(1)
		r.clock.advance(time.Minute)
		r.s.SwitchChanged(true)
		r.awaitRound()
		if r.rounds() != 2 {
			t.Fatalf("%d rounds, want 2", r.rounds())
		}
		// And a round the switch started counts for Check now.
		check(t, r, CheckRefused, time.Minute)
	})
}
