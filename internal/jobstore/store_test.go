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

// An item's StoredResult is what the record keeps in place of its result, at the end of the job.
func TestTheStoredResultReplacesTheResult(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := newStore(t)
	job := jobs.Job{
		ID: "job-1", Kind: "service_write", Owner: "user:a", State: jobs.JobRunning, CreatedAt: time.Unix(1, 0).UTC(),
		Items: []jobs.Item{{ID: "i1", Label: "one", State: jobs.ItemRunning}},
	}
	if err := s.Started(ctx, job); err != nil {
		t.Fatal(err)
	}
	job.State, job.FinishedAt = jobs.JobFailed, time.Unix(2, 0).UTC()
	job.Items[0].State = jobs.ItemFailed
	job.Items[0].Result = map[string]string{"problem": "whole"}
	job.Items[0].StoredResult = map[string]string{"problem": "masked"}
	if err := s.Ended(ctx, job); err != nil {
		t.Fatal(err)
	}
	if got, want := get(t, s, "job-1").Items[0].Result, map[string]string{"problem": "masked"}; !reflect.DeepEqual(got, want) {
		t.Errorf("stored result = %v, want %v", got, want)
	}
	if job.Items[0].Result["problem"] != "whole" {
		t.Error("recording the job changed the caller's result")
	}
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

// running is a job as its start records it.
func running(id, envID string, items ...jobs.Item) jobs.Job {
	return jobs.Job{ID: id, Kind: "pull", EnvID: envID, Owner: "user:a", State: jobs.JobRunning, CreatedAt: clock.Add(-time.Hour), Items: items}
}

// A row still running when the server starts belongs to a process that is gone: it ends interrupted, at the time of the
// start, with every item failed, and a second start finds nothing left to mark (D-06).
func TestMarkInterruptedEndsTheRunningRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, st := newStore(t)
	two := running("two-items", "env-1",
		jobs.Item{ID: "i1", Label: "one", Kind: "step", State: jobs.ItemWaiting},
		jobs.Item{ID: "i2", Label: "two", Parent: "i1", State: jobs.ItemWaiting})
	for _, job := range []jobs.Job{two, running("no-items", "")} {
		if err := s.Started(ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	ended := []string{jobs.JobDone, jobs.JobPartial, jobs.JobFailed, jobs.JobCancelled, jobs.JobInterrupted}
	before := map[string]jobs.Job{}
	for _, state := range ended {
		job := running("ended-"+state, "env-1", jobs.Item{ID: "i1", Label: "one", State: jobs.ItemWaiting})
		if err := s.Started(ctx, job); err != nil {
			t.Fatal(err)
		}
		job.State, job.FinishedAt = state, clock.Add(-time.Minute)
		job.Items[0].State, job.Items[0].Message = jobs.ItemDone, "as it was"
		if err := s.Ended(ctx, job); err != nil {
			t.Fatal(err)
		}
		before[job.ID] = get(t, s, job.ID)
	}

	n, err := s.MarkInterrupted(ctx)
	if err != nil || n != 2 {
		t.Fatalf("MarkInterrupted = %d, %v; want 2", n, err)
	}
	got := get(t, s, "two-items")
	if got.State != jobs.JobInterrupted || !got.FinishedAt.Equal(clock) {
		t.Errorf("state %q, finished %s; want interrupted at %s", got.State, got.FinishedAt, clock)
	}
	if len(got.Items) != 2 || got.Items[0].Label != "one" || got.Items[0].Kind != "step" || got.Items[1].Parent != "i1" {
		t.Fatalf("items = %+v, want both as they were started", got.Items)
	}
	for _, it := range got.Items {
		if it.State != jobs.ItemFailed || it.Code != jobs.CodeInterrupted ||
			it.Message != "TierPlan stopped before this job had ended. How far it got is not known." {
			t.Errorf("item %s = %q %q %q, want failed, interrupted and the sentence", it.ID, it.State, it.Code, it.Message)
		}
	}
	if got := get(t, s, "no-items"); got.State != jobs.JobInterrupted || got.Items == nil || len(got.Items) != 0 || got.FinishedAt.IsZero() {
		t.Errorf("a job without items = %+v, want interrupted with an empty list and an end", got)
	}
	for id, want := range before {
		if got := get(t, s, id); !reflect.DeepEqual(got, want) {
			t.Errorf("%s was rewritten: %+v, want %+v", id, got, want)
		}
	}
	marked := columns(t, st)
	if n, err := s.MarkInterrupted(ctx); err != nil || n != 0 {
		t.Fatalf("a second MarkInterrupted = %d, %v; want 0", n, err)
	}
	if got := columns(t, st); !reflect.DeepEqual(got, marked) {
		t.Errorf("a second MarkInterrupted changed rows: %v", got)
	}
}

// Removing an environment takes its job rows with it and leaves a job of no environment (D-09). A job that ends after its
// environment has gone writes nothing and is no error.
func TestRemovingAnEnvironmentTakesItsJobs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, st := newStore(t)
	for _, job := range []jobs.Job{running("of-env", "env-1"), running("of-none", "")} {
		if err := s.Started(ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	exec(t, st, `DELETE FROM environments WHERE id = 'env-1'`)
	late := running("of-env", "env-1")
	late.State, late.FinishedAt = jobs.JobDone, clock
	if err := s.Ended(ctx, late); err != nil {
		t.Errorf("Ended after the environment has gone = %v, want no error", err)
	}
	if _, ok, err := s.Get(ctx, "of-env"); ok || err != nil {
		t.Errorf("Get(of-env) = %v, %v; want the row gone", ok, err)
	}
	get(t, s, "of-none")
}

// The row names the token that started the job, and the job read back from it does too; a start of the system names none
// (D-02).
func TestStartForTokenIsStored(t *testing.T) {
	t.Parallel()
	s, st := newStore(t)
	h := jobs.New(jobs.Options{Store: s})
	t.Cleanup(h.Close)
	run := func(context.Context, *jobs.Reporter) {}
	ctx := jobs.WithRequest(context.Background(), &jobs.Request{TokenID: "tok-1"})
	byToken, err := h.StartFor(ctx, jobs.Spec{Kind: "pull", EnvID: "env-1", Owner: "user:a"}, run)
	if err != nil {
		t.Fatal(err)
	}
	bySystem, err := h.Start(jobs.Spec{Kind: "pull", EnvID: "env-1", Owner: "system:x"}, run)
	if err != nil {
		t.Fatal(err)
	}
	// Close returns once both ends are written, so what is read below is the row after its update.
	h.Close()
	for id, want := range map[string]string{byToken.ID: "tok-1", bySystem.ID: ""} {
		var column string
		if err := st.Read.QueryRow(`SELECT token_id FROM jobs WHERE id = ?`, id).Scan(&column); err != nil {
			t.Fatal(err)
		}
		if column != want {
			t.Errorf("token_id of the row = %q, want %q", column, want)
		}
		if got := get(t, s, id); got.TokenID != want || !got.Finished() {
			t.Errorf("the job read back has token %q and state %q, want %q and ended", got.TokenID, got.State, want)
		}
	}
}
