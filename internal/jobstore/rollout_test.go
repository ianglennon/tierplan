// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package jobstore_test

import (
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// TestRolloutJob: the job of a rollout is written over as the rollout stands, one row for one ID.
func TestRolloutJob(t *testing.T) {
	ctx := testsupport.Context(t)
	db := storetest.New(t)
	now := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	s := jobstore.New(db, func() time.Time { return now }, slog.New(slog.DiscardHandler))
	if jobstore.RolloutJobKind != "fleet.update" {
		t.Fatalf("the kind is %q", jobstore.RolloutJobKind)
	}

	write := func(job jobstore.RolloutJob) {
		t.Helper()
		tx, err := db.Write.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if err := s.WriteRollout(ctx, tx, job); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	// read is the job in one line, and each of its items in one.
	read := func(id string) []string {
		t.Helper()
		job, found, err := s.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if !found {
			return nil
		}
		ended := ""
		if !job.FinishedAt.IsZero() {
			ended = " ended " + job.FinishedAt.Sub(now).String()
		}
		out := []string{fmt.Sprintf("%s %s env=%q by %s started %v%s", job.Kind, job.State, job.EnvID, job.Owner, job.CreatedAt.Sub(now), ended)}
		for _, it := range job.Items {
			out = append(out, strings.TrimSpace(fmt.Sprintf("%s|%s|%s %s", it.ID, it.Label, it.State, it.Code)))
		}
		return out
	}
	want := func(when, id string, lines ...string) {
		t.Helper()
		if got := read(id); !slices.Equal(got, lines) {
			t.Fatalf("%s:\n got %q\nwant %q", when, got, lines)
		}
		var rows int
		if err := db.Read.QueryRow(`SELECT COUNT(*) FROM jobs WHERE id = ?`, id).Scan(&rows); err != nil || rows != 1 {
			t.Fatalf("%s: %d rows, %v", when, rows, err)
		}
	}

	job := jobstore.RolloutJob{
		ID: "j1", Owner: "u-1", StartedAt: now, State: jobs.JobRunning,
		Items: []jobstore.RolloutItem{
			{ID: "a/proxy", Label: "Proxy: alpha", State: jobs.ItemRunning},
			{ID: "a/agent", Label: "Agent: alpha", State: jobs.ItemWaiting},
		},
	}
	running := []string{`fleet.update running env="" by u-1 started 0s`, "a/proxy|Proxy: alpha|running", "a/agent|Agent: alpha|waiting"}
	write(job)
	want("started", "j1", running...)
	write(job)
	want("told twice", "j1", running...)

	if _, err := s.MarkInterrupted(ctx); err != nil {
		t.Fatal(err)
	}
	if got := read("j1"); got[0] == running[0] {
		t.Fatalf("MarkInterrupted left the job: %q", got)
	}
	write(job)
	want("brought back", "j1", running...)

	for _, c := range []struct {
		name, state, agents, code, want string
	}{
		{name: "all done", state: jobs.JobDone, agents: jobs.ItemDone, want: "done"},
		{name: "something not updated", state: jobs.JobDone, agents: jobs.ItemSkipped, code: "offline", want: "partial"},
		{name: "ended or superseded", state: jobs.JobCancelled, agents: jobs.ItemCancelled, want: "cancelled"},
		{name: "failed at the server", state: jobs.JobFailed, agents: jobs.ItemSkipped, want: "failed"},
	} {
		end := job
		end.ID, end.State, end.FinishedAt = c.name, c.state, now.Add(time.Minute)
		end.Items = []jobstore.RolloutItem{
			{ID: "a/proxy", Label: "Proxy: alpha", State: jobs.ItemDone},
			{ID: "a/agent", Label: "Agent: alpha", State: c.agents, Code: c.code},
		}
		lines := []string{
			"fleet.update " + c.want + ` env="" by u-1 started 0s ended 1m0s`, "a/proxy|Proxy: alpha|done",
			strings.TrimSpace("a/agent|Agent: alpha|" + c.agents + " " + c.code),
		}
		write(end)
		want(c.name, end.ID, lines...)
		write(end)
		want(c.name+", told twice", end.ID, lines...)
		// A rollout that is opened again, as after an update of TierPlan that was rolled back, runs again.
		end.State, end.FinishedAt, end.Items = jobs.JobRunning, time.Time{}, job.Items
		write(end)
		want(c.name+", open again", end.ID, running...)
	}

	// A job of another kind with the ID is nobody's to write over.
	tx, err := db.Write.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateStarted(ctx, tx, jobstore.UpdateJob{ID: "other", Owner: "u-2", StartedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	before := read("other")
	job.ID = "other"
	write(job)
	if got := read("other"); !slices.Equal(got, before) {
		t.Fatalf("a job of another kind was written over:\n got %q\nwant %q", got, before)
	}
}
