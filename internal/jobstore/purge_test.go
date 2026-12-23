// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package jobstore_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// row is one job of a test of the purge: how long before the clock it ended.
type row struct {
	id  string
	age time.Duration
}

// spread is n jobs that ended from age from to just under from+over, the first the youngest.
func spread(prefix string, n int, from, over time.Duration) []row {
	rows := make([]row, n)
	for i := range rows {
		rows[i] = row{id: fmt.Sprintf("%s-%05d", prefix, i), age: from + time.Duration(i)*(over/time.Duration(n))}
	}
	return rows
}

// insertEnded writes ended jobs in one transaction.
func insertEnded(t *testing.T, st *store.Store, rows ...row) {
	t.Helper()
	tx, err := st.Write.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	ins, err := tx.Prepare(`INSERT INTO jobs (id, kind, owner, token_id, state, created_at, finished_at, items) VALUES (?, 'pull', 'user:a', '', ?, ?, ?, '[]')`)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		finished := clock.Add(-r.age).UnixNano()
		if _, err := ins.Exec(r.id, jobs.JobDone, finished, finished); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// ids is the first column of every row of a query, sorted.
func ids(t *testing.T, st *store.Store, query string) []string {
	t.Helper()
	rows, err := st.Read.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

func purge(t *testing.T, s *jobstore.Store) jobstore.Purged {
	t.Helper()
	n, err := s.Purge(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// An ended job goes once it ended more than Retention ago, to the nanosecond, and a running one never does (D-04).
func TestPurgeRemovesByAge(t *testing.T) {
	t.Parallel()
	s, st := newStore(t)
	insertEnded(t, st, row{"exact", jobstore.Retention}, row{"older", jobstore.Retention + time.Nanosecond}, row{"young", time.Minute})
	long := running("running", "env-1")
	long.CreatedAt = clock.Add(-30 * 24 * time.Hour)
	if err := s.Started(context.Background(), long); err != nil {
		t.Fatal(err)
	}
	if got, want := purge(t, s), (jobstore.Purged{Old: 1}); got != want {
		t.Errorf("Purge = %+v, want %+v", got, want)
	}
	if got, want := ids(t, st, `SELECT id FROM jobs`), []string{"exact", "running", "young"}; !slices.Equal(got, want) {
		t.Errorf("left %v, want %v", got, want)
	}
}

// The newest MaxEnded ended jobs are kept, and none that ended within MinRetention is removed for the count, though it
// counts towards it. A running job is neither counted nor removed.
func TestPurgeRemovesOverTheCount(t *testing.T) {
	t.Parallel()
	day := 24 * time.Hour
	for _, tc := range []struct {
		name        string
		recent, old int
		removed     int
	}{
		{"one over", 0, jobstore.MaxEnded + 1, 1},
		{"one over, a hundred of them of the last day", 100, jobstore.MaxEnded - 99, 1},
		{"the last day's count towards the limit", 100, jobstore.MaxEnded, 100},
		{"at the limit", 100, jobstore.MaxEnded - 100, 0},
		{"the last day alone is over it", jobstore.MaxEnded + 1000, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, st := newStore(t)
			recent := spread("recent", tc.recent, time.Minute, 23*time.Hour)
			old := spread("old", tc.old, 2*day, day)
			insertEnded(t, st, append(recent, old...)...)
			if err := s.Started(context.Background(), running("running", "env-1")); err != nil {
				t.Fatal(err)
			}
			if got, want := purge(t, s), (jobstore.Purged{OverCount: int64(tc.removed)}); got != want {
				t.Errorf("Purge = %+v, want %+v", got, want)
			}
			// The oldest of the older ones went, which are the last that spread made.
			want := []string{"running"}
			for _, r := range append(recent, old[:len(old)-tc.removed]...) {
				want = append(want, r.id)
			}
			slices.Sort(want)
			if got := ids(t, st, `SELECT id FROM jobs`); !slices.Equal(got, want) {
				t.Errorf("%d jobs left, want %d with the oldest %d gone", len(got), len(want), tc.removed)
			}
		})
	}
}

// At the edges of the count: a job that ended exactly MinRetention ago is not yet removed, and of two that ended at the
// same moment the one with the lower ID goes.
func TestPurgeCountEdges(t *testing.T) {
	t.Parallel()
	s, st := newStore(t)
	kept := spread("new", jobstore.MaxEnded, time.Minute, time.Hour)
	insertEnded(t, st, append(slices.Clone(kept), row{"edge", jobstore.MinRetention})...)
	if got := purge(t, s); got != (jobstore.Purged{}) {
		t.Errorf("a job that ended exactly MinRetention ago: Purge = %+v, want nothing removed", got)
	}
	exec(t, st, `DELETE FROM jobs`)
	insertEnded(t, st, append(spread("new", jobstore.MaxEnded-1, time.Minute, time.Hour),
		row{"tie-a", 2 * jobstore.MinRetention}, row{"tie-b", 2 * jobstore.MinRetention})...)
	if got := purge(t, s); got.OverCount != 1 {
		t.Errorf("Purge = %+v, want one over the count", got)
	}
	if got, want := ids(t, st, `SELECT id FROM jobs WHERE id LIKE 'tie-%'`), []string{"tie-b"}; !slices.Equal(got, want) {
		t.Errorf("left %v of the tie, want %v", got, want)
	}
}

// A key goes once it is older than KeyLifetime, to the nanosecond. A job the count may remove ended longer ago than that,
// and its key was made before it ended, so no key outlives its job.
func TestPurgeRemovesExpiredKeys(t *testing.T) {
	t.Parallel()
	s, st := newStore(t)
	if jobstore.KeyLifetime > jobstore.MinRetention || jobstore.MinRetention > jobstore.Retention {
		t.Fatalf("KeyLifetime %s, MinRetention %s, Retention %s: a key would outlive its job", jobstore.KeyLifetime, jobstore.MinRetention, jobstore.Retention)
	}
	for key, age := range map[string]time.Duration{"exact": jobstore.KeyLifetime, "older": jobstore.KeyLifetime + time.Nanosecond, "young": time.Minute} {
		exec(t, st, `INSERT INTO idempotency_keys (scope, key_hash, fingerprint, created_at) VALUES ('user:a', ?, 'f', ?)`, key, clock.Add(-age).UnixNano())
	}
	if got, want := purge(t, s), (jobstore.Purged{Keys: 1}); got != want {
		t.Errorf("Purge = %+v, want %+v", got, want)
	}
	if got, want := ids(t, st, `SELECT key_hash FROM idempotency_keys`), []string{"exact", "young"}; !slices.Equal(got, want) {
		t.Errorf("left %v, want %v", got, want)
	}
}

// The hourly run purges at each tick, says what it removed and nothing when it removed nothing.
func TestPurgeRunsAtEveryTick(t *testing.T) {
	t.Parallel()
	ctx := testsupport.Context(t)
	st := storetest.New(t)
	var lines bytes.Buffer
	s := jobstore.New(st, func() time.Time { return clock }, slog.New(slog.NewTextHandler(&lines, nil)))
	insertEnded(t, st, row{"old", jobstore.Retention + time.Hour})
	ticks := make(chan time.Time)
	s.SetTicks(ticks)
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); s.RunPurge(run) }()
	// The second tick is taken only once the purge of the first has returned, and the third after that of the second.
	for range 3 {
		select {
		case ticks <- clock:
		case <-ctx.Done():
			t.Fatal("the run took no tick")
		}
	}
	cancel()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("the run did not end")
	}
	if got := ids(t, st, `SELECT id FROM jobs`); len(got) != 0 {
		t.Errorf("left %v, want nothing", got)
	}
	if got := lines.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "level=INFO") || !strings.Contains(got, "jobs=1") {
		t.Errorf("logged %q, want one line about one removed job", got)
	}
}

// A cancelled context ends the hourly run without an error line, a tick waiting or not; a purge that fails is logged.
func TestPurgeRunEndsWithItsContext(t *testing.T) {
	t.Parallel()
	ctx := testsupport.Context(t)
	st := storetest.New(t)
	var lines bytes.Buffer
	s := jobstore.New(st, nil, slog.New(slog.NewTextHandler(&lines, nil)))
	ended, cancel := context.WithCancel(ctx)
	cancel()
	for range 20 { // a waiting tick and the end of the context are taken in either order
		ticks := make(chan time.Time, 1)
		ticks <- clock
		s.SetTicks(ticks)
		s.RunPurge(ended)
	}
	if lines.Len() != 0 {
		t.Errorf("logged %q, want nothing", lines.String())
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	ticks := make(chan time.Time)
	s.SetTicks(ticks)
	run, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); s.RunPurge(run) }()
	for range 2 {
		ticks <- clock
	}
	stop()
	<-done
	if !strings.Contains(lines.String(), "level=ERROR") {
		t.Errorf("logged %q, want the failed purge", lines.String())
	}
}
