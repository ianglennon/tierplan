// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package jobstore

import (
	"context"
	"fmt"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// messageStopped is what an item of a job says when the process died while the job ran (D-06). Progress is not recorded,
// so nothing more is known of it.
const messageStopped = "TierPlan stopped before this job had ended. How far it got is not known."

// MarkInterrupted ends every job still recorded as running as interrupted, with each of its items failed with code
// interrupted, and returns how many it ended. The server runs it once, when the database is open and before it serves
// anything: jobs run in memory, so one that was running when the last process stopped is not running now. It is not for
// store.Open, because the command-line tools open the database too, beside a server that may be running its jobs.
func (s *Store) MarkInterrupted(ctx context.Context) (int, error) {
	tx, err := s.st.Write.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed
	q := s.st.Q.WithTx(tx)
	rows, err := q.ListRunningJobs(ctx)
	if err != nil {
		return 0, fmt.Errorf("list the running jobs: %w", err)
	}
	finished := nullTime(s.now())
	for _, row := range rows {
		items, err := decodeItems(row.Items)
		if err != nil {
			return 0, fmt.Errorf("job %s: %w", row.ID, err)
		}
		// A row of a running job holds its items as they started: none of them is known to have finished.
		for i := range items {
			items[i].State, items[i].Code, items[i].Message = jobs.ItemFailed, jobs.CodeInterrupted, messageStopped
		}
		column, err := marshalItems(items)
		if err != nil {
			return 0, err
		}
		// The items are those of the start, so what was left out then is still missing.
		if _, err := q.FinishJob(ctx, sqlc.FinishJobParams{
			State: jobs.JobInterrupted, FinishedAt: finished, Items: column, Shortened: row.Shortened, ID: row.ID,
		}); err != nil {
			return 0, fmt.Errorf("mark job %s interrupted: %w", row.ID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit: %w", err)
	}
	return len(rows), nil
}
