// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package jobstore_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// stored is the size in bytes of the items column of a job, and its shortened column.
func stored(t *testing.T, st *store.Store, id string) (size int, shortened bool) {
	t.Helper()
	if err := st.Read.QueryRow(`SELECT length(CAST(items AS BLOB)), shortened FROM jobs WHERE id = ?`, id).Scan(&size, &shortened); err != nil {
		t.Fatal(err)
	}
	return size, shortened
}

// ended is a finished job of two items, each with a detail and a result, the first detail as given.
func ended(id, detail string) jobs.Job {
	job := running(id, "env-1",
		jobs.Item{ID: "i1", Label: "one", State: jobs.ItemFailed, Code: "rejected", Message: "Docker rejected it.", Detail: detail,
			Result: map[string]string{"digest": "sha256:one"}},
		jobs.Item{ID: "i2", Label: "two", State: jobs.ItemDone, Detail: "a second detail", Result: map[string]string{"digest": "sha256:two"}})
	job.State, job.FinishedAt = jobs.JobPartial, clock
	return job
}

// record writes the start and the end of a job.
func record(t *testing.T, s *jobstore.Store, job jobs.Job) {
	t.Helper()
	start := job
	start.State, start.FinishedAt, start.Items = jobs.JobRunning, jobs.Job{}.FinishedAt, nil
	if err := s.Started(context.Background(), start); err != nil {
		t.Fatal(err)
	}
	if err := s.Ended(context.Background(), job); err != nil {
		t.Fatal(err)
	}
}

// Items of up to MaxItemsBytes are stored whole. One byte more drops every detail, and if that is not enough every result
// too: never an item, a state, a code or a message (D-03, D-37).
func TestStoredJobIsShortened(t *testing.T) {
	t.Parallel()
	s, st := newStore(t)
	record(t, s, ended("bare", ""))
	bare, shortened := stored(t, st, "bare")
	if shortened {
		t.Fatal("a small job reads shortened")
	}
	// Every byte of padding is one byte of the column.
	pad := strings.Repeat("a", jobstore.MaxItemsBytes-bare)

	record(t, s, ended("exact", pad))
	if size, shortened := stored(t, st, "exact"); size != jobstore.MaxItemsBytes || shortened {
		t.Errorf("at the size: %d bytes, shortened %v; want %d bytes, unchanged", size, shortened, jobstore.MaxItemsBytes)
	}
	if got := get(t, s, "exact"); got.Shortened || got.Items[0].Detail != pad || got.Items[1].Detail != "a second detail" {
		t.Errorf("at the size the job was changed: shortened %v", got.Shortened)
	}

	record(t, s, ended("over", pad+"a"))
	if size, shortened := stored(t, st, "over"); size > jobstore.MaxItemsBytes || !shortened {
		t.Errorf("one byte over: %d bytes, shortened %v; want it cut", size, shortened)
	}
	got := get(t, s, "over")
	if !got.Shortened || len(got.Items) != 2 || got.State != jobs.JobPartial {
		t.Fatalf("one byte over: %+v, want the job, partial, with both items and shortened", got)
	}
	for i, it := range got.Items {
		if it.Detail != "" || it.Result["digest"] == "" {
			t.Errorf("item %d: detail of %d bytes, result %v; want no detail and the result kept", i, len(it.Detail), it.Result)
		}
	}
	if it := got.Items[0]; it.State != jobs.ItemFailed || it.Code != "rejected" || it.Message != "Docker rejected it." {
		t.Errorf("item 0 = %q %q %q, want its state, code and message", it.State, it.Code, it.Message)
	}

	big := ended("results", "a detail")
	big.Items[0].Result = map[string]string{"output": strings.Repeat("r", jobstore.MaxItemsBytes)}
	record(t, s, big)
	if size, shortened := stored(t, st, "results"); size > jobstore.MaxItemsBytes || !shortened {
		t.Errorf("large results: %d bytes, shortened %v; want them cut", size, shortened)
	}
	got = get(t, s, "results")
	if !got.Shortened || len(got.Items) != 2 {
		t.Fatalf("large results: %+v, want both items and shortened", got)
	}
	for i, it := range got.Items {
		if it.Detail != "" || it.Result == nil || len(it.Result) != 0 {
			t.Errorf("item %d: detail %q, %d results; want neither, the result an empty map", i, it.Detail, len(it.Result))
		}
	}
	if big.Items[0].Detail == "" || len(big.Items[0].Result) != 1 {
		t.Error("shortening changed the job it was given")
	}
}

// A job of very many items keeps every one of them with its code and message, above the size: it is the size at which texts
// are dropped, not a maximum (D-37). It says shortened only when there was something to drop.
func TestStoredJobKeepsEveryItemAboveTheSize(t *testing.T) {
	t.Parallel()
	const n = 5000
	s, st := newStore(t)
	for _, tc := range []struct {
		id     string
		detail string
	}{{"no-texts", ""}, {"with-texts", "conflict: the image is being used by a running container"}} {
		job := ended(tc.id, "")
		job.Kind, job.Items = "janitor_run", make([]jobs.Item, n)
		for i := range job.Items {
			job.Items[i] = jobs.Item{
				ID: fmt.Sprintf("image-%05d", i), Label: fmt.Sprintf("registry.example.com/app:%05d", i), State: jobs.ItemFailed,
				Code: "in_use", Message: "The image is in use.", Detail: tc.detail,
			}
		}
		record(t, s, job)
		size, shortened := stored(t, st, tc.id)
		if size <= jobstore.MaxItemsBytes || shortened != (tc.detail != "") {
			t.Errorf("%s: %d bytes, shortened %v; want above %d, shortened %v", tc.id, size, shortened, jobstore.MaxItemsBytes, tc.detail != "")
		}
		got := get(t, s, tc.id)
		if len(got.Items) != n {
			t.Fatalf("%s: %d items, want %d", tc.id, len(got.Items), n)
		}
		for i, it := range got.Items {
			if it.ID != job.Items[i].ID || it.State != jobs.ItemFailed || it.Code != "in_use" || it.Message != "The image is in use." || it.Detail != "" {
				t.Fatalf("%s: item %d = %+v", tc.id, i, it)
			}
		}
	}
}

// The start row is subject to the same rule, and a job marked interrupted, whose items are those of its start, still says
// that it was shortened.
func TestStoredJobIsShortenedFromItsStart(t *testing.T) {
	t.Parallel()
	s, st := newStore(t)
	job := running("job-1", "env-1", jobs.Item{ID: "i1", Label: "one", State: jobs.ItemWaiting, Detail: strings.Repeat("d", jobstore.MaxItemsBytes)})
	if err := s.Started(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	if size, shortened := stored(t, st, "job-1"); size > jobstore.MaxItemsBytes || !shortened {
		t.Fatalf("the start row: %d bytes, shortened %v; want it cut", size, shortened)
	}
	if _, err := s.MarkInterrupted(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := get(t, s, "job-1"); !got.Shortened || got.State != jobs.JobInterrupted {
		t.Errorf("marked: state %q, shortened %v; want interrupted and still shortened", got.State, got.Shortened)
	}
}

// Only the record is shortened: the hub that ran the job goes on answering with every word of it.
func TestStoredJobIsShortenedAndTheHubsCopyIsNot(t *testing.T) {
	t.Parallel()
	s, _ := newStore(t)
	h := jobs.New(jobs.Options{Store: s})
	t.Cleanup(h.Close)
	long := strings.Repeat("x", jobstore.MaxItemsBytes)
	job, err := h.Start(jobs.Spec{Kind: "pull", EnvID: "env-1", Owner: "user:a", Items: []jobs.ItemSpec{{ID: "i1", Label: "one"}}},
		func(_ context.Context, r *jobs.Reporter) {
			r.Finish("i1", jobs.ItemDone, "", "", map[string]string{"output": long})
		})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Wait(testsupport.Context(t), job.ID); err != nil {
		t.Fatal(err)
	}
	h.Close()
	held, ok := h.Get(job.ID)
	if !ok || held.Shortened || held.Items[0].Result["output"] != long {
		t.Errorf("the hub's copy: found %v, shortened %v; want it whole", ok, held.Shortened)
	}
	if got := get(t, s, job.ID); !got.Shortened || len(got.Items[0].Result) != 0 {
		t.Errorf("the record: shortened %v, %d results; want it cut", got.Shortened, len(got.Items[0].Result))
	}
}
