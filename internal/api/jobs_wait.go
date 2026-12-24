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
	// errWaitUnavailable is a recheck whose lookup failed (the credential or the job's visibility): the job may well still be there, so the wait answers 503, not the
	// 404 that says it is gone (review WR-01).
	errWaitUnavailable = errors.New("api: the job's visibility could not be checked")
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

// DefaultMaxWaits is how many waits one principal may hold at once when NewJobWaits is given no limit. It is the
// event-stream limit, so a script's waits and a person's open tabs weigh the same. The API reference quotes it.
const DefaultMaxWaits = defaultMaxStreams

// NewJobWaits makes the waits' state. Each principal may hold max waits at once; 0 or less means DefaultMaxWaits (8).
func NewJobWaits(max int) *JobWaits {
	if max <= 0 {
		max = DefaultMaxWaits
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
	release, err := acquireSlot(w, p)
	if err != nil {
		return nil, err
	}
	defer release()

	final, own, err := awaitJob(ctx, d, p, job.ID, timeout)
	switch {
	case err == nil:
		return jobAnswer(final, own, http.StatusOK), nil
	case errors.Is(err, errWaitTimeout), errors.Is(err, errWaitStopping):
		return waitAsItStands(ctx, r, d, p, job.ID)
	case errors.Is(err, errWaitCredential):
		return nil, credentialEnded(d, p)
	case errors.Is(err, errWaitHidden), errors.Is(err, jobs.ErrNotFound):
		return nil, jobNotFound()
	case ctx.Err() != nil:
		// The client left: nothing is written, and the job runs on.
		return nil, ctx.Err()
	}
	return nil, jobsUnavailable(d, nil)
}

// acquireSlot takes one of the principal's wait slots, which the waits of the job route and the waiting starts share (D-13).
// With none free it returns the 429. The function it returns gives the slot back; call it exactly once, with defer.
func acquireSlot(w *JobWaits, p *rbac.Principal) (release func(), err error) {
	free, ok := w.limiter.acquire(string(p.Type) + ":" + p.ID)
	if !ok {
		return nil, httpx.TooManyJobs(problemTooManyStreams, "You already have the most waits and streams open. Close one and try again.")
	}
	w.held.Add(1)
	return func() {
		w.held.Add(-1)
		free()
	}, nil
}

// awaitJob holds until the job has ended and returns it, with whether the caller sees it as its owner, or returns why the
// wait ended first: errWaitTimeout, errWaitStopping, errWaitCredential (the credential is no longer valid), errWaitHidden
// (the caller no longer sees the job), errWaitUnavailable (that could not be checked), jobs.ErrNotFound (the hub does not
// have the job), jobs.ErrHubClosed, or the context's own error when the client left. It takes no slot: the caller holds one.
func awaitJob(ctx context.Context, d JobsDeps, p *rbac.Principal, id string, timeout time.Duration) (job jobs.Job, owner bool, err error) {
	if d.Hub == nil {
		return jobs.Job{}, false, jobs.ErrNotFound
	}
	wctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	tctx, tcancel := context.WithTimeoutCause(wctx, timeout, errWaitTimeout)
	defer tcancel()

	// Two goroutines end the wait for a reason other than the job: one watches the server stopping, the other rechecks the
	// credential and the caller's sight of the job on each tick. The stop is watched on its own so an in-flight recheck never
	// delays it. The deferred join below makes sure both are gone before the handler returns.
	recheck := d.recheck
	if recheck == nil {
		recheck = recheckWait
	}
	var watchers sync.WaitGroup
	watchers.Add(2)
	go func() {
		defer watchers.Done()
		select {
		case <-d.Waits.stopping:
			cancel(errWaitStopping)
		case <-tctx.Done():
		}
	}()
	go func() {
		defer watchers.Done()
		tick := time.NewTicker(d.RecheckEvery)
		defer tick.Stop()
		for {
			select {
			case <-tctx.Done():
				return
			case <-tick.C:
				// The recheck runs on the wait's own context, so it ends with the wait and never holds the answer or the slot
				// past the timeout (review WR-02). A recheck cut short because the wait ended is not a verdict: the wait's
				// cause is already set, and nothing is added to it.
				cause := recheck(tctx, d, p, id)
				if tctx.Err() != nil {
					return
				}
				if cause != nil {
					cancel(cause)
					return
				}
			}
		}
	}()
	defer func() {
		tcancel()
		watchers.Wait()
	}()

	final, err := d.Hub.Wait(tctx, id)
	switch {
	case err == nil:
		// The job ended. The caller may have lost sight of it since the last tick (Pitfall 6).
		visible, own, verr := jobVisible(ctx, d, p, final)
		if verr != nil {
			d.Log.Warn("a job's status could not be checked", "error", verr)
			return jobs.Job{}, false, errWaitUnavailable
		}
		if !visible {
			return jobs.Job{}, false, errWaitHidden
		}
		return final, own, nil
	case errors.Is(err, jobs.ErrNotFound), errors.Is(err, jobs.ErrHubClosed):
		return jobs.Job{}, false, err
	case ctx.Err() != nil:
		return jobs.Job{}, false, ctx.Err()
	}
	if cause := context.Cause(tctx); cause != nil {
		return jobs.Job{}, false, cause
	}
	return jobs.Job{}, false, err
}

// recheckWait is one tick: it returns why the wait must end, or nil. The credential is checked as a stream's heartbeat checks
// it, then the caller's sight of the job. A credential that is no longer valid ends the wait as the credential's own refusal; a
// lookup that failed ends it as errWaitUnavailable, a retryable 503, because the server could not tell and the script's
// credential may well be fine (DEBT-06, D-17).
func recheckWait(ctx context.Context, d JobsDeps, p *rbac.Principal, id string) error {
	ok, err := httpx.StillAuthorizedErr(ctx)
	if err != nil {
		// Not logged here: the recheck itself has logged the failed lookup, once, with the error.
		return errWaitUnavailable
	}
	if !ok {
		return errWaitCredential
	}
	cur, ok := d.Hub.Get(id)
	if !ok {
		return errWaitHidden
	}
	visible, _, err := jobVisible(ctx, d, p, cur)
	if err != nil {
		if ctx.Err() == nil {
			d.Log.Warn("a job wait could not re-check the job's visibility", "job", id, "error", err)
		}
		return errWaitUnavailable
	}
	if !visible {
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
	visible, owner, err := jobVisible(ctx, d, p, cur)
	if err != nil {
		return nil, jobsUnavailable(d, err)
	}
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
