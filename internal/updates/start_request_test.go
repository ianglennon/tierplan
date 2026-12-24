// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package updates_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The two image updates hand the request that asked to the job hub (plan 49-15, JOB-04, JOB-01, D-08, D-22), so a token's
// jobs are counted as its own and a requested update never runs without its row.

// updateStarts are the two ways an image update is asked for. Each answers the job's ID.
var updateStarts = []struct {
	name  string
	start func(ctx context.Context, r *applyRig) (string, error)
}{
	{"one workload", func(ctx context.Context, r *applyRig) (string, error) {
		return r.applier.Start(ctx, r.request("web", dg('b')))
	}},
	{"several workloads", func(ctx context.Context, r *applyRig) (string, error) {
		id, _, err := r.applier.StartBulk(ctx, r.bulkRequest(dg('b'), "web", "api"))
		return id, err
	}},
}

// offeredRig is a rig with two services that each have a newer image.
func offeredRig(t *testing.T) *applyRig {
	t.Helper()
	r := newApplyRig(t, nil, swarmService("web", 'a'), swarmService("api", 'a'))
	r.offer("web", dg('b'))
	r.offer("api", dg('b'))
	return r
}

func TestStartHandsTheRequestOn(t *testing.T) {
	t.Parallel()
	for _, tc := range updateStarts {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := offeredRig(t)
			q := &jobs.Request{TokenID: "tok-1"}

			id, err := tc.start(jobs.WithRequest(testsupport.Context(t), q), r)
			if err != nil || id == "" {
				t.Fatalf("start = %q, %v; want a job", id, err)
			}
			job, err := r.hub.Wait(testsupport.Context(t), id)
			if err != nil {
				t.Fatalf("waiting for the job: %v", err)
			}
			if job.TokenID != "tok-1" {
				t.Errorf("the job's token = %q, want tok-1", job.TokenID)
			}
			if got := q.JobIDs(); !slices.Equal(got, []string{id}) {
				t.Errorf("the request's jobs = %v, want %v", got, []string{id})
			}
		})
	}
}

// noRecord is a Persister that can write no start.
type noRecord struct{}

func (noRecord) Started(context.Context, jobs.Job) error {
	return errors.New("the database is read-only")
}

func (noRecord) Ended(context.Context, jobs.Job) error { return nil }

// A requested update whose row cannot be written is refused and leaves no job, no lock, no update run and no write to the
// engine (D-08).
func TestStartNotRecordedLeavesNothing(t *testing.T) {
	t.Parallel()
	for _, tc := range updateStarts {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := offeredRig(t)
			hub := jobs.New(jobs.Options{Store: noRecord{}})
			t.Cleanup(hub.Close)
			r.applier.Jobs = hub
			q := &jobs.Request{TokenID: "tok-1"}

			id, err := tc.start(jobs.WithRequest(testsupport.Context(t), q), r)
			if !errors.Is(err, jobs.ErrNotRecorded) || id != "" {
				t.Fatalf("start = %q, %v; want jobs.ErrNotRecorded and no job", id, err)
			}
			if !q.NotRecorded() {
				t.Error("the request does not say its start was not recorded")
			}
			if left := hub.List(func(jobs.Job) bool { return true }); len(left) != 0 {
				t.Errorf("the hub holds %+v, want no job", left)
			}
			if held, ok := r.locks.Held(r.envID); ok {
				t.Errorf("the environment's lock is still held by %+v", held)
			}
			var runs int
			if err := r.st.Read.QueryRow(`SELECT COUNT(*) FROM image_update_runs`).Scan(&runs); err != nil {
				t.Fatal(err)
			}
			if runs != 0 {
				t.Errorf("update runs on record = %d, want none", runs)
			}
			if n := len(r.fake.ServiceUpdates()); n != 0 {
				t.Errorf("service updates = %d, want none", n)
			}
		})
	}
}
