// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// This file is what the record holds of a restore of a backup. The restore replaces the database its own job is written in,
// so the job is started by one process and its end is written by the next (D-30).
//
// Which database is live decides which write is used, and the difference between them is the point:
//
//   - After a good start the live database is the restored one. It holds no row of the job, since a restore leaves the jobs
//     out, so RestoreDone only inserts. Where the row is there, the live database is still the one from before the restore (the
//     process died before the replacement), and done would be a lie: the row stays as it is.
//   - After a rollback the live database is the one from before, which holds the row, running or marked interrupted.
//     RestoreRolledBack overwrites it.

package jobstore

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/store/sqlc"
)

// RestoreItemID is the ID of the one item of the job of a restore, used by the route that starts it and by the writes of
// how it ended.
const RestoreItemID = "restore"

// CodeRestoreRolledBack is the code of the item of a restore whose database could not start, so that TierPlan went back to
// the snapshot.
const CodeRestoreRolledBack = "restore_rolled_back"

// messageRolledBack is what that item says.
const messageRolledBack = "The restored database could not start, so TierPlan went back to the snapshot it took before the restore. " +
	"The previous state is running."

// RestoreDone records the restore of that ID as done, and does nothing when the ID already has a row. started is when the
// restore swapped, which the job reads as its creation.
func (s *Store) RestoreDone(ctx context.Context, id, kind, label string, started time.Time) error {
	items, err := restoreItems(item{Label: label, State: jobs.ItemDone})
	if err != nil {
		return err
	}
	if err := s.st.Q.InsertRestoreDone(ctx, sqlc.InsertRestoreDoneParams{
		ID: id, Kind: kind, State: jobs.JobDone, CreatedAt: started.UnixNano(), FinishedAt: s.ended(), Items: items,
	}); err != nil {
		return fmt.Errorf("record the restore as done: %w", err)
	}
	return nil
}

// RestoreRolledBack records the restore of that ID as failed with the code CodeRestoreRolledBack, over whatever its row
// says.
func (s *Store) RestoreRolledBack(ctx context.Context, id, kind, label string, started time.Time) error {
	items, err := restoreItems(item{Label: label, State: jobs.ItemFailed, Code: CodeRestoreRolledBack, Message: messageRolledBack})
	if err != nil {
		return err
	}
	if err := s.st.Q.UpsertRestoreRolledBack(ctx, sqlc.UpsertRestoreRolledBackParams{
		ID: id, Kind: kind, State: jobs.JobFailed, CreatedAt: started.UnixNano(), FinishedAt: s.ended(), Items: items,
	}); err != nil {
		return fmt.Errorf("record the restore as rolled back: %w", err)
	}
	return nil
}

// ended is the time of an end written now.
func (s *Store) ended() sql.NullInt64 { return nullTime(s.now()) }

// restoreItems is the items column of the job of a restore, whose one item is it.
func restoreItems(it item) (string, error) {
	it.ID, it.Result = RestoreItemID, map[string]string{}
	return marshalItems([]item{it})
}
