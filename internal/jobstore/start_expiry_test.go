// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package jobstore_test

import (
	"context"
	"database/sql/driver"
	"sync/atomic"
	"testing"
	"time"

	"modernc.org/sqlite"

	"github.com/ianglennon/tierplan/internal/jobs"
)

// onInsert is what the trigger of TestStartRefusedByAnExpiredContextLeavesNoRow calls during the insert.
var onInsert atomic.Pointer[context.CancelFunc]

// tp_end_start ends the context of the start that is being written, and gives the driver's watcher of it time to run:
// the driver then answers with the context's error although the statement goes on to complete.
var _ = func() bool {
	sqlite.MustRegisterScalarFunction("tp_end_start", 0, func(*sqlite.FunctionContext, []driver.Value) (driver.Value, error) {
		if cancel := onInsert.Load(); cancel != nil {
			(*cancel)()
			time.Sleep(20 * time.Millisecond) //nolint:forbidigo // the insert outlives its context, which is the case under test; the driver's watcher of it has no seam to wait on
		}
		return int64(0), nil
	})
	return true
}()

// A start whose write ends in an error leaves no row, as jobs.Persister asks: the hub refuses it, and a row nothing
// ends would read running until the next restart (phase 49 review, WR-A2).
func TestStartRefusedByAnExpiredContextLeavesNoRow(t *testing.T) {
	s, st := newStore(t)
	exec(t, st, `CREATE TRIGGER end_the_start AFTER INSERT ON jobs BEGIN SELECT tp_end_start(); END`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	onInsert.Store(&cancel)
	defer onInsert.Store(nil)

	err := s.Started(ctx, jobs.Job{ID: "job-1", Kind: "pull", EnvID: "env-1", Owner: "user:u1", State: jobs.JobRunning, CreatedAt: clock})

	if ctx.Err() == nil {
		t.Fatal("the context did not end during the insert")
	}
	rows := columns(t, st)
	if (err == nil) != (len(rows) != 0) {
		t.Errorf("Started = %v and the row is %v: want an error exactly when there is no row", err, rows)
	}
}
