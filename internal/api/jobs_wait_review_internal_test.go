// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/store/storetest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// waitReviewDeps is a hub, the waits and a quiet log: what waitForJob needs when it is driven directly.
func waitReviewDeps(t *testing.T) JobsDeps {
	t.Helper()
	hub := jobs.New(jobs.Options{})
	t.Cleanup(hub.Close)
	return JobsDeps{Hub: hub, Waits: NewJobWaits(0), RecheckEvery: time.Millisecond, Log: slog.New(slog.DiscardHandler)}
}

// startHeldJob starts a running pull in env-a for owner and returns it with the func that lets it end.
func startHeldJob(t *testing.T, hub *jobs.Hub, owner string) (jobs.Job, func()) {
	t.Helper()
	release := make(chan struct{})
	job, err := hub.Start(jobs.Spec{Kind: pullJobKind, EnvID: "env-a", Owner: owner, Items: []jobs.ItemSpec{{ID: "i1", Label: "one"}}},
		func(ctx context.Context, rep *jobs.Reporter) {
			select {
			case <-release:
			case <-ctx.Done():
			}
			rep.Finish("i1", jobs.ItemDone, "", "", nil)
		})
	if err != nil {
		t.Fatalf("start a job: %v", err)
	}
	var done bool
	finish := func() {
		if !done {
			done = true
			close(release)
		}
	}
	t.Cleanup(finish)
	return job, finish
}

func statusOf(t *testing.T, err error) (int, http.Header) {
	t.Helper()
	var se huma.StatusError
	if !errors.As(err, &se) {
		t.Fatalf("the error %v carries no status", err)
	}
	var h http.Header
	var he huma.HeadersError
	if errors.As(err, &he) {
		h = he.GetHeaders()
	}
	return se.GetStatus(), h
}

type waitResult struct {
	out *JobOutput
	err error
}

func runWait(d JobsDeps, p *rbac.Principal, job jobs.Job, timeout time.Duration) <-chan waitResult {
	ch := make(chan waitResult, 1)
	go func() {
		out, err := waitForJob(context.Background(), httpx.New(httpx.Options{}), d, p, job, timeout)
		ch <- waitResult{out, err}
	}()
	return ch
}

// A lookup that fails is an error and never a denial: jobVisible reports it, for a session and for a token, so the route can
// answer 503 rather than the 404 that tells a script its job is gone (review WR-01).
func TestJobVisibilityReportsLookupErrors(t *testing.T) {
	t.Parallel()
	st := storetest.New(t)
	d := JobsDeps{Checker: rbac.NewChecker(st)}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	job := jobs.Job{ID: "j", Kind: pullJobKind, EnvID: "env-a", Owner: "user:owner"}
	callers := map[string]*rbac.Principal{
		"session": {Type: rbac.PrincipalUser, ID: "other"},
		"token":   {Type: rbac.PrincipalUser, ID: "other", Token: readToken("t1", rbac.TokenEnvsAll)},
	}
	for name, p := range callers {
		vis, _, err := jobVisible(context.Background(), d, p, job)
		if err == nil || vis {
			t.Errorf("%s: visible=%v err=%v, want not visible with the lookup error", name, vis, err)
		}
	}
	if code, h := statusOf(t, jobsUnavailable(waitReviewDeps(t), errors.New("database is locked"))); code != http.StatusServiceUnavailable || h.Get("Retry-After") != httpx.JobRetryAfter {
		t.Errorf("jobsUnavailable answers %d with Retry-After %q, want 503 with %q", code, h.Get("Retry-After"), httpx.JobRetryAfter)
	}
}

// A recheck whose lookup fails ends the wait with 503 jobs_unavailable, not the 404 of a job that is gone (review WR-01).
func TestJobWaitLookupErrorAnswers503(t *testing.T) {
	t.Parallel()
	d := waitReviewDeps(t)
	st := storetest.New(t)
	d.Checker = rbac.NewChecker(st)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	job, _ := startHeldJob(t, d.Hub, "user:owner")
	res := testsupport.Await(t, "the wait's answer", runWait(d, &rbac.Principal{Type: rbac.PrincipalUser, ID: "other"}, job, time.Hour))
	if res.err == nil {
		t.Fatalf("the wait answered %+v, want 503", res.out)
	}
	if code, h := statusOf(t, res.err); code != http.StatusServiceUnavailable || h.Get("Retry-After") != httpx.JobRetryAfter {
		t.Errorf("the wait answered %d with Retry-After %q, want 503 jobs_unavailable with Retry-After", code, h.Get("Retry-After"))
	}
}

// blockingRecheck is a recheck that never decides: it says it started, then holds until its context ends, and then reports a
// credential failure that must be ignored, because a recheck cut short by the wait ending is not a verdict.
func blockingRecheck(started chan<- struct{}) func(context.Context, JobsDeps, *rbac.Principal, string) error {
	return func(ctx context.Context, _ JobsDeps, _ *rbac.Principal, _ string) error {
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return errWaitCredential
	}
}

// A recheck in flight holds neither the answer nor the slot: it runs on the wait's own context, so the wait still ends at
// once when the server stops or when the job ends (review WR-02). Before the fix the recheck ran on the
// request's context, which never ends here, and each case hung.
func TestJobWaitIsNotHeldByASlowRecheck(t *testing.T) {
	t.Parallel()
	owner := &rbac.Principal{Type: rbac.PrincipalUser, ID: "owner"}
	cases := map[string]struct {
		timeout time.Duration
		end     func(d JobsDeps, finish func())
		want    int
	}{
		"server stops": {timeout: time.Hour, end: func(d JobsDeps, _ func()) { d.Waits.Stop() }, want: http.StatusAccepted},
		"job ends":     {timeout: time.Hour, end: func(_ JobsDeps, finish func()) { finish() }, want: http.StatusOK},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := waitReviewDeps(t)
			started := make(chan struct{}, 1)
			d.recheck = blockingRecheck(started)
			job, finish := startHeldJob(t, d.Hub, stackJobOwner(owner))
			ch := runWait(d, owner, job, tc.timeout)
			testsupport.Await(t, "the recheck to start", started)
			tc.end(d, finish)
			res := testsupport.Await(t, "the wait's answer", ch)
			if res.err != nil {
				t.Fatalf("the wait failed with %v, want %d with the job", res.err, tc.want)
			}
			if res.out.Status != tc.want {
				t.Errorf("the wait answered %d, want %d", res.out.Status, tc.want)
			}
			if held := d.Waits.Held(); held != 0 {
				t.Errorf("%d waits still held after the answer, want 0", held)
			}
		})
	}
}
