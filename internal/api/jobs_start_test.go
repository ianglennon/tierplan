// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The status link every start route answers with (Phase 43, JOB-01, D-03): Location, Retry-After and
// statusUrl, filled by the one hook in httpx.Register from the body's jobId.

// assertLinked requires the 202 of a start route to carry its status link for jobID: Location at
// /api/jobs/{jobID}, Retry-After 2 and a statusUrl in the body equal to Location.
func assertLinked(t *testing.T, rec *httptest.ResponseRecorder, jobID string) {
	t.Helper()
	want := "/api/jobs/" + jobID
	if got := rec.Header().Get("Location"); got != want {
		t.Errorf("Location = %q, want %q", got, want)
	}
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Errorf("Retry-After = %q, want 2", got)
	}
	var body struct {
		JobID     string `json:"jobId"`
		StatusURL string `json:"statusUrl"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %s: %v", rec.Body, err)
	}
	if body.JobID != jobID {
		t.Errorf("body jobId = %q, want %q", body.JobID, jobID)
	}
	if body.StatusURL != want {
		t.Errorf("body statusUrl = %q, want %q (the same as Location)", body.StatusURL, want)
	}
}

// startedJobID reads the jobId a 202 answered with.
func startedJobID(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var started struct {
		JobID string `json:"jobId"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &started); err != nil || started.JobID == "" {
		t.Fatalf("answer = %s (%v), want a jobId", rec.Body, err)
	}
	return started.JobID
}

// A write token's stack deploy answers with the link to follow it, and the link answers 200 with the same
// token (tracer).
func TestJobStartStackDeployLinksTheStatus(t *testing.T) {
	t.Parallel()
	f, e := stackEnv(t, nil)
	stackID, version := deployableStack(t, f, e)
	f.addEnvUser(t, "operator-1", e.ID, "operator")
	_, write := mintModeToken(t, f.authFixture, "operator-1", "write")

	rec := f.bearerDo(t, write, http.MethodPost, deployPath(e, stackID), `{"draftVersion":`+itoaT(version)+`}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("deploy with a write token: %d %s, want 202", rec.Code, rec.Body)
	}
	id := startedJobID(t, rec)
	assertLinked(t, rec, id)

	var body struct {
		StatusURL string `json:"statusUrl"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	got := f.bearerDo(t, write, http.MethodGet, body.StatusURL, "")
	if got.Code != http.StatusOK {
		t.Fatalf("GET %s with the same token: %d %s, want 200", body.StatusURL, got.Code, got.Body)
	}
	var job jobAnswerBody
	if err := json.Unmarshal(got.Body.Bytes(), &job); err != nil {
		t.Fatalf("decode %s: %v", got.Body, err)
	}
	if job.ID != id {
		t.Errorf("the status link answered job %q, want %q", job.ID, id)
	}
}

// A roll back answers with the same link, and the link answers 200 for the caller.
func TestJobStartStackRollbackLinksTheStatus(t *testing.T) {
	t.Parallel()
	f, e := stackEnv(t, nil)
	admin := f.caller(t, e, "envadmin-1", "admin")
	operator := f.caller(t, e, "operator-1", "operator")
	st := newStack(t, admin, "lk")
	f.deployGood(t, operator, st.ID, composeWeb127)
	f.deployGood(t, operator, st.ID, composeWeb128)

	rec := operator.do(http.MethodPost, rollbackPath(st.ID), "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("roll back: %d %s, want 202", rec.Code, rec.Body)
	}
	id := startedJobID(t, rec)
	assertLinked(t, rec, id)

	var body struct {
		StatusURL string `json:"statusUrl"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	got := f.call(t, authReq{method: http.MethodGet, path: body.StatusURL, cookie: operator.cookie, csrf: operator.csrf})
	if got.Code != http.StatusOK {
		t.Fatalf("GET %s as the caller: %d %s, want 200", body.StatusURL, got.Code, got.Body)
	}
	var job jobAnswerBody
	if err := json.Unmarshal(got.Body.Bytes(), &job); err != nil {
		t.Fatalf("decode %s: %v", got.Body, err)
	}
	if job.ID != id || job.Kind != "stack_deploy" {
		t.Errorf("the status link answered %+v, want the roll back job %s of kind stack_deploy", job, id)
	}
	if j := f.awaitDeploy(t, id); j.State != "done" {
		t.Fatalf("roll back job = %+v, want it done", j)
	}
}

// At the owner's cap a stack job is refused 429 too_many_deploys with Retry-After, and no link; once the
// running jobs end, the same deploy is taken (D-26).
func TestJobCapRetryAfterOnStackJobs(t *testing.T) {
	t.Parallel()
	f, e := stackEnv(t, nil)
	stackID, version := deployableStack(t, f, e)
	f.addEnvUser(t, "operator-1", e.ID, "operator")
	_, write := mintModeToken(t, f.authFixture, "operator-1", "write")
	draft := `{"draftVersion":` + itoaT(version) + `}`

	// Five jobs of the caller's owner string, each waiting on its context.
	owner := "user:id-operator-1"
	var running []string
	for range 5 {
		job, err := f.jobHub.Start(jobs.Spec{Kind: "pull", EnvID: e.ID, Owner: owner}, func(ctx context.Context, _ *jobs.Reporter) { <-ctx.Done() })
		if err != nil {
			t.Fatalf("starting a job to fill the cap: %v", err)
		}
		running = append(running, job.ID)
	}

	rec := f.bearerDo(t, write, http.MethodPost, deployPath(e, stackID), draft)
	if rec.Code != http.StatusTooManyRequests || problemType(t, rec) != "too_many_deploys" {
		t.Fatalf("deploy at the cap: %d %s, want 429 too_many_deploys", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Errorf("Retry-After = %q, want 2", got)
	}
	if _, ok := rec.Header()["Location"]; ok {
		t.Errorf("Location = %q, want none on a refused start", rec.Header().Get("Location"))
	}

	for _, id := range running {
		if err := f.jobHub.Cancel(id); err != nil {
			t.Fatalf("cancel %s: %v", id, err)
		}
		if _, err := f.jobHub.Wait(testsupport.Context(t), id); err != nil {
			t.Fatalf("wait %s: %v", id, err)
		}
	}
	rec = f.bearerDo(t, write, http.MethodPost, deployPath(e, stackID), draft)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("deploy after the five ended: %d %s, want 202", rec.Code, rec.Body)
	}
	assertLinked(t, rec, startedJobID(t, rec))
}

// A write token's image pull answers with the link to follow it, and the owner's read token follows
// the link to a finished pull (tracer, JOB-01 success criterion 1).
func TestJobStartPullLinksTheStatus(t *testing.T) {
	t.Parallel()
	f, e := dashEnv(t, dockertest.FakeConfig{Hostname: "node-1"})
	f.addEnvUser(t, "operator-1", e.ID, "operator")
	_, write := mintModeToken(t, f.authFixture, "operator-1", "write")
	_, read := mintModeToken(t, f.authFixture, "operator-1", "read")
	awaitOnline(t, f.mon, e.ID)

	rec := f.bearerDo(t, write, http.MethodPost, "/api/env/"+e.ID+"/images/pull", `{"ref":"busybox:1.36"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("pull with a write token: %d %s, want 202", rec.Code, rec.Body)
	}
	id := startedJobID(t, rec)
	assertLinked(t, rec, id)

	awaitPullJob(t, f.jobHub, id, "the pull to finish", jobs.Job.Finished)

	var body struct {
		StatusURL string `json:"statusUrl"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	got := f.bearerDo(t, read, http.MethodGet, body.StatusURL, "")
	if got.Code != http.StatusOK {
		t.Fatalf("GET %s with the owner's read token: %d %s, want 200", body.StatusURL, got.Code, got.Body)
	}
	var job jobAnswerBody
	if err := json.Unmarshal(got.Body.Bytes(), &job); err != nil {
		t.Fatalf("decode %s: %v", got.Body, err)
	}
	if job.ID != id || job.Kind != "pull" || job.State != "done" {
		t.Errorf("the status link answered %+v, want job %s of kind pull in state done", job, id)
	}
}

// A stack's stop, start and removal answer with the link to follow them, and each link answers 200 for the
// caller with the kind of the job.
func TestJobStartStackRemoveAndLifecycleLinkTheStatus(t *testing.T) {
	t.Parallel()
	f, e := stackEnv(t, nil)
	admin := f.caller(t, e, "envadmin-1", "admin")
	operator := f.caller(t, e, "operator-1", "operator")
	st := newStack(t, admin, "lnk")
	f.deployGood(t, operator, st.ID, composeWebAndApi)

	// follows reads the job through the statusUrl of the answer as its caller and requires its kind.
	follows := func(c *roleCaller, rec *httptest.ResponseRecorder, id, kind string) {
		t.Helper()
		var body struct {
			StatusURL string `json:"statusUrl"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if j := f.awaitDeploy(t, id); j.State != "done" {
			t.Fatalf("%s job = %+v, want it done", kind, j)
		}
		got := f.call(t, authReq{method: http.MethodGet, path: body.StatusURL, cookie: c.cookie, csrf: c.csrf})
		if got.Code != http.StatusOK {
			t.Fatalf("GET %s as the caller: %d %s, want 200", body.StatusURL, got.Code, got.Body)
		}
		var job jobAnswerBody
		if err := json.Unmarshal(got.Body.Bytes(), &job); err != nil {
			t.Fatalf("decode %s: %v", got.Body, err)
		}
		if job.ID != id || job.Kind != kind {
			t.Errorf("the status link answered %+v, want job %s of kind %s", job, id, kind)
		}
	}

	rec := operator.do(http.MethodPost, stopPath(st.ID), "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("stop: %d %s, want 202", rec.Code, rec.Body)
	}
	id := startedJobID(t, rec)
	assertLinked(t, rec, id)
	follows(operator, rec, id, "stack_stop")

	rec = operator.do(http.MethodPost, startPath(st.ID), "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("start: %d %s, want 202", rec.Code, rec.Body)
	}
	id = startedJobID(t, rec)
	assertLinked(t, rec, id)
	follows(operator, rec, id, "stack_start")

	rec = admin.do(http.MethodPost, removePath(st.ID), removeBody("lnk", false))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("remove: %d %s, want 202", rec.Code, rec.Body)
	}
	id = startedJobID(t, rec)
	assertLinked(t, rec, id)
	follows(admin, rec, id, "stack_remove")
}

// A started vulnerability scan answers with the link to follow it.
func TestJobStartVulnScanLinksTheStatus(t *testing.T) {
	t.Parallel()
	f := newScanJobsFix(t)
	c := f.cookies["operator"]

	rec := f.call(t, authReq{method: http.MethodPost, path: "/api/env/" + f.envA + "/vulns/scan", cookie: c[0], csrf: c[1], body: `{"all":true}`})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("start a scan: %d %s, want 202", rec.Code, rec.Body)
	}
	assertLinked(t, rec, startedJobID(t, rec))
}

// A janitor run started by an Env Admin answers with the link to follow it, keeps its runId, and the link
// answers 200 with the kind janitor_run.
func TestJobStartJanitorRunLinksTheStatus(t *testing.T) {
	t.Parallel()
	s := janitorSwarm(t, onWorker(exitedSlot(5)), nil)
	_, preview := s.previewJanitor(t)
	s.addUser(t, "ada", false)
	s.addEnvRole(t, "ada", s.env.ID, "admin")
	cookie, csrf := s.signIn(t, "ada", false)

	rec := s.call(t, authReq{method: http.MethodPost, path: "/api/env/" + s.env.ID + "/janitor/runs", body: tick(preview.Items[0]), cookie: cookie, csrf: csrf})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("Clean now: %d %s, want 202", rec.Code, rec.Body)
	}
	id := startedJobID(t, rec)
	assertLinked(t, rec, id)
	var body struct {
		RunID     string `json:"runId"`
		StatusURL string `json:"statusUrl"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.RunID == "" {
		t.Fatalf("answer = %s (%v), want a runId beside the link", rec.Body, err)
	}
	s.awaitRun(t, id)

	got := s.call(t, authReq{method: http.MethodGet, path: body.StatusURL, cookie: cookie, csrf: csrf})
	if got.Code != http.StatusOK {
		t.Fatalf("GET %s as the starter: %d %s, want 200", body.StatusURL, got.Code, got.Body)
	}
	var job jobAnswerBody
	if err := json.Unmarshal(got.Body.Bytes(), &job); err != nil {
		t.Fatalf("decode %s: %v", got.Body, err)
	}
	if job.ID != id || job.Kind != "janitor_run" {
		t.Errorf("the status link answered %+v, want job %s of kind janitor_run", job, id)
	}
}
