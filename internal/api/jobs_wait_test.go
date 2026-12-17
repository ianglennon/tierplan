// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// GET /api/jobs/{jobId}?wait=true (Phase 43, JOB-03): the wait blocks until the job ends, answers 202 with the job as it stands
// when the time is up or the server stops, and ends no job. The jobs here are started straight on the fixture's hub, held open
// until the test lets them end, so no test depends on how fast a deploy settles.

// startRunningJob starts a served job that runs until finish is called, or until the hub is closed, and returns its ID. finish
// is also called when the test ends, so the job never outlives it.
func startRunningJob(t *testing.T, f *envFix, e envBody, owner string, meta map[string]string) (id string, finish func()) {
	t.Helper()
	release := make(chan struct{})
	var once sync.Once
	finish = func() { once.Do(func() { close(release) }) }
	t.Cleanup(finish)
	job, err := f.jobHub.Start(jobs.Spec{Kind: "pull", EnvID: e.ID, Owner: owner, Meta: meta, Items: []jobs.ItemSpec{{ID: "i1", Label: "one"}}},
		func(ctx context.Context, rep *jobs.Reporter) {
			select {
			case <-release:
			case <-ctx.Done():
			}
			rep.Finish("i1", jobs.ItemDone, "", "", nil)
		})
	if err != nil {
		t.Fatalf("start a running job: %v", err)
	}
	return job.ID, finish
}

// sendWait sends the request on its own goroutine and returns the channel its answer arrives on.
func sendWait(t *testing.T, f *envFix, r authReq) <-chan *httptest.ResponseRecorder {
	ch := make(chan *httptest.ResponseRecorder, 1)
	go func() { ch <- f.do(t, f.h, r) }()
	return ch
}

// waitHeld blocks until n waits are open.
func waitHeld(t *testing.T, f *envFix, n int) {
	t.Helper()
	testsupport.WaitFor(t, "the waits to be open", func() bool { return f.jobWaits.Held() == n })
}

// jobReq is an admin session's request for the job's wait, with the query appended.
func (f *envFix) jobReq(id, query string) authReq {
	return authReq{method: http.MethodGet, path: "/api/jobs/" + id + query, cookie: f.cookie, csrf: f.csrf}
}

func answerJob(t *testing.T, rec *httptest.ResponseRecorder) jobAnswerBody {
	t.Helper()
	var b jobAnswerBody
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
		t.Fatalf("decode %s: %v", rec.Body, err)
	}
	return b
}

// A script waits for the job it started in one request and is answered once it ends (tracer).
func TestJobWaitAnswersTheFinishedJob(t *testing.T) {
	t.Parallel()
	f, e := stackEnv(t, nil)
	stackID, version := deployableStack(t, f, e)
	f.addEnvUser(t, "operator-1", e.ID, "operator")
	_, write := mintModeToken(t, f.authFixture, "operator-1", "write")
	_, read := mintModeToken(t, f.authFixture, "operator-1", "read")

	rec := f.bearerDo(t, write, http.MethodPost, deployPath(e, stackID), `{"draftVersion":`+itoaT(version)+`}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("deploy: %d %s, want 202", rec.Code, rec.Body)
	}
	var started struct {
		JobID string `json:"jobId"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &started); err != nil || started.JobID == "" {
		t.Fatalf("deploy answer = %s (%v)", rec.Body, err)
	}

	rec = f.bearerDo(t, read, http.MethodGet, "/api/jobs/"+started.JobID+"?wait=true&timeout=50", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("wait: %d %s, want 200", rec.Code, rec.Body)
	}
	if got := answerJob(t, rec); got.State != "done" || got.FinishedAt == "" {
		t.Fatalf("wait answered %+v, want state done with a finishedAt", got)
	}
	if loc := rec.Header().Get("Location"); loc != "" {
		t.Errorf("a finished job's 200 carries Location %q, want none", loc)
	}
}

// The wait really blocks: nothing is answered while the job runs, and the end of the job answers it with 200.
func TestJobWaitBlocksUntilTheJobEnds(t *testing.T) {
	t.Parallel()
	f, e := stackEnv(t, nil)
	id, finish := startRunningJob(t, f, e, "user:id-admin", nil)

	ch := sendWait(t, f, f.jobReq(id, "?wait=true&timeout=50"))
	waitHeld(t, f, 1)
	select {
	case rec := <-ch:
		t.Fatalf("the wait answered %d while the job ran: %s", rec.Code, rec.Body)
	default:
	}
	finish()
	rec := testsupport.Await(t, "the wait's answer", ch)
	if rec.Code != http.StatusOK {
		t.Fatalf("wait: %d %s, want 200", rec.Code, rec.Body)
	}
	if got := answerJob(t, rec); got.State != "done" {
		t.Fatalf("wait answered state %q, want done", got.State)
	}
	if n := f.jobWaits.Held(); n != 0 {
		t.Errorf("Held() = %d after the answer, want 0", n)
	}
}

// A timeout is not an error: 202 with the job as it stands, the link and Retry-After; the job runs on (D-13).
func TestJobWaitTimesOutWith202(t *testing.T) {
	t.Parallel()
	f, e := stackEnv(t, nil)
	id, _ := startRunningJob(t, f, e, "user:id-admin", nil)

	rec := f.call(t, f.jobReq(id, "?wait=true&timeout=1"))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("a wait that timed out: %d %s, want 202", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Location"); got != "/api/jobs/"+id {
		t.Errorf("Location = %q, want /api/jobs/%s", got, id)
	}
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Errorf("Retry-After = %q, want 2", got)
	}
	if cc := rec.Header().Values("Cache-Control"); len(cc) != 1 || cc[0] != "no-store" {
		t.Errorf("Cache-Control = %v, want one no-store", cc)
	}
	if got := answerJob(t, rec); got.State != "running" || got.ID != id {
		t.Errorf("the 202 body = %+v, want the running job %s", got, id)
	}
	if j, ok := f.jobHub.Get(id); !ok || j.State != jobs.JobRunning {
		t.Errorf("after the timeout the job is %+v (found %v), want running", j, ok)
	}
}

// wait and timeout are checked, and timeout does nothing without wait (D-12).
func TestJobWaitParameters(t *testing.T) {
	t.Parallel()
	f, e := stackEnv(t, nil)
	id, _ := startRunningJob(t, f, e, "user:id-admin", nil)

	for _, q := range []string{"?wait=true&timeout=0", "?wait=true&timeout=51", "?timeout=0", "?wait=maybe"} {
		rec := f.call(t, f.jobReq(id, q))
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d %s, want 422", q, rec.Code, rec.Body)
		}
		if cc := rec.Header().Values("Cache-Control"); len(cc) != 1 || cc[0] != "no-store" {
			t.Errorf("%s: Cache-Control = %v, want one no-store", q, cc)
		}
	}
	rec := f.call(t, f.jobReq(id, "?timeout=5"))
	if rec.Code != http.StatusOK {
		t.Fatalf("timeout without wait on a running job: %d %s, want 200 at once", rec.Code, rec.Body)
	}
	if got := answerJob(t, rec); got.State != "running" {
		t.Errorf("state = %q, want running", got.State)
	}
	if n := f.jobWaits.Held(); n != 0 {
		t.Errorf("Held() = %d, want 0: timeout without wait is no wait", n)
	}
}

// A client that leaves ends its wait and nothing else (D-14, T-43-25).
func TestJobWaitClientLeavingDoesNotStopTheJob(t *testing.T) {
	t.Parallel()
	f, e := stackEnv(t, nil)
	id, _ := startRunningJob(t, f, e, "user:id-admin", nil)

	ctx, leave := context.WithCancel(testsupport.Context(t))
	defer leave()
	r := f.jobReq(id, "?wait=true&timeout=50")
	r.ctx = ctx
	ch := sendWait(t, f, r)
	waitHeld(t, f, 1)
	leave()
	testsupport.Await(t, "the wait to return after the client left", ch)

	if n := f.jobWaits.Held(); n != 0 {
		t.Errorf("Held() = %d after the client left, want 0", n)
	}
	if j, ok := f.jobHub.Get(id); !ok || j.State != jobs.JobRunning {
		t.Errorf("after the client left the job is %+v (found %v), want running", j, ok)
	}
}

// A wait holds one of the caller's wait slots, over them the answer is 429 too_many_streams with Retry-After, and another
// user's slots are their own (D-15, D-28, T-43-21).
func TestJobWaitHoldsAStreamSlot(t *testing.T) {
	t.Parallel()
	f, e := stackEnvTuned(t, func(f *envFix) { f.jobWaits = api.NewJobWaits(1) })
	f.addUser(t, "second", true)
	otherCookie, otherCSRF := f.signIn(t, "second", false)
	id, _ := startRunningJob(t, f, e, "user:id-admin", nil)

	first := sendWait(t, f, f.jobReq(id, "?wait=true&timeout=50"))
	waitHeld(t, f, 1)

	rec := f.call(t, f.jobReq(id, "?wait=true&timeout=50"))
	if rec.Code != http.StatusTooManyRequests || problemType(t, rec) != "too_many_streams" {
		t.Fatalf("a second wait by the same user: %d %s, want 429 too_many_streams", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Errorf("Retry-After = %q, want 2", got)
	}
	if cc := rec.Header().Values("Cache-Control"); len(cc) != 1 || cc[0] != "no-store" {
		t.Errorf("Cache-Control = %v, want one no-store", cc)
	}

	other := f.jobReq(id, "?wait=true&timeout=50")
	other.cookie, other.csrf = otherCookie, otherCSRF
	second := sendWait(t, f, other)
	waitHeld(t, f, 2)

	f.jobWaits.Stop()
	for _, ch := range []<-chan *httptest.ResponseRecorder{first, second} {
		if rec := testsupport.Await(t, "a wait released by Stop", ch); rec.Code != http.StatusAccepted {
			t.Errorf("a released wait: %d %s, want 202", rec.Code, rec.Body)
		}
	}
	if n := f.jobWaits.Held(); n != 0 {
		t.Errorf("Held() = %d after the release, want 0", n)
	}
}

// Stop answers every open wait at once with the job as it stands, and a wait begun afterwards too, and the job runs on (D-16).
func TestJobWaitEndsWhenStopping(t *testing.T) {
	t.Parallel()
	f, e := stackEnv(t, nil)
	id, _ := startRunningJob(t, f, e, "user:id-admin", nil)

	ch := sendWait(t, f, f.jobReq(id, "?wait=true&timeout=50"))
	waitHeld(t, f, 1)
	f.jobWaits.Stop()
	f.jobWaits.Stop() // more than once is harmless
	rec := testsupport.Await(t, "the wait released by Stop", ch)
	if rec.Code != http.StatusAccepted || answerJob(t, rec).State != "running" || rec.Header().Get("Location") != "/api/jobs/"+id {
		t.Fatalf("the released wait: %d %s (Location %q), want 202 running with the link", rec.Code, rec.Body, rec.Header().Get("Location"))
	}

	rec = testsupport.Await(t, "a wait begun after Stop", sendWait(t, f, f.jobReq(id, "?wait=true&timeout=50")))
	if rec.Code != http.StatusAccepted || answerJob(t, rec).State != "running" {
		t.Fatalf("a wait begun after Stop: %d %s, want 202 running at once", rec.Code, rec.Body)
	}
	if j, ok := f.jobHub.Get(id); !ok || j.State != jobs.JobRunning {
		t.Errorf("after Stop the job is %+v (found %v), want running", j, ok)
	}
}

// The waiting answers are the job's whitelisted body like any other: no Meta, no owner, no output (D-10).
func TestJobWaitNeverCarriesMeta(t *testing.T) {
	t.Parallel()
	f, e := stackEnv(t, nil)
	const sentinel = "SENTINEL-wait-meta-5c1d"
	id, finish := startRunningJob(t, f, e, "user:id-admin", map[string]string{"request": sentinel})
	check := func(what string, rec *httptest.ResponseRecorder, code int) {
		t.Helper()
		if rec.Code != code {
			t.Fatalf("%s: %d %s, want %d", what, rec.Code, rec.Body, code)
		}
		for _, bad := range []string{sentinel, `"meta"`, `"owner"`, "user:id-admin", `"output"`} {
			if strings.Contains(rec.Body.String(), bad) {
				t.Errorf("%s: the body holds %q: %s", what, bad, rec.Body)
			}
		}
	}
	check("the timeout", f.call(t, f.jobReq(id, "?wait=true&timeout=1")), http.StatusAccepted)

	ch := sendWait(t, f, f.jobReq(id, "?wait=true&timeout=50"))
	waitHeld(t, f, 1)
	finish()
	check("the end of the job", testsupport.Await(t, "the wait's answer", ch), http.StatusOK)
}
