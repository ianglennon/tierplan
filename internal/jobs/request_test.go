// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package jobs_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// asToken is the context of a request the token sent, and what the hub knows of it. An empty ID is a session's request.
func asToken(id string) (context.Context, *jobs.Request) {
	req := &jobs.Request{TokenID: id}
	return jobs.WithRequest(context.Background(), req), req
}

// parkedRuns is a hub and runs that stay running until the test ends them.
type parkedRuns struct {
	t *testing.T
	h *jobs.Hub
}

func newParkedRuns(t *testing.T, o jobs.Options) parkedRuns {
	t.Helper()
	h := jobs.New(o)
	t.Cleanup(h.Close)
	return parkedRuns{t: t, h: h}
}

// start starts one parked job for the request of ctx, and returns it with what ends it.
func (p parkedRuns) start(ctx context.Context) (jobs.Job, func(), error) {
	release := make(chan struct{})
	job, err := p.h.StartFor(ctx, twoItems("user:a"), hold(release))
	return job, sync.OnceFunc(func() { close(release) }), err
}

// parkedJob is a running job of parkedRuns and what ends it.
type parkedJob struct {
	id  string
	end func()
}

// mustStart starts n parked jobs, each for a request of its own of that token, as n HTTP requests would.
func (p parkedRuns) mustStart(tokenID string, n int) []parkedJob {
	p.t.Helper()
	var started []parkedJob
	for i := range n {
		ctx, _ := asToken(tokenID)
		job, end, err := p.start(ctx)
		if err != nil {
			p.t.Fatalf("start %d of token %q: %v", i+1, tokenID, err)
		}
		started = append(started, parkedJob{id: job.ID, end: end})
	}
	return started
}

// wantRefused starts one more job for the token and checks which cap refused it.
func (p parkedRuns) wantRefused(tokenID string, byToken bool) {
	p.t.Helper()
	ctx, req := asToken(tokenID)
	_, _, err := p.start(ctx)
	if !errors.Is(err, jobs.ErrTooMany) {
		p.t.Fatalf("a start of token %q = %v, want ErrTooMany", tokenID, err)
	}
	if got := errors.Is(err, jobs.ErrTooManyForToken); got != byToken {
		p.t.Errorf("a start of token %q = %v: the token's cap %v, want %v", tokenID, err, got, byToken)
	}
	if req.TokenCapped() != byToken {
		p.t.Errorf("a start of token %q: the request says token capped %v, want %v", tokenID, req.TokenCapped(), byToken)
	}
	if ids := req.JobIDs(); len(ids) != 0 {
		p.t.Errorf("a refused start of token %q names the jobs %v", tokenID, ids)
	}
}

// A token holds three of its owner's five slots at most, and its owner keeps the other two (D-22).
func TestStartForCapsATokenAtThree(t *testing.T) {
	t.Parallel()
	p := newParkedRuns(t, jobs.Options{})
	p.mustStart("tok-1", 2)
	p.mustStart("tok-1", 1) // the third, with two running
	p.wantRefused("tok-1", true)

	// The owner's session starts the fourth and the fifth, and is refused the sixth by the owner's cap.
	p.mustStart("", 2)
	p.wantRefused("", false)
	if n := len(p.h.List(nil)); n != jobs.DefaultMaxRunningPerUser {
		t.Errorf("the hub holds %d jobs, want %d", n, jobs.DefaultMaxRunningPerUser)
	}
}

// Every job of the owner counts toward the owner's five, a token's included, and a caller at both caps is told about its
// token's (D-22, D-24, D-25).
func TestStartForCountsATokensJobsTowardItsOwner(t *testing.T) {
	t.Parallel()
	p := newParkedRuns(t, jobs.Options{})
	p.mustStart("tok-a", 3)
	p.mustStart("tok-b", 2)
	p.wantRefused("tok-a", true)  // at its own cap, and the owner at five
	p.wantRefused("tok-b", false) // two of its own, and the owner at five
	p.wantRefused("", false)
}

func TestStartForFreesTheTokensSlotAsAJobEnds(t *testing.T) {
	t.Parallel()
	p := newParkedRuns(t, jobs.Options{})
	started := p.mustStart("tok-1", 3)
	p.wantRefused("tok-1", true)

	// One job ends by itself and one is cancelled: both slots are free as soon as the jobs have ended.
	started[0].end()
	if err := p.h.Cancel(started[1].id); err != nil {
		t.Fatal(err)
	}
	for _, j := range started[:2] {
		if _, err := p.h.Wait(testsupport.Context(t), j.id); err != nil {
			t.Fatal(err)
		}
	}
	p.mustStart("tok-1", 2)
	p.wantRefused("tok-1", true)
}

// Only a request with a token meets the token's cap: a start of the system and a session's start are held by the owner's
// alone, and their jobs name no token.
func TestStartForWithoutATokenMeetsOnlyTheOwnersCap(t *testing.T) {
	t.Parallel()
	p := newParkedRuns(t, jobs.Options{MaxRunningPerToken: 1})
	p.mustStart("tok-1", 1)
	p.wantRefused("tok-1", true) // the option is the cap

	session, req := asToken("")
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	for name, start := range map[string]func() (jobs.Job, error){
		"Start":                      func() (jobs.Job, error) { return p.h.Start(twoItems("user:a"), hold(release)) },
		"StartFor without a Request": func() (jobs.Job, error) { return p.h.StartFor(context.Background(), twoItems("user:a"), hold(release)) },
		"StartFor for a session":     func() (jobs.Job, error) { return p.h.StartFor(session, twoItems("user:a"), hold(release)) },
		"StartFor again, a session":  func() (jobs.Job, error) { return p.h.StartFor(session, twoItems("user:a"), hold(release)) },
	} {
		job, err := start()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if job.TokenID != "" {
			t.Errorf("%s: the job names the token %q, want none", name, job.TokenID)
		}
	}
	if req.TokenCapped() || len(req.JobIDs()) != 2 {
		t.Errorf("the session's request: token capped %v, jobs %v; want not capped and its two jobs", req.TokenCapped(), req.JobIDs())
	}
	if _, err := p.h.Start(twoItems("user:a"), hold(release)); !errors.Is(err, jobs.ErrTooMany) || errors.Is(err, jobs.ErrTooManyForToken) {
		t.Errorf("the owner's sixth = %v, want the owner's ErrTooMany", err)
	}
}

// Starts that arrive together are counted under the hub's lock: exactly three of one token get in.
func TestStartForCapHoldsUnderStartsAtOnce(t *testing.T) {
	t.Parallel()
	p := newParkedRuns(t, jobs.Options{MaxRunningPerUser: 100})
	_, req := asToken("tok-1")
	ctx := jobs.WithRequest(context.Background(), req) // one request, as a fleet run starts several jobs
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	const tries = 20
	errs := make(chan error, tries)
	for range tries {
		go func() {
			_, err := p.h.StartFor(ctx, twoItems("user:a"), hold(release))
			errs <- err
		}()
	}
	var ok int
	for range tries {
		if err := testsupport.Await(t, "a start", errs); err == nil {
			ok++
		} else if !errors.Is(err, jobs.ErrTooManyForToken) {
			t.Errorf("a start = %v, want the token's cap", err)
		}
	}
	if ok != jobs.DefaultMaxRunningPerToken || len(req.JobIDs()) != ok || !req.TokenCapped() {
		t.Errorf("%d started, the request names %v and says capped %v; want %d, their IDs and true",
			ok, req.JobIDs(), req.TokenCapped(), jobs.DefaultMaxRunningPerToken)
	}
}

// The job keeps the token's ID and nothing else of the request: its JSON has no token, its run gets a context that carries
// no Request, and a client that leaves does not cancel it.
func TestStartForGivesTheRunNothingOfTheRequest(t *testing.T) {
	t.Parallel()
	h := jobs.New(jobs.Options{})
	t.Cleanup(h.Close)
	req := &jobs.Request{TokenID: "SENTINEL-token"}
	caller, leave := context.WithCancel(jobs.WithRequest(context.Background(), req))
	defer leave()
	if got := jobs.RequestFrom(caller); got != req {
		t.Fatalf("RequestFrom = %p, want the request that was set", got)
	}

	release := make(chan struct{})
	ran := make(chan context.Context, 1)
	job, err := h.StartFor(caller, twoItems("user:a"), func(ctx context.Context, r *jobs.Reporter) {
		ran <- ctx
		if gate(ctx, release) {
			r.Finish("n1", jobs.ItemDone, "", "", nil)
			r.Finish("n2", jobs.ItemDone, "", "", nil)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	runCtx := testsupport.Await(t, "the run", ran)
	if got := jobs.RequestFrom(runCtx); got != nil {
		t.Errorf("the run's context carries the request of %q", got.TokenID)
	}
	leave()
	if err := runCtx.Err(); err != nil {
		t.Errorf("the run's context ended with the caller's: %v", err)
	}

	got, ok := h.Get(job.ID)
	if !ok || got.TokenID != "SENTINEL-token" || job.TokenID != "SENTINEL-token" {
		t.Errorf("token ID = %q from Start and %q from Get, want the request's", job.TokenID, got.TokenID)
	}
	if ids := req.JobIDs(); !slices.Equal(ids, []string{job.ID}) {
		t.Errorf("the request names %v, want %v", ids, job.ID)
	} else {
		ids[0] = "changed"
		if req.JobIDs()[0] != job.ID {
			t.Error("JobIDs hands out its own slice")
		}
	}
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if s := string(b); strings.Contains(s, "SENTINEL") || strings.Contains(strings.ToLower(s), "tokenid") {
		t.Errorf("the JSON of a job holds its token: %s", s)
	}
	close(release)
	ended, err := h.Wait(testsupport.Context(t), job.ID)
	if err != nil || ended.State != jobs.JobDone {
		t.Errorf("the job ended %q (%v), want done", ended.State, err)
	}
}
