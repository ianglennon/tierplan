// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"context"
	"math/rand/v2"
	"time"
)

const (
	// Interval is how long after the last check the next one is due (D-02). It is no setting.
	Interval = 6 * time.Hour
	// Jitter is the most a round is delayed past that. It is drawn once per round, so that the
	// servers that started at the same moment do not ask at the same moment.
	Jitter = 10 * time.Minute
	// idleRecheck is how often a scheduler with nothing to do looks again. While the check is off a
	// look is one call of a function: no request and nothing of the database.
	idleRecheck = time.Minute
)

// Scheduler asks its Service for a round when one is due, so that a release build looks for a newer
// release by itself, however many browsers are open (D-02). It makes no round itself: Service.Run
// does, one at a time, whoever asked.
//
// The next round is due Interval after the last check, successful or not, or when the block ghcr.io
// asked for ends if that is later, plus a jitter of 0 to Jitter. A server that never checked, one
// whose last check is older than Interval and one whose clock was set back to before it, are due
// now plus the jitter. It does not catch up: a clock that jumps over several intervals still makes
// one round. It reads and waits on the Service's clock.
type Scheduler struct {
	// Service is the check whose rounds are scheduled. It is required.
	Service *Service
	// Rand returns a number in [0, n), the source of the jitter. Nil means math/rand/v2.
	Rand func(n int64) int64

	// The fields below are Run's alone.

	// drawn says that the next round's time has been worked out: it is from plus jitter, and it
	// was worked out for a last check that ended at last.
	drawn  bool
	last   time.Time
	from   time.Time
	jitter time.Duration
}

// Run keeps the schedule until ctx ends. It looks again whenever a round has ended, whoever asked
// for that one.
func (s *Scheduler) Run(ctx context.Context) {
	for {
		wait := s.look(ctx)
		select {
		case <-ctx.Done():
			return
		case <-s.Service.rounded:
		case <-s.Service.clock.After(wait):
		}
	}
}

// look asks for a round when one is due and says how long to wait before looking again.
func (s *Scheduler) look(ctx context.Context) time.Duration {
	c := s.Service
	if !c.enabled() || c.checking() {
		return idleRecheck
	}
	now := c.clock.Now().Round(0)
	if wait := s.due(ctx, now).Sub(now); wait > 0 {
		return wait
	}
	// Under the same one a minute as Check now, so that a round that ended without being stored or
	// counted, a cancelled one, is not followed at once by the next.
	if result, wait := c.ask(false); result == CheckRefused {
		return wait
	}
	return idleRecheck
}

// due is when the next round is due. The jitter is drawn anew for each last check, and held while
// that check stays the last one.
func (s *Scheduler) due(ctx context.Context, now time.Time) time.Time {
	last := s.Service.lastCheck(ctx, now)
	if !s.drawn || !last.Equal(s.last) {
		from := now
		if !last.IsZero() {
			if at := last.Add(Interval); at.After(now) {
				from = at
			}
		}
		s.drawn, s.last, s.from, s.jitter = true, last, from, s.draw()
	}
	// Kept in from, so that the time the block ends is the time still once it has ended.
	if until := s.Service.guard.blocks.Until(registryHost); until.After(s.from) {
		s.from = until
	}
	return s.from.Add(s.jitter)
}

// draw is the jitter of one round, from 0 to Jitter.
func (s *Scheduler) draw() time.Duration {
	n := int64(Jitter) + 1
	if s.Rand != nil {
		return time.Duration(s.Rand(n))
	}
	return time.Duration(rand.Int64N(n)) //nolint:gosec // G404: a spread of start times, not a secret
}
