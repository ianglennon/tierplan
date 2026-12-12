// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulndb

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/ianglennon/tierplan/internal/stackops"
)

const (
	// DefaultJitter is the most a round is delayed past its due time. One draw per round spreads the servers that
	// all started at the same moment off upstream's 6 hour build (D-13).
	DefaultJitter = 10 * time.Minute
	// idleRecheck is how often a scheduler that has nothing to do because scanning is not in use looks at that
	// predicate again. It costs one call of a function, no I/O.
	idleRecheck = time.Minute
)

// Scheduler runs the mirror's refresh rounds (D-13, D-16). A round refreshes every schema in Mirror.Schemas, one
// after the other, and then drops the schemas no agent reported for 14 days.
//
// A scheduled round runs only while ScanningInUse answers true (Pitfall 12): a server that is not scanning asks no
// registry for the DB. Rounds come every interval of the settings plus a jitter of 0 to DefaultJitter minutes
// drawn once per round. The scheduler does not catch up: when the server starts, the first round is due one
// interval after the last check, or at once plus the jitter when nothing was ever checked, and a clock that jumps
// over three intervals still makes one round.
type Scheduler struct {
	// Mirror is the mirror a round refreshes. It is required.
	Mirror *Mirror
	// Settings reads the DB settings, of which the scheduler uses the interval. Nil means the defaults.
	Settings func(ctx context.Context) (Settings, error)
	// Clock is the time the scheduler waits on and reads. Nil means the wall clock.
	Clock stackops.Clock
	// Rand returns a number in [0, n), the source of the jitter. Nil means math/rand/v2.
	Rand func(n int64) int64
	// ScanningInUse reports whether any environment has scanning on. Nil means false, so a stock or upgraded
	// server mirrors nothing (Pitfall 12). RefreshNow ignores it.
	ScanningInUse func() bool
	// Log receives what the scheduler could not do. Nil means slog.Default().
	Log *slog.Logger
	// Ended, when set, is told that a round has ended, with the outcome of each schema it refreshed. It is the
	// seam a test waits on instead of sleeping.
	Ended func(outcomes []Outcome)

	mu      sync.Mutex
	running bool
	wg      sync.WaitGroup
	// next is the due time of the next scheduled round, and nextOK is false while scanning is not in use.
	next   time.Time
	nextOK bool

	kickOnce sync.Once
	kick     chan struct{}
}

// kicks is the channel Kick signals on, made on first use so a Kick before Run is kept.
func (s *Scheduler) kicks() chan struct{} {
	s.kickOnce.Do(func() { s.kick = make(chan struct{}, 1) })
	return s.kick
}

// Kick tells the scheduler that a schema it has no state for was reported (D-16): when scanning is in use it runs
// a round at once plus the jitter instead of at its next due time, and when it is not, nothing changes. It never
// blocks, and several kicks before the scheduler looks are one. It is the mirror's Wake.
func (s *Scheduler) Kick() {
	select {
	case s.kicks() <- struct{}{}:
	default:
	}
}

// NextCheck is the time of the next scheduled round. It reports false while scanning is not in use, because no
// round is scheduled then, and before Run has looked.
func (s *Scheduler) NextCheck() (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.next, s.nextOK
}

// FirstFetchPending reports whether the mirror's first DB of schema is on its way, the signal a full scan waits on
// instead of failing db_missing: the mirror holds none and has not failed it (Mirror.FirstFetchPending), and a
// refresh of it runs now or the next round is due within DefaultJitter, as after scanning is turned on. A schema
// that was never checked but whose next round is hours away (a restart in the middle of its first fetch, a refresh
// that ended before it recorded anything) is not pending, so nothing waits on it.
func (s *Scheduler) FirstFetchPending(schema int) bool {
	if !s.Mirror.FirstFetchPending(schema) {
		return false
	}
	if s.Mirror.Refreshing(schema) {
		return true
	}
	next, ok := s.NextCheck()
	if !ok {
		// Scanning was just turned on and Run has not scheduled a round yet. It does within idleRecheck, and from
		// then the time of that round decides; until then a first pass must not slip past the fetch.
		return s.inUse()
	}
	return !next.After(s.clock().Now().Add(DefaultJitter + idleRecheck))
}

func (s *Scheduler) setNext(at time.Time, ok bool) {
	s.mu.Lock()
	s.next, s.nextOK = at, ok
	s.mu.Unlock()
}

func (s *Scheduler) inUse() bool { return s.ScanningInUse != nil && s.ScanningInUse() }

// jitter draws the delay of one round, from 0 to DefaultJitter.
func (s *Scheduler) jitter() time.Duration {
	n := int64(DefaultJitter) + 1
	var v int64
	if s.Rand != nil {
		v = s.Rand(n)
	} else {
		v = rand.Int64N(n) //nolint:gosec // G404: a spread of start times, not a secret
	}
	return time.Duration(min(max(v, 0), int64(DefaultJitter)))
}

// interval is the time between rounds as the settings say now; an unreadable setting reads as the default.
func (s *Scheduler) interval(ctx context.Context) time.Duration {
	if s.Settings != nil {
		st, err := s.Settings(ctx)
		if err != nil {
			s.log().Warn("vulndb: read the check interval, using the default", "err", err)
		} else if st.Interval > 0 {
			return st.Interval
		}
	}
	return DefaultInterval
}

// firstDue is when the first round after a start is due: one interval after the newest check any schema
// recorded, or now when that is already past, or now when nothing was ever checked, plus the jitter either way.
func (s *Scheduler) firstDue(ctx context.Context) time.Time {
	now := s.clock().Now()
	rows, err := s.Mirror.Store.List(ctx)
	if err != nil {
		s.log().Warn("vulndb: read the time of the last check", "err", err)
	}
	var last time.Time
	for _, r := range rows {
		if r.LastCheckAt.After(last) {
			last = r.LastCheckAt
		}
	}
	base := now
	if !last.IsZero() {
		if at := last.Add(s.interval(ctx)); at.After(now) {
			base = at
		}
	}
	return base.Add(s.jitter())
}

// Run keeps the schedule until ctx ends, and then waits for the rounds it started to end.
func (s *Scheduler) Run(ctx context.Context) {
	defer s.wg.Wait()
	due := s.firstDue(ctx)
	for {
		inUse := s.inUse()
		s.setNext(due, inUse)
		wait := due.Sub(s.clock().Now())
		if !inUse && (wait <= 0 || wait > idleRecheck) {
			wait = idleRecheck
		}
		select {
		case <-ctx.Done():
			return
		case <-s.kicks():
			if s.inUse() {
				if at := s.clock().Now().Add(s.jitter()); at.Before(due) {
					due = at
				}
			}
			continue
		case <-s.clock().After(max(wait, 0)):
		}
		if !s.inUse() || s.clock().Now().Before(due) {
			continue
		}
		s.scheduledRound(ctx)
		due = s.clock().Now().Add(s.interval(ctx) + s.jitter())
	}
}

// scheduledRound runs one round in the caller's goroutine, unless a round is already running (a RefreshNow): that
// one is the round of this tick.
func (s *Scheduler) scheduledRound(ctx context.Context) {
	if !s.begin() {
		return
	}
	schemas, err := s.Mirror.Schemas(ctx, s.clock().Now())
	if err != nil {
		if ctx.Err() == nil {
			s.log().Warn("vulndb: list the schemas to refresh", "err", err)
		}
		s.release()
		s.wg.Done()
		return
	}
	s.refreshAll(ctx, schemas)
}

func (s *Scheduler) clock() stackops.Clock {
	if s.Clock != nil {
		return s.Clock
	}
	return stackops.RealClock()
}

func (s *Scheduler) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// begin claims the one round the scheduler runs at a time. It is false when a round is already running.
func (s *Scheduler) begin() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running {
		return false
	}
	s.running = true
	s.wg.Add(1)
	return true
}

// Running reports whether a round is in flight now, scheduled or asked for.
func (s *Scheduler) Running() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}

// release lets the next round start. Ended is called after it, so a waiter that starts another round when
// Ended fires is not told that one is still running.
func (s *Scheduler) release() {
	s.mu.Lock()
	s.running = false
	s.mu.Unlock()
}

// RefreshNow starts a round without waiting for the schedule and whether or not scanning is in use, and returns
// at once. running is true when a round was already in flight: the call then joins it and starts nothing. The
// round ends under the Mirror's Base context, never under ctx, so a caller that goes away does not cut it; Ended
// reports its end. An error is a failure to list the schemas.
func (s *Scheduler) RefreshNow(ctx context.Context) (running bool, err error) {
	if !s.begin() {
		return true, nil
	}
	schemas, err := s.Mirror.Schemas(ctx, s.clock().Now())
	if err != nil {
		s.release()
		s.wg.Done()
		return false, err
	}
	go s.refreshAll(s.Mirror.base(), schemas)
	return false, nil
}

// refreshAll is one round: it refreshes each schema, drops the stale ones and reports. The caller holds the claim
// of begin, which refreshAll releases.
func (s *Scheduler) refreshAll(ctx context.Context, schemas []int) {
	defer s.wg.Done()
	outcomes := make([]Outcome, 0, len(schemas))
	for _, schema := range schemas {
		out, err := s.Mirror.Refresh(ctx, schema)
		if err != nil {
			if ctx.Err() == nil {
				s.log().Warn("vulndb: a refresh could not run", "schema", schema, "err", err)
			}
			continue
		}
		outcomes = append(outcomes, out)
	}
	if err := s.Mirror.DropStale(ctx, s.clock().Now()); err != nil && ctx.Err() == nil {
		s.log().Warn("vulndb: drop the schemas no agent reported", "err", err)
	}
	s.release()
	if s.Ended != nil {
		s.Ended(outcomes)
	}
}
