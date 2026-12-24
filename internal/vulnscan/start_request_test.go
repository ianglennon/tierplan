// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package vulnscan

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// A scan on demand hands the request that asked to the job hub (plan 49-15, JOB-04, JOB-01, D-08, D-22), so a token's
// scans are counted as its own and a requested scan never runs without its row.

// askedScan starts a scan of one image as a request of the token tok-1 does.
func (f *odFix) askedScan(q *jobs.Request, digest string) (jobs.Job, error) {
	f.t.Helper()
	return f.od.Start(jobs.WithRequest(testsupport.Context(f.t), q), StartRequest{
		EnvID: "env-a", Scope: ScanScope{Image: digest}, Owner: "user:u1",
		Actor: audit.Actor{Type: audit.ActorUser, ID: "u1", Name: "Una"},
	})
}

func TestStartHandsTheRequestOn(t *testing.T) {
	f := newODFix(t, "env-a")
	k := storeKey(1)
	f.addClassic("env-a", "agent-a", k)
	q := &jobs.Request{TokenID: "tok-1"}

	job, err := f.askedScan(q, k.Digest)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if job.TokenID != "tok-1" {
		t.Errorf("the job's token = %q, want tok-1", job.TokenID)
	}
	if got := q.JobIDs(); !slices.Equal(got, []string{job.ID}) {
		t.Errorf("the request's jobs = %v, want %v", got, []string{job.ID})
	}
	f.wait(job.ID)
}

// noRecord is a Persister that can write no start.
type noRecord struct{}

func (noRecord) Started(context.Context, jobs.Job) error {
	return errors.New("the database is read-only")
}

func (noRecord) Ended(context.Context, jobs.Job) error { return nil }

// A requested scan whose row cannot be written is refused and leaves no job, no vuln.scan_started row and nothing sent to
// a scanner (D-08). A scan takes no environment lock and has no run record.
func TestStartNotRecordedLeavesNothing(t *testing.T) {
	f := newODFix(t, "env-a")
	k := storeKey(1)
	f.addClassic("env-a", "agent-a", k)
	hub := jobs.New(jobs.Options{Store: noRecord{}})
	t.Cleanup(hub.Close)
	f.od.Jobs = hub
	q := &jobs.Request{TokenID: "tok-1"}

	job, err := f.askedScan(q, k.Digest)
	if !errors.Is(err, jobs.ErrNotRecorded) || job.ID != "" {
		t.Fatalf("Start = %+v, %v; want jobs.ErrNotRecorded and no job", job, err)
	}
	if !q.NotRecorded() {
		t.Error("the request does not say its start was not recorded")
	}
	if left := hub.List(func(jobs.Job) bool { return true }); len(left) != 0 {
		t.Errorf("the hub holds %+v, want no job", left)
	}
	if rows := f.log.list(); len(rows) != 0 {
		t.Errorf("audit rows = %+v, want none for a scan that was refused", rows)
	}
	if n := len(f.hub.requests()); n != 0 {
		t.Errorf("%d scans were sent, want none", n)
	}
}
