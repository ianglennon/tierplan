// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package jobstore_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/internal/store"
)

// The idempotency keys of starts and their jobs (plan 49-12, JOB-03: D-19, D-20, D-45).

var testKey = jobs.Key{Scope: "user:a", Hash: "hash-1", Fingerprint: "print-1"}

// keyed is the context of a start that was sent with the key.
func keyed(k jobs.Key) context.Context {
	return jobs.WithRequest(context.Background(), &jobs.Request{Key: &k})
}

// startedAt is a running job created at the given moment.
func startedAt(id string, at time.Time) jobs.Job {
	return jobs.Job{ID: id, Kind: "pull", EnvID: "env-1", Owner: "user:a", State: jobs.JobRunning, CreatedAt: at}
}

func count(t *testing.T, st *store.Store, table string) int {
	t.Helper()
	var n int
	if err := st.Read.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func jobIDs(list []jobs.Job) []string {
	out := []string{}
	for _, j := range list {
		out = append(out, j.ID)
	}
	return out
}

func find(t *testing.T, s *jobstore.Store, k jobs.Key, now time.Time) (jobs.RecordedKey, bool) {
	t.Helper()
	rec, ok, err := s.FindKey(context.Background(), k.Scope, k.Hash, now)
	if err != nil {
		t.Fatal(err)
	}
	return rec, ok
}

// The key's row and the job's row are one transaction: both are there or neither is (D-19).
func TestStartedWithAKey(t *testing.T) {
	t.Parallel()

	t.Run("both rows", func(t *testing.T) {
		t.Parallel()
		s, st := newStore(t)
		if err := s.Started(keyed(testKey), startedAt("job-1", clock)); err != nil {
			t.Fatal(err)
		}
		rec, ok := find(t, s, testKey, clock)
		if !ok || rec.Fingerprint != "print-1" || !slices.Equal(jobIDs(rec.Jobs), []string{"job-1"}) {
			t.Fatalf("FindKey = %+v, %v; want the key with job-1", rec, ok)
		}
		if count(t, st, "idempotency_keys") != 1 || count(t, st, "jobs") != 1 {
			t.Error("want one key row and one job row")
		}
	})

	t.Run("the job's write fails", func(t *testing.T) {
		t.Parallel()
		s, st := newStore(t)
		job := startedAt("job-1", clock)
		job.EnvID = "no-such-env" // the row's foreign key refuses it, after the key's row was written
		if err := s.Started(keyed(testKey), job); err == nil {
			t.Fatal("Started succeeded for an environment that does not exist")
		}
		if keys, rows := count(t, st, "idempotency_keys"), count(t, st, "jobs"); keys != 0 || rows != 0 {
			t.Errorf("%d key rows and %d job rows, want neither", keys, rows)
		}
	})

	t.Run("the start is refused as not recorded", func(t *testing.T) {
		t.Parallel()
		s, st := newStore(t)
		hub := jobs.New(jobs.Options{Store: s})
		t.Cleanup(hub.Close)
		_, err := hub.StartFor(keyed(testKey), jobs.Spec{Kind: "pull", EnvID: "no-such-env", Owner: "user:a"},
			func(context.Context, *jobs.Reporter) { t.Error("the job ran") })
		if !errors.Is(err, jobs.ErrNotRecorded) {
			t.Fatalf("StartFor = %v, want ErrNotRecorded", err)
		}
		if keys, rows := count(t, st, "idempotency_keys"), count(t, st, "jobs"); keys != 0 || rows != 0 {
			t.Errorf("%d key rows and %d job rows, want neither", keys, rows)
		}
	})

	t.Run("a second job of the key", func(t *testing.T) {
		t.Parallel()
		s, st := newStore(t)
		if err := s.Started(keyed(testKey), startedAt("job-1", clock)); err != nil {
			t.Fatal(err)
		}
		if err := s.SaveAnswer(context.Background(), testKey.Scope, testKey.Hash, []byte(`{"a":1}`)); err != nil {
			t.Fatal(err)
		}
		// Jobs of one request start side by side, so the second one written may have been made first.
		if err := s.Started(keyed(testKey), startedAt("job-2", clock.Add(-time.Millisecond))); err != nil {
			t.Fatal(err)
		}
		rec, _ := find(t, s, testKey, clock)
		if !slices.Equal(jobIDs(rec.Jobs), []string{"job-2", "job-1"}) || string(rec.Answer) != `{"a":1}` {
			t.Errorf("FindKey = %v with answer %s, want both jobs, oldest first, and the key's row left alone", jobIDs(rec.Jobs), rec.Answer)
		}
		if n := count(t, st, "idempotency_keys"); n != 1 {
			t.Errorf("%d key rows, want one", n)
		}
	})

	t.Run("another fingerprint", func(t *testing.T) {
		t.Parallel()
		s, st := newStore(t)
		if err := s.Started(keyed(testKey), startedAt("job-1", clock)); err != nil {
			t.Fatal(err)
		}
		other := testKey
		other.Fingerprint = "print-2"
		if err := s.Started(keyed(other), startedAt("job-2", clock)); err == nil {
			t.Fatal("Started succeeded with another fingerprint under a key in use")
		}
		if rec, _ := find(t, s, testKey, clock); rec.Fingerprint != "print-1" || count(t, st, "jobs") != 1 {
			t.Errorf("fingerprint %s with %d job rows, want the first start alone", rec.Fingerprint, count(t, st, "jobs"))
		}
	})

	t.Run("no key", func(t *testing.T) {
		t.Parallel()
		s, st := newStore(t)
		for id, ctx := range map[string]context.Context{
			"job-1": context.Background(),
			"job-2": jobs.WithRequest(context.Background(), &jobs.Request{TokenID: "t1"}),
		} {
			if err := s.Started(ctx, startedAt(id, clock)); err != nil {
				t.Fatal(err)
			}
		}
		var referenced int
		if err := st.Read.QueryRow(`SELECT COUNT(*) FROM jobs WHERE idem_scope IS NOT NULL OR idem_key IS NOT NULL`).Scan(&referenced); err != nil {
			t.Fatal(err)
		}
		if n := count(t, st, "idempotency_keys"); n != 0 || referenced != 0 {
			t.Errorf("%d key rows and %d jobs naming a key, want none", n, referenced)
		}
	})
}

// A key is found for its own scope, with its jobs oldest first, and for 24 hours from its first use (D-16, D-45).
func TestFindKey(t *testing.T) {
	t.Parallel()
	s, _ := newStore(t)
	for i, id := range []string{"job-b", "job-a"} {
		if err := s.Started(keyed(testKey), startedAt(id, clock.Add(time.Duration(i)*time.Second))); err != nil {
			t.Fatal(err)
		}
	}
	rec, ok := find(t, s, testKey, clock.Add(time.Hour))
	if !ok || !slices.Equal(jobIDs(rec.Jobs), []string{"job-b", "job-a"}) {
		t.Fatalf("FindKey = %v, %v; want the jobs oldest first", jobIDs(rec.Jobs), ok)
	}
	if got := rec.Jobs[0]; got.State != jobs.JobRunning || got.EnvID != "env-1" || got.Owner != "user:a" {
		t.Errorf("job = %+v, want it as recorded", got)
	}
	for name, k := range map[string]jobs.Key{
		"another scope": {Scope: "token:a", Hash: testKey.Hash},
		"another key":   {Scope: testKey.Scope, Hash: "hash-2"},
	} {
		if _, ok := find(t, s, k, clock); ok {
			t.Errorf("%s: found", name)
		}
	}

	if _, ok := find(t, s, testKey, clock.Add(jobstore.KeyLifetime-time.Nanosecond)); !ok {
		t.Error("not found just before 24 hours")
	}
	later := clock.Add(jobstore.KeyLifetime)
	if _, ok := find(t, s, testKey, later); ok {
		t.Error("found 24 hours after its first use")
	}
	// No purge has run: the expired row is still there, and a new start takes its place, with its own job only.
	other := testKey
	other.Fingerprint = "print-2"
	if err := s.Started(keyed(other), startedAt("job-new", later)); err != nil {
		t.Fatal(err)
	}
	rec, ok = find(t, s, testKey, later)
	if !ok || rec.Fingerprint != "print-2" || rec.Answer != nil || !slices.Equal(jobIDs(rec.Jobs), []string{"job-new"}) {
		t.Errorf("FindKey = %+v %v, %v; want the new use alone", rec.Fingerprint, jobIDs(rec.Jobs), ok)
	}
}

// The first answer is kept byte for byte, and a key without one says so.
func TestSaveAnswer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, st := newStore(t)
	if err := s.Started(keyed(testKey), startedAt("job-1", clock)); err != nil {
		t.Fatal(err)
	}
	if rec, ok := find(t, s, testKey, clock); !ok || rec.Answer != nil {
		t.Fatalf("answer before one is saved = %q (found %v), want none", rec.Answer, ok)
	}
	first := []byte("{\"jobId\":\"job-1\",\"ref\":\"a <b> \u00e9\"}")
	for _, answer := range [][]byte{first, []byte(`{"jobId":"second"}`)} {
		if err := s.SaveAnswer(ctx, testKey.Scope, testKey.Hash, answer); err != nil {
			t.Fatal(err)
		}
	}
	if rec, _ := find(t, s, testKey, clock); string(rec.Answer) != string(first) {
		t.Errorf("answer = %s, want the first one, byte for byte", rec.Answer)
	}
	// A key that has no row, as when nothing started, stores nothing and is no error.
	if err := s.SaveAnswer(ctx, testKey.Scope, "hash-2", first); err != nil {
		t.Fatal(err)
	}
	if n := count(t, st, "idempotency_keys"); n != 1 {
		t.Errorf("%d key rows, want one", n)
	}
}
