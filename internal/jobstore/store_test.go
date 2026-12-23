// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package jobstore_test

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// clock is the time of the record in these tests.
var clock = time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

// newStore is a record of jobs on a fresh database that holds the environment env-1.
func newStore(t *testing.T) (*jobstore.Store, *store.Store) {
	t.Helper()
	st := storetest.New(t)
	exec(t, st, `INSERT INTO environments (id, kind, name, socket_path, enabled, created_at, updated_at) VALUES ('env-1', 'agent', 'e', '', 1, 1, 1)`)
	return jobstore.New(st, func() time.Time { return clock }, slog.New(slog.DiscardHandler)), st
}

func exec(t *testing.T, st *store.Store, query string, args ...any) {
	t.Helper()
	if _, err := st.Write.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// columns is every column of every row of the jobs table, as text.
func columns(t *testing.T, st *store.Store) []string {
	t.Helper()
	rows, err := st.Read.Query(`SELECT * FROM jobs`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	names, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for rows.Next() {
		vals := make([]sql.NullString, len(names))
		ptrs := make([]any, len(names))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		for i, v := range vals {
			out = append(out, names[i]+"="+v.String)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func get(t *testing.T, s *jobstore.Store, id string) jobs.Job {
	t.Helper()
	job, ok, err := s.Get(context.Background(), id)
	if err != nil || !ok {
		t.Fatalf("Get(%s) = %v, %v; want the job", id, ok, err)
	}
	return job
}

// A job is read back as it was recorded: at its start as running, at its end with everything the unified route shows.
func TestAJobIsReadBackAsItWasRecorded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := newStore(t)
	created := time.Date(2026, 12, 23, 11, 0, 0, 123, time.UTC)
	job := jobs.Job{
		ID: "job-1", Kind: "pull", EnvID: "env-1", Owner: "user:a", State: jobs.JobRunning, CreatedAt: created,
		Items: []jobs.Item{{ID: "i1", Label: "one", State: jobs.ItemWaiting, Subs: []jobs.Sub{}, Result: map[string]string{}}},
	}
	if err := s.Started(ctx, job); err != nil {
		t.Fatal(err)
	}
	if got := get(t, s, "job-1"); !reflect.DeepEqual(got, job) {
		t.Errorf("after the start = %+v, want %+v", got, job)
	}

	job.State, job.FinishedAt = jobs.JobPartial, created.Add(time.Minute)
	job.Items = []jobs.Item{
		{
			ID: "i1", Label: "one", Parent: "g", Kind: "service", State: jobs.ItemFailed, Code: "rejected", Message: "Docker rejected it.",
			Detail: "no such network", Current: 3, Total: 9, Unit: "bytes", Done: 1, Count: 4, Subs: []jobs.Sub{},
			Result: map[string]string{"digest": "sha256:abc"},
		},
		{ID: "i2", Label: "two", State: jobs.ItemDone, Subs: []jobs.Sub{}, Result: map[string]string{}},
	}
	if err := s.Ended(ctx, job); err != nil {
		t.Fatal(err)
	}
	if got := get(t, s, "job-1"); !reflect.DeepEqual(got, job) {
		t.Errorf("after the end = %+v, want %+v", got, job)
	}
	// An ended row is not written again.
	later := job
	later.State = jobs.JobDone
	if err := s.Ended(ctx, later); err != nil {
		t.Fatal(err)
	}
	if got := get(t, s, "job-1"); got.State != jobs.JobPartial {
		t.Errorf("a second end changed the state to %q", got.State)
	}
}

// A job without items is stored with an empty list, never null, and a job of no environment with a null environment.
func TestAJobWithoutItemsOrEnvironment(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, st := newStore(t)
	job := jobs.Job{ID: "job-1", Kind: "acme", Owner: "user:a", State: jobs.JobRunning, CreatedAt: clock}
	if err := s.Started(ctx, job); err != nil {
		t.Fatal(err)
	}
	if got := get(t, s, "job-1"); got.Items == nil || len(got.Items) != 0 || got.EnvID != "" || !got.FinishedAt.IsZero() {
		t.Errorf("Get = %+v, want an empty list of items, no environment and no end", got)
	}
	var env sql.NullString
	var items string
	if err := st.Read.QueryRow(`SELECT env_id, items FROM jobs WHERE id = 'job-1'`).Scan(&env, &items); err != nil {
		t.Fatal(err)
	}
	if env.Valid || items != "[]" {
		t.Errorf("env_id = %v, items = %q; want null and []", env, items)
	}
}

// A job the record does not hold is not there, which is no error; a job that ends without a row writes none.
func TestAJobThatWasNeverRecorded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, st := newStore(t)
	if _, ok, err := s.Get(ctx, "nothing"); ok || err != nil {
		t.Errorf("Get = %v, %v; want not there and no error", ok, err)
	}
	if err := s.Ended(ctx, jobs.Job{ID: "nothing", Kind: "pull", State: jobs.JobDone, FinishedAt: clock}); err != nil {
		t.Errorf("Ended = %v, want no error", err)
	}
	if got := columns(t, st); len(got) != 0 {
		t.Errorf("the table holds %v, want nothing", got)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.Get(ctx, "nothing"); ok || err == nil {
		t.Errorf("Get on a closed database = %v, %v; want an error", ok, err)
	}
}

// A job's Meta, its output lines and the sub-parts of its items never reach the database, at its start or at its end
// (D-02, T-49-01). The job runs on a hub, so this holds for whatever the hub hands the record.
func TestNeitherMetaNorOutputNorSubItemsAreStored(t *testing.T) {
	t.Parallel()
	const sentinel = "SENTINEL-4c1d"
	s, st := newStore(t)
	h := jobs.New(jobs.Options{Store: s})
	t.Cleanup(h.Close)
	job, err := h.Start(jobs.Spec{
		Kind: "pull", EnvID: "env-1", Owner: "user:a", Meta: map[string]string{"request": sentinel},
		Items: []jobs.ItemSpec{{ID: "i1", Label: "one"}},
	}, func(_ context.Context, r *jobs.Reporter) {
		r.Output("output " + sentinel)
		r.Update("i1", func(it *jobs.Item) { it.Subs = []jobs.Sub{{ID: sentinel, Status: sentinel}} })
		r.Finish("i1", jobs.ItemDone, "", "", map[string]string{"digest": "sha256:kept"})
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Wait(testsupport.Context(t), job.ID); err != nil {
		t.Fatal(err)
	}
	h.Close()
	all := fmt.Sprint(columns(t, st))
	if strings.Contains(all, sentinel) {
		t.Errorf("a column holds the sentinel: %s", all)
	}
	if !strings.Contains(all, "sha256:kept") || !strings.Contains(all, "state=done") {
		t.Errorf("the row does not hold the job's end: %s", all)
	}
}
