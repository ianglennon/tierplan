// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package jobstore

import (
	"context"
	"fmt"
	"time"

	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// How long the record keeps what it holds (D-04). They are constants and no setting changes them.
const (
	// Retention is how long an ended job can be read. docs/api.md and the job route's description quote it.
	Retention = 7 * 24 * time.Hour
	// MaxEnded is the most ended jobs kept, the newest ones. docs/api.md and the job route's description quote it.
	MaxEnded = 5000
	// MinRetention is how long an ended job is kept however many there are: MaxEnded never removes a younger one.
	// docs/api.md and the job route's description quote it.
	MinRetention = 24 * time.Hour
	// KeyLifetime is how long an idempotency key is remembered. docs/api.md quotes it. It must not be longer than
	// MinRetention, so that no key outlives the job it points at.
	KeyLifetime = 24 * time.Hour
)

// purgeEvery is how often RunPurge purges.
const purgeEvery = time.Hour

// Purged is what one purge removed.
type Purged struct {
	// Old is the jobs that ended longer ago than Retention, and OverCount those beyond the newest MaxEnded.
	Old, OverCount int64
	// Keys is the expired idempotency keys.
	Keys int64
}

// Purge removes, in one transaction and as of one moment, the jobs that ended longer ago than Retention, the ended jobs
// beyond the newest MaxEnded that ended longer ago than MinRetention, and the idempotency keys older than KeyLifetime.
// A running job is never removed.
func (s *Store) Purge(ctx context.Context) (Purged, error) {
	now := s.now()
	tx, err := s.st.Write.BeginTx(ctx, nil)
	if err != nil {
		return Purged{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed
	q := s.st.Q.WithTx(tx)
	var n Purged
	if n.Old, err = q.DeleteOldJobs(ctx, nullTime(now.Add(-Retention))); err != nil {
		return Purged{}, fmt.Errorf("delete the old jobs: %w", err)
	}
	over := sqlc.DeleteJobsOverCountParams{Cutoff: nullTime(now.Add(-MinRetention)), Keep: MaxEnded}
	if n.OverCount, err = q.DeleteJobsOverCount(ctx, over); err != nil {
		return Purged{}, fmt.Errorf("delete the jobs over the count: %w", err)
	}
	if n.Keys, err = q.DeleteExpiredIdempotencyKeys(ctx, now.Add(-KeyLifetime).UnixNano()); err != nil {
		return Purged{}, fmt.Errorf("delete the expired idempotency keys: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Purged{}, fmt.Errorf("commit: %w", err)
	}
	return n, nil
}

// RunPurge purges every hour until ctx ends, the first time an hour after it was called: the server purges once itself as
// it starts. It logs what was removed, or why nothing could be.
func (s *Store) RunPurge(ctx context.Context) {
	ticks := s.ticks
	if ticks == nil {
		tick := time.NewTicker(purgeEvery)
		defer tick.Stop()
		ticks = tick.C
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			n, err := s.Purge(ctx)
			switch {
			case ctx.Err() != nil:
			case err != nil:
				s.log.Error("could not remove old jobs", "error", err)
			case n != Purged{}:
				s.log.Info("old jobs removed", "jobs", n.Old+n.OverCount, "keys", n.Keys)
			}
		}
	}
}
