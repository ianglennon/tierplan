// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// wait=true on a route that starts a job (plan 49-08, JOB-02: D-11 to D-13, D-41), on the image pull. The fake engine holds
// the pull until the test lets it go, so no test depends on how fast a pull is.

const pullBusybox = `{"ref":"busybox:1.36.1"}`

// waitingPullEnv is a standalone environment whose engine the test configures, with the monitor seeing it online.
func waitingPullEnv(t *testing.T, cfg dockertest.FakeConfig, tune func(*envFix)) (*envFix, envBody) {
	t.Helper()
	cfg.Hostname = "node-1"
	f, e := dashEnv(t, cfg)
	if tune != nil {
		tune(f)
		f.h = f.build(t)
	}
	awaitOnline(t, f.mon, e.ID)
	return f, e
}

// notRecordedDetail is what a start whose job could not be recorded is told, written out here rather than taken from the code.
const notRecordedDetail = "TierPlan could not record this job, so nothing was started. Try again shortly."

// pullReq is the admin session's start of a pull, with the query appended.
func (f *envFix) pullReq(e envBody, query string) authReq {
	return authReq{method: http.MethodPost, path: "/api/env/" + e.ID + "/images/pull" + query, body: pullBusybox, cookie: f.cookie, csrf: f.csrf}
}

// bearerPull is a token's start of a pull, with the query appended.
func bearerPull(secret string, e envBody, query string) authReq {
	return authReq{method: http.MethodPost, path: "/api/env/" + e.ID + "/images/pull" + query, body: pullBusybox,
		headers: map[string]string{"Authorization": "Bearer " + secret}}
}

// startAnswer is a start's answer: the pull's usual body, and job when the start waited for it.
type startAnswer struct {
	StatusURL string          `json:"statusUrl"`
	JobID     string          `json:"jobId"`
	Ref       string          `json:"ref"`
	Nodes     []any           `json:"nodes"`
	Job       json.RawMessage `json:"job"`
}

func answerStart(t *testing.T, rec *httptest.ResponseRecorder) startAnswer {
	t.Helper()
	var a startAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &a); err != nil {
		t.Fatalf("decode %s: %v", rec.Body, err)
	}
	return a
}

// assertAccepted requires the plain 202 of a start: the link headers, no job, and the job's ID.
func assertAccepted(t *testing.T, rec *httptest.ResponseRecorder) (id string) {
	t.Helper()
	if rec.Code != http.StatusAccepted {
		t.Fatalf("start: %d %s, want 202", rec.Code, rec.Body)
	}
	a := answerStart(t, rec)
	if a.JobID == "" || a.Job != nil {
		t.Fatalf("the 202 = %s, want a jobId and no job", rec.Body)
	}
	assertLinked(t, rec, a.JobID)
	return a.JobID
}

// assertEnded requires the 200 of a start whose job ended in time, with statusUrl and no Location or Retry-After (D-12), and
// a job field that is byte for byte what the job route answers then. It returns the job's state.
func assertEnded(t *testing.T, f *envFix, rec *httptest.ResponseRecorder) (state string) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("waiting start: %d %s, want 200", rec.Code, rec.Body)
	}
	a := answerStart(t, rec)
	if a.JobID == "" || a.StatusURL != "/api/jobs/"+a.JobID || a.Ref != pullRef || len(a.Nodes) != 1 {
		t.Fatalf("the 200 = %s, want the usual body with jobId and statusUrl", rec.Body)
	}
	for _, h := range []string{"Location", "Retry-After"} {
		if _, ok := rec.Header()[h]; ok {
			t.Errorf("header %s = %q, want none on a 200", h, rec.Header().Get(h))
		}
	}
	if cc := rec.Header().Values("Cache-Control"); len(cc) != 1 || cc[0] != "no-store" {
		t.Errorf("Cache-Control = %v, want one no-store", cc)
	}
	read := f.call(t, f.jobReq(a.JobID, ""))
	if read.Code != http.StatusOK {
		t.Fatalf("GET the job: %d %s", read.Code, read.Body)
	}
	if want := string(bytes.TrimSpace(read.Body.Bytes())); string(a.Job) != want {
		t.Errorf("job = %s\nwant what the job route answers: %s", a.Job, want)
	}
	return answerJob(t, read).State
}

// auditCount is how many audit rows there are.
func (f *envFix) auditCount(t *testing.T) int {
	t.Helper()
	return f.countRows(t, "audit_log")
}

func (f *envFix) allJobs() []jobs.Job { return f.jobHub.List(func(jobs.Job) bool { return true }) }

// One request starts a pull and answers with how it ended: it stays open while the engine pulls (tracer, D-11, D-12).
func TestStartWaitAnswersTheFinishedJob(t *testing.T) {
	t.Parallel()
	gate, release := holdPulls(t)
	f, e := waitingPullEnv(t, dockertest.FakeConfig{PullHold: gate}, nil)

	ch := sendWait(t, f, f.pullReq(e, "?wait=true&timeout=50"))
	waitHeld(t, f, 1)
	select {
	case rec := <-ch:
		t.Fatalf("the start answered %d while the pull ran: %s", rec.Code, rec.Body)
	default:
	}
	release()
	rec := testsupport.Await(t, "the waiting start's answer", ch)
	if state := assertEnded(t, f, rec); state != jobs.JobDone {
		t.Errorf("job.state = %q, want done", state)
	}
	if n := f.jobWaits.Held(); n != 0 {
		t.Errorf("Held() = %d after the answer, want 0", n)
	}
}

// A job that fails is a 200 too: the script reads job.state (D-12).
func TestStartWaitAnswersAFailedJobWith200(t *testing.T) {
	t.Parallel()
	f, e := waitingPullEnv(t, dockertest.FakeConfig{PullStreamError: "denied: requested access to the resource is denied"}, nil)

	rec := testsupport.Await(t, "the waiting start's answer", sendWait(t, f, f.pullReq(e, "?wait=true")))
	if state := assertEnded(t, f, rec); state != jobs.JobFailed {
		t.Errorf("job.state = %q, want failed", state)
	}
}

// A token's waiting start is counted as the token's and answered the same way.
func TestStartWaitForAToken(t *testing.T) {
	t.Parallel()
	f, e := waitingPullEnv(t, dockertest.FakeConfig{}, nil)
	f.addEnvUser(t, "operator-1", e.ID, "operator")
	tokenID, secret := mintModeToken(t, f.authFixture, "operator-1", "write")

	rec := testsupport.Await(t, "the waiting start's answer", sendWait(t, f, bearerPull(secret, e, "?wait=true")))
	if rec.Code != http.StatusOK {
		t.Fatalf("waiting start of a token: %d %s, want 200", rec.Code, rec.Body)
	}
	a := answerStart(t, rec)
	job, ok := f.jobHub.Get(a.JobID)
	if !ok || job.TokenID != tokenID || job.Owner != "user:id-operator-1" {
		t.Errorf("the job = %+v (found %v), want the token's ID and its owner", job, ok)
	}
	if !strings.Contains(string(a.Job), `"state":"done"`) || strings.Contains(rec.Body.String(), tokenID) {
		t.Errorf("answer = %s, want a done job and no token ID", rec.Body)
	}
}

// Time up is the usual 202 and the job goes on (D-12).
func TestStartWaitTimesOutWith202(t *testing.T) {
	t.Parallel()
	gate, release := holdPulls(t)
	f, e := waitingPullEnv(t, dockertest.FakeConfig{PullHold: gate}, nil)

	id := assertAccepted(t, f.call(t, f.pullReq(e, "?wait=true&timeout=1")))
	if n := f.jobWaits.Held(); n != 0 {
		t.Errorf("Held() = %d, want 0", n)
	}
	release()
	job, err := f.jobHub.Wait(testsupport.Context(t), id)
	if err != nil || job.State != jobs.JobDone {
		t.Errorf("after the timeout the job ended as %q (%v), want done", job.State, err)
	}
}

// Without wait the answer is what it was, whatever timeout says: the same fields in the same order and no job.
func TestStartWaitLeftOutChangesNothing(t *testing.T) {
	t.Parallel()
	gate, _ := holdPulls(t)
	f, e := waitingPullEnv(t, dockertest.FakeConfig{PullHold: gate}, nil)

	for _, query := range []string{"", "?timeout=5", "?wait=false&timeout=50"} {
		rec := f.call(t, f.pullReq(e, query))
		id := assertAccepted(t, rec)
		want := fmt.Sprintf(`{"statusUrl":"/api/jobs/%s","jobId":"%s","ref":"%s","credential":null,"nodes":[{"nodeId":"%s","name":"node-1"}]}`+"\n", id, id, pullRef, e.ID)
		if got := rec.Body.String(); got != want {
			t.Errorf("%q: body = %s\nwant %s", query, got, want)
		}
		if n := f.jobWaits.Held(); n != 0 {
			t.Errorf("%q: Held() = %d, want 0", query, n)
		}
	}
}

// wait and timeout are checked before anything starts.
func TestStartWaitParameters(t *testing.T) {
	t.Parallel()
	f, e := waitingPullEnv(t, dockertest.FakeConfig{}, nil)

	for _, query := range []string{"?wait=true&timeout=0", "?wait=true&timeout=51", "?wait=true&timeout=x", "?timeout=0", "?wait=maybe"} {
		rec := f.call(t, f.pullReq(e, query))
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d %s, want 422", query, rec.Code, rec.Body)
		}
	}
	if left := f.allJobs(); len(left) != 0 {
		t.Errorf("the hub holds %+v, want no job", left)
	}
	if n := f.jobWaits.Held(); n != 0 {
		t.Errorf("Held() = %d, want 0", n)
	}
}

// A stop answers a waiting start at once with the usual 202, and so does a start made while the server is stopping. The job
// runs on (D-12, D-13).
func TestStartWaitEndsWhenStopping(t *testing.T) {
	t.Parallel()
	gate, _ := holdPulls(t)
	f, e := waitingPullEnv(t, dockertest.FakeConfig{PullHold: gate}, nil)

	ch := sendWait(t, f, f.pullReq(e, "?wait=true&timeout=50"))
	waitHeld(t, f, 1)
	f.jobWaits.Stop()
	id := assertAccepted(t, testsupport.Await(t, "the waiting start released by Stop", ch))
	after := assertAccepted(t, testsupport.Await(t, "a waiting start after Stop", sendWait(t, f, f.pullReq(e, "?wait=true&timeout=50"))))
	for _, id := range []string{id, after} {
		if j, ok := f.jobHub.Get(id); !ok || j.State != jobs.JobRunning {
			t.Errorf("after Stop the job %s is %+v (found %v), want running", id, j, ok)
		}
	}
	if n := f.jobWaits.Held(); n != 0 {
		t.Errorf("Held() = %d, want 0", n)
	}
}

// The waiting starts and the waits of the job route share the 8 slots. With all held a waiting start is refused before the
// handler runs: no job, no call to the engine, no audit row (D-13).
func TestStartWaitWithEverySlotHeldStartsNothing(t *testing.T) {
	t.Parallel()
	gate, _ := holdPulls(t)
	f, e := waitingPullEnv(t, dockertest.FakeConfig{PullHold: gate}, nil)
	held, finish := startRunningJob(t, f, e, "user:id-admin", nil)

	var waits []<-chan *httptest.ResponseRecorder
	for range 7 {
		waits = append(waits, sendWait(t, f, f.jobReq(held, "?wait=true&timeout=50")))
	}
	waitHeld(t, f, 7)
	// The eighth slot is a waiting start's, which leaves it again when its client does.
	ctx, leave := context.WithCancel(testsupport.Context(t))
	defer leave()
	eighth := f.pullReq(e, "?wait=true&timeout=50")
	eighth.ctx = ctx
	waits = append(waits, sendWait(t, f, eighth))
	waitHeld(t, f, 8)
	// The slot is taken before the handler runs, so the eighth start may not have made its job yet: the count below is only a
	// baseline once it has.
	// testsupport: external, the handler starts the job on the server's own goroutine and signals nothing
	testsupport.WaitFor(t, "the eighth start's job", func() bool { return len(f.allJobs()) == 2 })

	jobsBefore, audited := len(f.allJobs()), f.auditCount(t)
	rec := f.call(t, f.pullReq(e, "?wait=true&timeout=50"))
	if rec.Code != http.StatusTooManyRequests || problemType(t, rec) != "too_many_streams" {
		t.Fatalf("a waiting start with every slot held: %d %s, want 429 too_many_streams", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Errorf("Retry-After = %q, want 2", got)
	}
	if _, ok := rec.Header()["Location"]; ok {
		t.Errorf("Location = %q, want none", rec.Header().Get("Location"))
	}
	if n := len(f.allJobs()); n != jobsBefore {
		t.Errorf("the hub holds %d jobs, want the %d from before", n, jobsBefore)
	}
	if n := f.auditCount(t); n != audited {
		t.Errorf("audit rows went from %d to %d, want none for a start that was refused", audited, n)
	}
	// A start that does not wait takes no slot.
	assertAccepted(t, f.call(t, f.pullReq(e, "")))

	leave()
	testsupport.Await(t, "the start whose client left", waits[7])
	waitHeld(t, f, 7)
	ninth := sendWait(t, f, f.pullReq(e, "?wait=true&timeout=50"))
	waitHeld(t, f, 8)
	finish()
	f.jobWaits.Stop()
	for _, ch := range append(waits[:7:7], ninth) {
		testsupport.Await(t, "a released wait", ch)
	}
	if n := f.jobWaits.Held(); n != 0 {
		t.Errorf("Held() = %d, want 0", n)
	}
}

// A refused start gives its slot back: a bad reference, and a principal at the job cap.
func TestStartWaitRefusedStartGivesTheSlotBack(t *testing.T) {
	t.Parallel()
	f, e := waitingPullEnv(t, dockertest.FakeConfig{}, nil)

	bad := f.pullReq(e, "?wait=true")
	bad.body = `{"ref":"not a ref"}`
	if rec := f.call(t, bad); rec.Code != http.StatusUnprocessableEntity || problemType(t, rec) != "ref_invalid" {
		t.Fatalf("a bad reference: %d %s, want 422 ref_invalid", rec.Code, rec.Body)
	}
	fillOwnersCap(t, f.jobHub, e.ID, "user:id-admin")
	assertRefusedAtCap(t, f.call(t, f.pullReq(e, "?wait=true")), "too_many_pulls")
	if n := f.jobWaits.Held(); n != 0 {
		t.Errorf("Held() = %d after two refused starts, want 0", n)
	}
}

// What ends a waiting start other than its job (D-13, D-41). The wait rechecks every 20 milliseconds here.

const waitTick = 20 * time.Millisecond

// openStartWait holds a pull started by a token of an operator, waiting for it. The returned channel gives the answer.
func openStartWait(t *testing.T, query string) (f *envFix, e envBody, release func(), tokenID string, ch <-chan *httptest.ResponseRecorder) {
	t.Helper()
	gate, release := holdPulls(t)
	f, e = waitingPullEnv(t, dockertest.FakeConfig{PullHold: gate}, func(f *envFix) { f.jobWaitRecheck = waitTick })
	f.addEnvUser(t, "operator-1", e.ID, "operator")
	tokenID, secret := mintModeToken(t, f.authFixture, "operator-1", "write")
	ch = sendWait(t, f, bearerPull(secret, e, query))
	waitForStartedJob(t, f)
	return f, e, release, tokenID, ch
}

// waitForStartedJob blocks until the one waiting start holds its slot and has made its job. The slot is taken before the
// handler runs, so the slot alone says nothing of the job.
func waitForStartedJob(t *testing.T, f *envFix) {
	t.Helper()
	waitHeld(t, f, 1)
	// testsupport: external, the handler starts the job on the server's own goroutine and signals nothing
	testsupport.WaitFor(t, "the start's job", func() bool { return len(f.allJobs()) == 1 })
}

// assertOneRunningJob requires the one job of the hub to run still, and no wait slot to be held.
func assertOneRunningJob(t *testing.T, f *envFix) jobs.Job {
	t.Helper()
	if n := f.jobWaits.Held(); n != 0 {
		t.Errorf("Held() = %d, want 0", n)
	}
	all := f.allJobs()
	if len(all) != 1 || all[0].State != jobs.JobRunning {
		t.Fatalf("the hub holds %+v, want one running job", all)
	}
	return all[0]
}

// A credential that ends during the wait ends the wait with the job route's own refusal, and never the job.
func TestStartWaitEndsWithTheCredential(t *testing.T) {
	t.Parallel()

	t.Run("token revoked", func(t *testing.T) {
		t.Parallel()
		f, _, _, tokenID, ch := openStartWait(t, "?wait=true&timeout=50")
		if err := f.access.RevokeToken(context.Background(), tokenActor("operator-1"), "id-operator-1", tokenID); err != nil {
			t.Fatal(err)
		}
		rec := testsupport.Await(t, "the start of a revoked token", ch)
		if rec.Code != http.StatusUnauthorized || problemType(t, rec) != "invalid_token" {
			t.Fatalf("answer: %d %s, want 401 invalid_token", rec.Code, rec.Body)
		}
		if got := rec.Header().Get("WWW-Authenticate"); got != `Bearer error="invalid_token"` {
			t.Errorf("WWW-Authenticate = %q, want the bearer challenge", got)
		}
		assertOneRunningJob(t, f)
	})

	t.Run("tokens off", func(t *testing.T) {
		t.Parallel()
		f, _, _, _, ch := openStartWait(t, "?wait=true&timeout=50")
		f.inst.ApplyAPITokens(false)
		rec := testsupport.Await(t, "the start with the token switch off", ch)
		if rec.Code != http.StatusForbidden || problemType(t, rec) != "api_tokens_disabled" {
			t.Fatalf("answer: %d %s, want 403 api_tokens_disabled", rec.Code, rec.Body)
		}
		assertOneRunningJob(t, f)
	})
}

// What let the request start the job is not asked again: a token whose writes are switched off and an owner who is no longer
// an operator still have a credential, and still see the job. The wait runs out its own second, many ticks later.
func TestStartWaitIsNotEndedByWhatOnlyTheStartNeeded(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(t *testing.T, f *envFix){
		"writes off": func(_ *testing.T, f *envFix) { f.inst.ApplyAPITokenWrites(false) },
		"operator made a viewer": func(t *testing.T, f *envFix) {
			t.Helper()
			res, err := f.st.Write.Exec(`UPDATE role_assignments SET role_id = 'viewer' WHERE principal_id = 'id-operator-1'`)
			if err != nil {
				t.Fatal(err)
			}
			if n, err := res.RowsAffected(); err != nil || n != 1 {
				t.Fatalf("changed %d grants (%v), want 1", n, err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, _, _, _, ch := openStartWait(t, "?wait=true&timeout=1")
			change(t, f)
			id := assertAccepted(t, testsupport.Await(t, "the waiting start", ch))
			if job := assertOneRunningJob(t, f); job.ID != id {
				t.Errorf("the answer names %s, want %s", id, job.ID)
			}
		})
	}
}

// A wait that lost sight of the job, or could not check the credential, answers the plain 202: the job has started, and an
// error that reads as "nothing happened" would make a script start it again.
func TestStartWaitThatCannotGoOnKeepsTheJobID(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]string{
		"the environment is lost": `DELETE FROM role_assignments WHERE principal_id = 'id-operator-1'`,
		"the lookup fails":        `ALTER TABLE api_tokens RENAME TO api_tokens_gone`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, _, _, _, ch := openStartWait(t, "?wait=true&timeout=50")
			if _, err := f.st.Write.Exec(change); err != nil {
				t.Fatal(err)
			}
			id := assertAccepted(t, testsupport.Await(t, "the waiting start", ch))
			if job := assertOneRunningJob(t, f); job.ID != id {
				t.Errorf("the answer names %s, want %s", id, job.ID)
			}
		})
	}
}

// A client that leaves ends its wait and nothing else: the slot is free and the job goes on to its end.
func TestStartWaitClientLeaving(t *testing.T) {
	t.Parallel()
	gate, release := holdPulls(t)
	f, e := waitingPullEnv(t, dockertest.FakeConfig{PullHold: gate}, nil)
	ctx, leave := context.WithCancel(testsupport.Context(t))
	defer leave()
	r := f.pullReq(e, "?wait=true&timeout=50")
	r.ctx = ctx
	ch := sendWait(t, f, r)
	// Leaving before the job is made would cancel the start's own reads, and there would be no job to go on.
	waitForStartedJob(t, f)
	leave()
	rec := testsupport.Await(t, "the start to return after the client left", ch)
	if strings.Contains(rec.Body.String(), `"job`) {
		t.Errorf("an answer to a client that left holds the job: %s", rec.Body)
	}
	job := assertOneRunningJob(t, f)
	release()
	if final, err := f.jobHub.Wait(testsupport.Context(t), job.ID); err != nil || final.State != jobs.JobDone {
		t.Errorf("the job ended as %q (%v), want done", final.State, err)
	}
}

// A pull whose job cannot be written is refused, waiting or not, and nothing is pulled (D-08).
func TestStartWaitNotRecordedPullsNothing(t *testing.T) {
	t.Parallel()
	record := &flakyRecord{}
	f, e := waitingPullEnv(t, dockertest.FakeConfig{}, func(f *envFix) {
		f.jobHub = jobs.New(jobs.Options{Store: record})
		t.Cleanup(f.jobHub.Close)
	})
	record.fail.Store(true)
	audited := f.auditCount(t)

	for _, query := range []string{"", "?wait=true"} {
		rec := f.call(t, f.pullReq(e, query))
		if rec.Code != http.StatusServiceUnavailable || problemType(t, rec) != "jobs_unavailable" {
			t.Fatalf("%q: %d %s, want 503 jobs_unavailable", query, rec.Code, rec.Body)
		}
		if got := problemDetail(t, rec); got != notRecordedDetail {
			t.Errorf("%q: detail = %q, want %q", query, got, notRecordedDetail)
		}
		if got := rec.Header().Get("Retry-After"); got != "2" {
			t.Errorf("%q: Retry-After = %q, want 2", query, got)
		}
	}
	if n := f.jobWaits.Held(); n != 0 {
		t.Errorf("Held() = %d, want 0", n)
	}
	if left := f.allJobs(); len(left) != 0 {
		t.Errorf("the hub holds %+v, want no job", left)
	}
	if writes := f.fake.Writes(); len(writes) != 0 {
		t.Errorf("the engine was asked to write: %v, want no pull", writes)
	}
	if n := f.auditCount(t); n != audited {
		t.Errorf("audit rows went from %d to %d, want none", audited, n)
	}
}
