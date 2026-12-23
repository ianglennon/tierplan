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
	"time"

	"github.com/ianglennon/tierplan/internal/acme"
	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/httpx"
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
	// testsupport: external, the handler opens each wait on the server's own goroutine and signals nothing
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

// bearerReq is a request with a personal token and nothing else.
func bearerReq(secret, path string) authReq {
	return authReq{method: http.MethodGet, path: path, headers: map[string]string{"Authorization": "Bearer " + secret}}
}

// A wait never outlives its credential or its sight of the job: within one recheck it ends with the answer the credential's own
// refusal gives, and never hands over the job (D-15, D-28, Pitfalls 1 and 6, T-43-22, T-43-23).
func TestJobWaitRecheck(t *testing.T) {
	t.Parallel()
	const tick = 20 * time.Millisecond
	// open starts a wait that the test acts on once it is held. The job belongs to owner and runs until the test ends.
	open := func(t *testing.T, owner string) (*envFix, envBody, string) {
		t.Helper()
		f, e := stackEnvTuned(t, func(f *envFix) { f.jobWaitRecheck = tick })
		f.addEnvUser(t, "operator-1", e.ID, "operator")
		id, _ := startRunningJob(t, f, e, owner, nil)
		return f, e, id
	}
	// ended checks the answer of a wait that a credential or a loss of sight ended: the status, no job and no-store.
	ended := func(t *testing.T, rec *httptest.ResponseRecorder, status int, ptype string) {
		t.Helper()
		if rec.Code != status || (ptype != "" && problemType(t, rec) != ptype) {
			t.Fatalf("the wait answered %d %s, want %d %s", rec.Code, rec.Body, status, ptype)
		}
		if cc := rec.Header().Values("Cache-Control"); len(cc) != 1 || cc[0] != "no-store" {
			t.Errorf("Cache-Control = %v, want one no-store", cc)
		}
		if strings.Contains(rec.Body.String(), `"items"`) {
			t.Errorf("the answer holds the job: %s", rec.Body)
		}
	}

	t.Run("revoked", func(t *testing.T) {
		t.Parallel()
		f, _, id := open(t, "user:id-operator-1")
		tokenID, secret := mintToken(t, f.authFixture, "operator-1", nil)
		ch := sendWait(t, f, bearerReq(secret, "/api/jobs/"+id+"?wait=true&timeout=50"))
		waitHeld(t, f, 1)
		if err := f.access.RevokeToken(context.Background(), tokenActor("operator-1"), "id-operator-1", tokenID); err != nil {
			t.Fatal(err)
		}
		rec := testsupport.Await(t, "the wait of a revoked token", ch)
		ended(t, rec, http.StatusUnauthorized, "invalid_token")
		if got := rec.Header().Get("WWW-Authenticate"); got != `Bearer error="invalid_token"` {
			t.Errorf("WWW-Authenticate = %q, want the bearer challenge", got)
		}
	})

	t.Run("expired", func(t *testing.T) {
		t.Parallel()
		f, _, id := open(t, "user:id-operator-1")
		expires := f.clk.now().Add(time.Hour)
		_, secret := mintToken(t, f.authFixture, "operator-1", &expires)
		ch := sendWait(t, f, bearerReq(secret, "/api/jobs/"+id+"?wait=true&timeout=50"))
		waitHeld(t, f, 1)
		// Age the row rather than the shared fake clock, which the wait's goroutine reads: the token expired an hour ago.
		if _, err := f.st.Write.Exec(`UPDATE api_tokens SET expires_at = expires_at - ?`, int64(2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		rec := testsupport.Await(t, "the wait of an expired token", ch)
		ended(t, rec, http.StatusUnauthorized, "invalid_token")
		if got := rec.Header().Get("WWW-Authenticate"); got != `Bearer error="invalid_token"` {
			t.Errorf("WWW-Authenticate = %q, want the bearer challenge", got)
		}
	})

	// A recheck that could not look the token up is not a revoked token: the script is told to try again, not that its credential
	// ended (DEBT-06, D-17). The job is not handed over either way (T-47-16).
	t.Run("credential lookup failed", func(t *testing.T) {
		t.Parallel()
		f, _, id := open(t, "user:id-operator-1")
		_, secret := mintToken(t, f.authFixture, "operator-1", nil)
		ch := sendWait(t, f, bearerReq(secret, "/api/jobs/"+id+"?wait=true&timeout=50"))
		waitHeld(t, f, 1)
		// The token's recheck query now fails with an error that is not sql.ErrNoRows.
		if _, err := f.st.Write.Exec(`ALTER TABLE api_tokens RENAME TO api_tokens_gone`); err != nil {
			t.Fatal(err)
		}
		rec := testsupport.Await(t, "the wait whose credential could not be checked", ch)
		ended(t, rec, http.StatusServiceUnavailable, "jobs_unavailable")
		if got := rec.Header().Get("Retry-After"); got != httpx.JobRetryAfter {
			t.Errorf("Retry-After = %q, want %q", got, httpx.JobRetryAfter)
		}
	})

	t.Run("tokens off", func(t *testing.T) {
		t.Parallel()
		f, _, id := open(t, "user:id-operator-1")
		_, secret := mintToken(t, f.authFixture, "operator-1", nil)
		ch := sendWait(t, f, bearerReq(secret, "/api/jobs/"+id+"?wait=true&timeout=50"))
		waitHeld(t, f, 1)
		f.inst.ApplyAPITokens(false)
		ended(t, testsupport.Await(t, "the wait with the token switch off", ch), http.StatusForbidden, "api_tokens_disabled")
	})

	t.Run("session signed out", func(t *testing.T) {
		t.Parallel()
		f, _, id := open(t, "user:id-admin")
		cookie, csrf := f.signIn(t, "admin", false)
		ch := sendWait(t, f, authReq{method: http.MethodGet, path: "/api/jobs/" + id + "?wait=true&timeout=50", cookie: cookie, csrf: csrf})
		waitHeld(t, f, 1)
		if rec := f.call(t, authReq{method: http.MethodPost, path: "/api/auth/logout", cookie: cookie, csrf: csrf}); rec.Code >= 300 {
			t.Fatalf("logout: %d %s", rec.Code, rec.Body)
		}
		ended(t, testsupport.Await(t, "the wait of a signed out session", ch), http.StatusUnauthorized, "")
	})

	t.Run("writes off", func(t *testing.T) {
		t.Parallel()
		f, _, id := open(t, "user:id-operator-1")
		_, secret := mintModeToken(t, f.authFixture, "operator-1", "write")
		ch := sendWait(t, f, bearerReq(secret, "/api/jobs/"+id+"?wait=true&timeout=1"))
		waitHeld(t, f, 1)
		f.inst.ApplyAPITokenWrites(false)
		// The route is class Read: the wait is not ended by the switch and runs out its own second, many ticks later.
		rec := testsupport.Await(t, "the wait with the write switch off", ch)
		if rec.Code != http.StatusAccepted || answerJob(t, rec).State != "running" {
			t.Fatalf("the wait with writes off answered %d %s, want 202 running at its own timeout", rec.Code, rec.Body)
		}
	})

	// The run of TierPlan's own certificate is an instance job: a wait open on it ends when its admin loses the flag, though
	// the session stays signed in and the person started the run (D-26).
	t.Run("instance admin flag removed", func(t *testing.T) {
		t.Parallel()
		f, _ := stackEnvTuned(t, func(f *envFix) { f.jobWaitRecheck = tick })
		job, err := f.jobHub.Start(jobs.Spec{Kind: acme.JobKind, Owner: "user:id-admin", Items: []jobs.ItemSpec{{ID: "order", Label: "Order"}}},
			func(ctx context.Context, _ *jobs.Reporter) { <-ctx.Done() })
		if err != nil {
			t.Fatalf("start a certificate run: %v", err)
		}
		ch := sendWait(t, f, f.jobReq(job.ID, "?wait=true&timeout=50"))
		waitHeld(t, f, 1)
		if _, err := f.st.Write.Exec(`UPDATE users SET instance_admin = 0 WHERE id = 'id-admin'`); err != nil {
			t.Fatal(err)
		}
		ended(t, testsupport.Await(t, "the wait of an admin who lost the flag", ch), http.StatusNotFound, "job_not_found")
		if rec := f.call(t, f.jobReq(job.ID, "")); rec.Code != http.StatusNotFound || problemType(t, rec) != "job_not_found" {
			t.Errorf("a read by the starter without the flag: %d %s, want 404 job_not_found", rec.Code, rec.Body)
		}
	})

	t.Run("role removed", func(t *testing.T) {
		t.Parallel()
		f, e, id := open(t, "user:id-admin")
		f.addEnvUser(t, "viewer-1", e.ID, "viewer")
		_, secret := mintModeToken(t, f.authFixture, "viewer-1", "read")
		ch := sendWait(t, f, bearerReq(secret, "/api/jobs/"+id+"?wait=true&timeout=50"))
		waitHeld(t, f, 1)
		if _, err := f.st.Write.Exec(`DELETE FROM role_assignments WHERE principal_id = 'id-viewer-1'`); err != nil {
			t.Fatal(err)
		}
		ended(t, testsupport.Await(t, "the wait of a user who lost the role", ch), http.StatusNotFound, "job_not_found")
	})
}

// An ACME run whose account step was skipped reads done (D-39), the same for the hub's copy, at the end of a wait and for
// a recorded job the hub no longer holds; a recorded interrupted run stays interrupted.
func TestJobWaitReadsAnEndedACMERunAsDone(t *testing.T) {
	t.Parallel()
	ended := func(id, state string, last string) jobs.Job {
		at := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
		return jobs.Job{
			ID: id, Kind: acme.JobKind, Owner: "user:id-admin", State: state, CreatedAt: at, FinishedAt: at,
			Items: []jobs.Item{{ID: "account", State: jobs.ItemSkipped}, {ID: "order", State: last}},
		}
	}
	const storedDone, storedCut = "00000000-0000-7000-8000-0000000000a1", "00000000-0000-7000-8000-0000000000a2"
	f, _ := stackEnvTuned(t, func(f *envFix) {
		f.jobRecord = fakeRecord{jobs: map[string]jobs.Job{
			storedDone: ended(storedDone, jobs.JobPartial, jobs.ItemDone),
			storedCut:  ended(storedCut, jobs.JobInterrupted, jobs.ItemFailed),
		}}
	})
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	t.Cleanup(finish)
	held, err := f.jobHub.Start(jobs.Spec{Kind: acme.JobKind, Owner: "user:id-admin", Items: []jobs.ItemSpec{{ID: "account"}, {ID: "order"}}},
		func(ctx context.Context, rep *jobs.Reporter) {
			select {
			case <-release:
			case <-ctx.Done():
			}
			rep.Finish("account", jobs.ItemSkipped, "", "", nil)
			rep.Finish("order", jobs.ItemDone, "", "", nil)
		})
	if err != nil {
		t.Fatalf("start a certificate run: %v", err)
	}

	read := func(what string, rec *httptest.ResponseRecorder, want string) {
		t.Helper()
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s, want 200", what, rec.Code, rec.Body)
		}
		if got := answerJob(t, rec); got.State != want {
			t.Errorf("%s: state %q, want %q", what, got.State, want)
		}
	}
	read("the running run", f.call(t, f.jobReq(held.ID, "")), jobs.JobRunning)
	ch := sendWait(t, f, f.jobReq(held.ID, "?wait=true&timeout=50"))
	waitHeld(t, f, 1)
	finish()
	read("the end of the wait", testsupport.Await(t, "the wait's answer", ch), jobs.JobDone)
	read("the ended run in the hub", f.call(t, f.jobReq(held.ID, "")), jobs.JobDone)
	if j, ok := f.jobHub.Get(held.ID); !ok || j.State != jobs.JobPartial {
		t.Errorf("the hub's copy is %+v (found %v), want it unchanged, partial", j, ok)
	}
	read("a recorded run", f.call(t, f.jobReq(storedDone, "")), jobs.JobDone)
	read("a recorded interrupted run", f.call(t, f.jobReq(storedCut, "?wait=true")), jobs.JobInterrupted)
}
