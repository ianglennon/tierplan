// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/auth"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/rbac"
)

// defaultJobWaitRecheck is how often an open wait re-checks its credential and its visibility. A revoked token ends a wait
// within one tick (D-15).
const defaultJobWaitRecheck = 5 * time.Second

// The reasons a wait ends before its job does. They are the causes of the wait's context, so one place decides the answer.
var (
	errWaitTimeout    = errors.New("api: the wait ran out of time")
	errWaitStopping   = errors.New("api: the server is stopping")
	errWaitCredential = errors.New("api: the credential of the wait is no longer valid")
	errWaitHidden     = errors.New("api: the job is no longer visible to the caller")
)

// JobWaits is what the waits of GET /api/jobs/{jobId}?wait=true share: a limiter of their own, so a wait never takes the slot of
// a job stream or the other way round (D-28, which supersedes D-15's shared limiter), and the stop signal that releases every
// wait when the server stops (D-16). It never touches the job hub: closing the hub would cancel running jobs, and a wait must
// only end itself.
type JobWaits struct {
	limiter  *streamLimiter
	stopping chan struct{}
	stop     sync.Once
	held     atomic.Int64
}

// NewJobWaits makes the waits' state. Each principal may hold max waits at once; 0 or less means 8.
func NewJobWaits(max int) *JobWaits {
	if max <= 0 {
		max = defaultMaxStreams
	}
	return &JobWaits{limiter: &streamLimiter{max: max, open: map[string]int{}}, stopping: make(chan struct{})}
}

// Stop releases every open wait at once, each with the job as it stands, and makes a wait started afterwards answer at once.
// It is safe to call more than once and from any goroutine; the server calls it from a shutdown hook.
func (w *JobWaits) Stop() { w.stop.Do(func() { close(w.stopping) }) }

// Held is how many waits are open now.
func (w *JobWaits) Held() int { return int(w.held.Load()) }

func (w *JobWaits) isStopping() bool {
	select {
	case <-w.stopping:
		return true
	default:
		return false
	}
}

// waitForJob is the handler of ?wait=true for a job the caller has been found to see. It answers 200 once the job has ended
// and 202 with the job as it stands when the time is up or the server is stopping (D-13, D-16). A client that leaves ends its
// wait and nothing else (D-14). A revoked credential or a lost visibility ends it with an error and never hands over the job.
func waitForJob(ctx context.Context, r *httpx.Router, d JobsDeps, p *rbac.Principal, job jobs.Job, timeout time.Duration) (*JobOutput, error) {
	w := d.Waits
	owner := job.Owner == stackJobOwner(p)
	if job.Finished() {
		return jobAnswer(job, owner, http.StatusOK), nil
	}
	if w.isStopping() {
		return waitAsItStands(ctx, r, d, p, job.ID)
	}
	release, ok := w.limiter.acquire(string(p.Type) + ":" + p.ID)
	if !ok {
		return nil, httpx.TooManyJobs(problemTooManyStreams, "You already have the most waits and streams open. Close one and try again.")
	}
	defer release()
	w.held.Add(1)
	defer w.held.Add(-1)

	wctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	tctx, tcancel := context.WithTimeoutCause(wctx, timeout, errWaitTimeout)
	defer tcancel()

	// One goroutine ends the wait for a reason other than the job: the server stopping and each failed recheck. The deferred
	// join below makes sure it is gone before the handler returns.
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(d.RecheckEvery)
		defer tick.Stop()
		for {
			select {
			case <-w.stopping:
				cancel(errWaitStopping)
				return
			case <-tctx.Done():
				return
			case <-tick.C:
				if cause := recheckWait(ctx, d, p, job.ID); cause != nil {
					cancel(cause)
					return
				}
			}
		}
	}()
	defer func() {
		tcancel()
		<-done
	}()

	final, err := d.Hub.Wait(tctx, job.ID)
	switch {
	case err == nil:
		// The job ended. The caller may have lost sight of it since the last tick (Pitfall 6).
		if visible, own := jobVisible(ctx, d, p, final); visible {
			return jobAnswer(final, own, http.StatusOK), nil
		}
		return nil, jobNotFound()
	case errors.Is(err, jobs.ErrNotFound):
		return nil, jobNotFound()
	case errors.Is(err, jobs.ErrHubClosed):
		return nil, httpx.Problem(http.StatusServiceUnavailable, problemJobsUnavail, "Job status is not available right now.")
	case ctx.Err() != nil:
		// The client left: nothing is written, and the job runs on.
		return nil, ctx.Err()
	}
	switch context.Cause(tctx) {
	case errWaitTimeout, errWaitStopping:
		return waitAsItStands(ctx, r, d, p, job.ID)
	case errWaitCredential:
		return nil, credentialEnded(d, p)
	case errWaitHidden:
		return nil, jobNotFound()
	}
	return nil, httpx.Problem(http.StatusServiceUnavailable, problemJobsUnavail, "Job status is not available right now.")
}

// recheckWait is one tick: it returns why the wait must end, or nil. The credential is checked as a stream's heartbeat checks
// it, then the caller's sight of the job.
func recheckWait(ctx context.Context, d JobsDeps, p *rbac.Principal, id string) error {
	if !httpx.StillAuthorized(ctx) {
		return errWaitCredential
	}
	cur, ok := d.Hub.Get(id)
	if !ok {
		return errWaitHidden
	}
	if visible, _ := jobVisible(ctx, d, p, cur); !visible {
		return errWaitHidden
	}
	return nil
}

// waitAsItStands answers a wait that timed out or was released by the server stopping: the job as it is now, with 202 while it
// runs and 200 when it ended in between, and the link a script polls (D-13, D-16). The caller's sight of the job is checked
// once more, so a role lost meanwhile gives the same 404 as ever.
func waitAsItStands(ctx context.Context, r *httpx.Router, d JobsDeps, p *rbac.Principal, id string) (*JobOutput, error) {
	cur, ok := d.Hub.Get(id)
	if !ok {
		return nil, jobNotFound()
	}
	visible, owner := jobVisible(ctx, d, p, cur)
	if !visible {
		return nil, jobNotFound()
	}
	if cur.Finished() {
		return jobAnswer(cur, owner, http.StatusOK), nil
	}
	out := jobAnswer(cur, owner, http.StatusAccepted)
	out.Location = r.JobStatusURL(cur.ID)
	out.RetryAfter = httpx.JobRetryAfter
	return out, nil
}

// credentialEnded is the answer for a wait whose credential stopped being valid: 403 api_tokens_disabled for a token while the
// switch is off, 401 invalid_token with the bearer's challenge for any other token, and 401 for a session.
func credentialEnded(d JobsDeps, p *rbac.Principal) error {
	if p.Token == nil {
		return httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
	}
	if d.TokensEnabled != nil && !d.TokensEnabled() {
		return httpx.Problem(http.StatusForbidden, auth.ReasonTokensDisabled, auth.TokensDisabledDetail)
	}
	return huma.ErrorWithHeaders(httpx.Problem(http.StatusUnauthorized, auth.InvalidTokenType, auth.InvalidTokenDetail),
		http.Header{"WWW-Authenticate": {`Bearer error="invalid_token"`}})
}
