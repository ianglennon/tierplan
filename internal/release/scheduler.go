// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"context"
	"time"
)

const (
	// Interval is how long after the last check the next one is due (D-02). It is no setting.
	Interval = 6 * time.Hour
	// Jitter is the most a round is delayed past that, drawn once per round.
	Jitter = 10 * time.Minute
	// idleRecheck is how often a scheduler with nothing to do looks again.
	idleRecheck = time.Minute
)

// Scheduler asks its Service for a round when one is due.
type Scheduler struct {
	// Service is the check whose rounds are scheduled. It is required.
	Service *Service
	// Rand returns a number in [0, n), the source of the jitter. Nil means math/rand/v2.
	Rand func(n int64) int64
}

// Run keeps the schedule until ctx ends.
func (s *Scheduler) Run(ctx context.Context) {
	<-ctx.Done()
}
