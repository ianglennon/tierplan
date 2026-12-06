// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulndb

import (
	"context"
	"log/slog"
	"sync"

	"github.com/ianglennon/tierplan/internal/stackops"
)

// Scheduler runs the mirror's refresh rounds (D-13, D-16). A round refreshes every schema in Mirror.Schemas, one
// after the other, and then drops the schemas no agent reported for 14 days.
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
			s.log().Warn("vulndb: a refresh could not run", "schema", schema, "err", err)
			continue
		}
		outcomes = append(outcomes, out)
	}
	if err := s.Mirror.DropStale(ctx, s.clock().Now()); err != nil {
		s.log().Warn("vulndb: drop the schemas no agent reported", "err", err)
	}
	s.release()
	if s.Ended != nil {
		s.Ended(outcomes)
	}
}
