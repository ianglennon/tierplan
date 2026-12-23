// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/dockerx"
	"github.com/ianglennon/tierplan/internal/dockerx/dockertest"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// wait=true on the stack operations and the image update (plan 49-09, JOB-02: D-11 to D-13, D-41; D-08 and D-22 are in start_request_test.go and
// jobs_cap_test.go). A stack that must stay deploying has its service held in "preparing", and a removal that must stay
// running has the Compose stand-in held, so no test depends on how fast a job is.

// stackStartAnswer is the answer of a stack operation that started: the fields each route has, and job when it waited.
type stackStartAnswer struct {
	StatusURL string          `json:"statusUrl"`
	JobID     string          `json:"jobId"`
	Revision  int64           `json:"revision"`
	Recreates *bool           `json:"recreates"`
	Job       json.RawMessage `json:"job"`
}

// waitedJob is the job of a waiting start's 200.
type waitedJob struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	State string `json:"state"`
	Items []struct {
		ID    string `json:"id"`
		State string `json:"state"`
		Code  string `json:"code"`
	} `json:"items"`
}

// assertStartWaited requires the 200 of a start whose job ended in time: statusUrl and no Location or Retry-After (D-12), and a
// job field that is byte for byte what the job route answers the same caller then. It returns the answer and the job.
func assertStartWaited(t *testing.T, c *roleCaller, rec *httptest.ResponseRecorder, kind string) (stackStartAnswer, waitedJob) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("waiting start: %d %s, want 200", rec.Code, rec.Body)
	}
	a := answerOf[stackStartAnswer](t, rec)
	if a.JobID == "" || a.StatusURL != "/api/jobs/"+a.JobID || a.Job == nil {
		t.Fatalf("the 200 = %s, want jobId, statusUrl and job", rec.Body)
	}
	for _, h := range []string{"Location", "Retry-After"} {
		if _, ok := rec.Header()[h]; ok {
			t.Errorf("header %s = %q, want none on a 200", h, rec.Header().Get(h))
		}
	}
	if cc := rec.Header().Values("Cache-Control"); len(cc) != 1 || cc[0] != "no-store" {
		t.Errorf("Cache-Control = %v, want one no-store", cc)
	}
	read := c.f.call(t, authReq{method: http.MethodGet, path: a.StatusURL, cookie: c.cookie, csrf: c.csrf})
	if read.Code != http.StatusOK {
		t.Fatalf("GET the job: %d %s", read.Code, read.Body)
	}
	if want := string(bytes.TrimSpace(read.Body.Bytes())); string(a.Job) != want {
		t.Errorf("job = %s\nwant what the job route answers: %s", a.Job, want)
	}
	var job waitedJob
	if err := json.Unmarshal(a.Job, &job); err != nil {
		t.Fatalf("decode %s: %v", a.Job, err)
	}
	if job.ID != a.JobID || job.Kind != kind {
		t.Errorf("job = %s, want job %s of kind %s", a.Job, a.JobID, kind)
	}
	return a, job
}

// assertNoLock requires that no stack operation holds the environment.
func assertNoLock(t *testing.T, f *envFix, envID string) {
	t.Helper()
	if held, ok := f.stackLocks.Held(envID); ok {
		t.Errorf("the environment's lock is held by %+v, want it free", held)
	}
}

// runningDeploy is the ID of the one deploy job that runs.
func runningDeploy(t *testing.T, f *envFix) string {
	t.Helper()
	running := f.jobHub.List(func(j jobs.Job) bool { return j.Kind == "stack_deploy" && !j.Finished() })
	if len(running) != 1 {
		t.Fatalf("running deploys = %+v, want one", running)
	}
	return running[0].ID
}

// waitQuery is a start that waits as long as a start may.
const waitQuery = "?wait=true&timeout=50"

// deployNow saves compose over the draft and deploys it as c with the query appended, answering at once or when the job ended.
func deployNow(t *testing.T, c *roleCaller, stackID, compose, query string) *httptest.ResponseRecorder {
	t.Helper()
	v := saveCompose(t, c, stackID, compose, `[]`)
	return c.do(http.MethodPost, "stacks/"+stackID+"/deploys"+query, `{"draftVersion":`+itoaT(v)+`}`)
}

// One request deploys, rolls back, stops, starts and removes a stack and answers with how each ended (tracer, D-11, D-12). Each
// is sent as soon as the one before has answered, so no wait leaves the environment locked behind it.
func TestStartWaitStackOperationsAnswerTheFinishedJob(t *testing.T) {
	t.Parallel()
	f, e := stackEnv(t, nil)
	admin := f.caller(t, e, "envadmin-1", "admin")
	op := f.caller(t, e, "operator-1", "operator")
	st := newStack(t, admin, "waited")
	ended := func(c *roleCaller, rec *httptest.ResponseRecorder, kind string) stackStartAnswer {
		t.Helper()
		a, job := assertStartWaited(t, c, rec, kind)
		if job.State != jobs.JobDone {
			t.Fatalf("%s: job.state = %q, want done: %s", kind, job.State, a.Job)
		}
		assertNoLock(t, f, e.ID)
		return a
	}

	for i, compose := range []string{composeWeb127, composeWeb128} {
		a := ended(op, deployNow(t, op, st.ID, compose, waitQuery), "stack_deploy")
		if a.Revision != int64(i+1) {
			t.Errorf("deploy %d: revision = %d, want %d", i+1, a.Revision, i+1)
		}
	}
	if a := ended(op, op.do(http.MethodPost, rollbackPath(st.ID)+waitQuery, ""), "stack_deploy"); a.Revision != 3 {
		t.Errorf("roll back: revision = %d, want 3", a.Revision)
	}
	ended(op, op.do(http.MethodPost, stopPath(st.ID)+waitQuery, ""), "stack_stop")
	if a := ended(op, op.do(http.MethodPost, startPath(st.ID)+waitQuery, ""), "stack_start"); a.Recreates == nil || *a.Recreates {
		t.Errorf("start: recreates = %v, want false", a.Recreates)
	}
	// The job is in the answer although the stack it removed is gone.
	ended(admin, admin.do(http.MethodPost, removePath(st.ID)+waitQuery, removeBody("waited", false)), "stack_remove")
	if rec := admin.do(http.MethodGet, "stacks/"+st.ID, ""); rec.Code != http.StatusNotFound {
		t.Errorf("GET of the removed stack: %d %s, want 404", rec.Code, rec.Body)
	}
	if n := f.jobWaits.Held(); n != 0 {
		t.Errorf("Held() = %d, want 0", n)
	}
}

// A deploy whose service the swarm refuses is a 200 too, with the item that failed (D-12). The job reads partial, not failed:
// the steps before the service are done.
func TestStartWaitStackDeployThatFails(t *testing.T) {
	t.Parallel()
	f, e := stackEnv(t, func(c *dockertest.FakeConfig) {
		c.ServiceCreateError = "rpc error: code = InvalidArgument desc = no"
	})
	admin := f.caller(t, e, "envadmin-1", "admin")
	op := f.caller(t, e, "operator-1", "operator")
	st := newStack(t, admin, "shop")

	_, job := assertStartWaited(t, op, deployNow(t, op, st.ID, composeWeb127, waitQuery), "stack_deploy")
	if job.State != jobs.JobPartial {
		t.Errorf("job.state = %q, want partial", job.State)
	}
	var failed bool
	for _, it := range job.Items {
		failed = failed || (it.ID == "service:shop_web" && it.State == jobs.ItemFailed && it.Code == "service_rejected")
	}
	if !failed {
		t.Errorf("items = %+v, want service:shop_web failed with service_rejected", job.Items)
	}
	assertNoLock(t, f, e.ID)
}

// With the caller's wait slots held a waiting deploy is refused before the handler runs: no revision, no lock, no job
// (D-13).
func TestStartWaitStackDeployWithEverySlotHeldStoresNothing(t *testing.T) {
	t.Parallel()
	f, e := stackEnvTuned(t, func(f *envFix) { f.jobWaits = api.NewJobWaits(1) })
	admin := f.caller(t, e, "envadmin-1", "admin")
	op := f.caller(t, e, "operator-1", "operator")
	st := newStack(t, admin, "held")
	v := saveCompose(t, op, st.ID, composeWeb127, `[]`)
	body := `{"draftVersion":` + itoaT(v) + `}`
	other, finish := startRunningJob(t, f, e, "user:id-operator-1", nil)
	wait := sendWait(t, f, authReq{method: http.MethodGet, path: "/api/jobs/" + other + waitQuery, cookie: op.cookie, csrf: op.csrf})
	waitHeld(t, f, 1)
	before := len(f.allJobs())

	rec := op.do(http.MethodPost, "stacks/"+st.ID+"/deploys"+waitQuery, body)
	if rec.Code != http.StatusTooManyRequests || problemType(t, rec) != "too_many_streams" {
		t.Fatalf("a waiting deploy with every slot held: %d %s, want 429 too_many_streams", rec.Code, rec.Body)
	}
	if revs := f.revisions(t, st.ID); len(revs) != 0 {
		t.Errorf("revisions = %+v, want none", revs)
	}
	assertNoLock(t, f, e.ID)
	if n := len(f.allJobs()); n != before {
		t.Errorf("the hub holds %d jobs, want the %d from before", n, before)
	}
	finish()
	testsupport.Await(t, "the wait that held the slot", wait)
}

// A wait that runs out is the usual 202, and the deploy ends by itself and frees the environment: the wait holds nothing of it
// (D-12, D-13).
func TestStartWaitStackDeployTimesOutWith202(t *testing.T) {
	t.Parallel()
	f, e := stackEnv(t, nil)
	admin := f.caller(t, e, "envadmin-1", "admin")
	op := f.caller(t, e, "operator-1", "operator")
	st := newStack(t, admin, "slow")

	f.fake.SetTaskState("slow_web", "preparing", "")
	id := assertAccepted(t, deployNow(t, op, st.ID, composeWeb127, "?wait=true&timeout=1"))
	if n := f.jobWaits.Held(); n != 0 {
		t.Errorf("Held() = %d, want 0", n)
	}
	f.fake.SetTaskState("slow_web", "", "")
	if job := f.awaitDeploy(t, id); job.State != jobs.JobDone {
		t.Fatalf("after the timeout the deploy = %+v, want done", job)
	}
	assertNoLock(t, f, e.ID)
	if rec := deployNow(t, op, st.ID, composeWeb128, ""); rec.Code != http.StatusAccepted {
		t.Fatalf("the next deploy: %d %s, want 202", rec.Code, rec.Body)
	}
}

// The environment's lock is free when a deploy's job ends, whether or not the request that waits for it has answered yet: the
// next deploy is taken and not refused operation_locked.
func TestStartWaitStackLockEndsWithTheJob(t *testing.T) {
	t.Parallel()
	f, e := stackEnv(t, nil)
	admin := f.caller(t, e, "envadmin-1", "admin")
	op := f.caller(t, e, "operator-1", "operator")
	st := newStack(t, admin, "handed")
	v := saveCompose(t, op, st.ID, composeWeb127, `[]`)

	f.fake.SetTaskState("handed_web", "preparing", "")
	ch := sendWait(t, f, authReq{method: http.MethodPost, path: "/api/env/" + e.ID + "/stacks/" + st.ID + "/deploys" + waitQuery,
		body: `{"draftVersion":` + itoaT(v) + `}`, cookie: op.cookie, csrf: op.csrf})
	waitHeld(t, f, 1)
	// testsupport: external, the job starts on the server's own goroutine after the wait slot is taken
	testsupport.WaitFor(t, "the deploy job", func() bool {
		return len(f.jobHub.List(func(j jobs.Job) bool { return j.Kind == "stack_deploy" })) == 1
	})
	id := runningDeploy(t, f)
	f.fake.SetTaskState("handed_web", "", "")
	f.awaitDeploy(t, id)
	assertNoLock(t, f, e.ID)
	if rec := deployNow(t, op, st.ID, composeWeb128, ""); rec.Code != http.StatusAccepted {
		t.Fatalf("a deploy as the first one ends: %d %s, want 202", rec.Code, rec.Body)
	}
	assertStartWaited(t, op, testsupport.Await(t, "the waiting deploy", ch), "stack_deploy")
}

// The removal of a stack whose environment goes away during the wait answers 202 with the jobId (D-41): a token's sight of the
// job goes with the environment, and the removal has started, so it is no error. A session that started it would keep its
// sight as the job's owner.
func TestStartWaitStackRemovalOfAnEnvironmentThatGoesAway(t *testing.T) {
	t.Parallel()
	down := make(chan struct{}, 1)
	f, e, _ := standaloneEnvTuned(t, nil, func(f *envFix) {
		f.jobWaitRecheck = waitTick
		f.stackDown = func(ctx context.Context, _ *dockerx.Client, _ string) error {
			select {
			case down <- struct{}{}:
			default:
			}
			// Held until the hub closes at the end of the test.
			<-ctx.Done()
			return ctx.Err()
		}
	})
	admin := f.caller(t, e, "envadmin-1", "admin")
	op := f.caller(t, e, "operator-1", "operator")
	st := newStack(t, admin, "solo")
	if job := f.deployAndWait(t, op, st.ID, `{"draftVersion":1}`); job.State != jobs.JobDone {
		t.Fatalf("deploy = %+v", job)
	}
	// The host holds a container of the stack, so the removal asks the SDK to take it down, which the stand-in holds.
	cfg := swarmManagerEngine()
	cfg.SwarmState, cfg.SwarmControl, cfg.NodeRows = "", false, nil
	cfg.Containers = []dockertest.FakeContainer{{
		ID: "c1", Names: []string{"/solo-web-1"}, Image: "nginx", State: "running",
		Labels: map[string]string{"com.docker.compose.project": "solo", "com.docker.compose.service": "web", "tierplan.stack.id": st.ID},
	}}
	f.fake.Reconfigure(cfg)
	_, secret := mintModeToken(t, f.authFixture, "envadmin-1", "write")

	ch := sendWait(t, f, authReq{method: http.MethodPost, path: "/api/env/" + e.ID + "/" + removePath(st.ID) + waitQuery,
		body: removeBody("solo", false), headers: map[string]string{"Authorization": "Bearer " + secret}})
	testsupport.Await(t, "the removal to take the containers down", down)
	waitHeld(t, f, 1)
	if rec := f.req(t, http.MethodDelete, "/api/environments/"+e.ID, ""); rec.code != http.StatusNoContent {
		t.Fatalf("remove the environment: %d %s, want 204", rec.code, rec.body)
	}
	id := assertAccepted(t, testsupport.Await(t, "the waiting removal", ch))
	if job, ok := f.jobHub.Get(id); !ok || job.Finished() {
		t.Errorf("the removal = %+v (found %v), want it still running", job, ok)
	}
	if n := f.jobWaits.Held(); n != 0 {
		t.Errorf("Held() = %d, want 0", n)
	}
}

// A deploy whose job cannot be written is refused: 503, the revision failed and the lock free. A deploy the server makes for
// itself, as a git poll or a webhook does, runs all the same and is charged to no token (D-08).
func TestStartWaitStackSystemDeployRunsUnrecorded(t *testing.T) {
	t.Parallel()
	record := &flakyRecord{}
	f, e := stackEnvTuned(t, func(f *envFix) {
		f.jobHub = jobs.New(jobs.Options{Store: record})
		t.Cleanup(f.jobHub.Close)
	})
	admin := f.caller(t, e, "envadmin-1", "admin")
	op := f.caller(t, e, "operator-1", "operator")
	st := newStack(t, admin, "auto")
	record.fail.Store(true)

	rec := deployNow(t, op, st.ID, composeWeb127, waitQuery)
	if rec.Code != http.StatusServiceUnavailable || problemType(t, rec) != "jobs_unavailable" || rec.Header().Get("Retry-After") != "2" {
		t.Fatalf("a deploy that cannot be recorded: %d %v %s, want 503 jobs_unavailable with Retry-After 2", rec.Code, rec.Header(), rec.Body)
	}
	if got := problemDetail(t, rec); got != notRecordedDetail {
		t.Errorf("detail = %q, want %q", got, notRecordedDetail)
	}
	if revs := f.revisions(t, st.ID); len(revs) != 1 || revs[0].Outcome != "failed" {
		t.Errorf("revisions = %+v, want the one, failed", revs)
	}
	assertNoLock(t, f, e.ID)
	if n := f.jobWaits.Held(); n != 0 {
		t.Errorf("Held() = %d, want 0", n)
	}

	for i, trigger := range []string{"poll", "webhook"} {
		v := saveCompose(t, admin, st.ID, []string{composeWeb128, composeWeb129}[i], `[]`)
		started, err := deployerOf(f).DeployDraft(testsupport.Context(t), rbac.OnBehalf("system:gitsync", "id-operator-1"), e.ID, st.ID, v, trigger)
		if err != nil {
			t.Fatalf("%s: DeployDraft: %v", trigger, err)
		}
		if job := f.awaitDeploy(t, started.JobID); job.State != jobs.JobDone {
			t.Fatalf("%s: job = %+v, want done", trigger, job)
		}
		if job, ok := f.jobHub.Get(started.JobID); !ok || job.TokenID != "" {
			t.Errorf("%s: job = %+v (found %v), want no token", trigger, job, ok)
		}
	}
	if revs := f.revisions(t, st.ID); !slices.Equal([]string{revs[1].Outcome, revs[2].Outcome}, []string{"good", "good"}) {
		t.Errorf("revisions = %+v, want the two system deploys good", revs)
	}
}

// An image update of a plain service that waits answers with the ended update (D-11, D-12).
func TestStartWaitImageUpdateAnswersTheFinishedJob(t *testing.T) {
	t.Parallel()
	heads := newScriptedHeads(map[string]headAnswer{"team/web": {digest: updDigest('b')}})
	f, e := updateEnvOf(t, heads, nil, plainService("web", 'a'))
	if rec := f.checkNow(t, e); rec.code != http.StatusOK {
		t.Fatalf("check now: %d %s", rec.code, rec.body)
	}
	op := f.caller(t, e, "operator-1", "operator")

	rec := op.do(http.MethodPost, "updates/run"+waitQuery, updateRunBody("web", map[string]string{"web": updDigest('b')}))
	a, job := assertStartWaited(t, op, rec, "image_update")
	if job.State != jobs.JobDone {
		t.Errorf("job.state = %q, want done: %s", job.State, a.Job)
	}
	assertNoLock(t, f, e.ID)
	if n := f.jobWaits.Held(); n != 0 {
		t.Errorf("Held() = %d, want 0", n)
	}
}

// An update of a service of a stack TierPlan manages runs as the stack's deploy, so that is the job it waits for.
func TestStartWaitStackImageUpdateAnswersTheFinishedDeploy(t *testing.T) {
	t.Parallel()
	s := newShop(t, "web", "api")
	s.move(t, "web", 'b')

	rec := s.operator.do(http.MethodPost, "updates/run"+waitQuery, stackRunBody("service", "shop_web", map[string]string{"shop_web": updDigest('b')}))
	a, job := assertStartWaited(t, s.operator, rec, "stack_deploy")
	if got := answerOf[stackRunAnswer](t, rec); got.StackID != s.st.ID {
		t.Errorf("stackId = %q, want %q", got.StackID, s.st.ID)
	}
	if job.State != jobs.JobDone {
		t.Errorf("job.state = %q, want done: %s", job.State, a.Job)
	}
	assertNoLock(t, s.f, s.e.ID)
	if n := s.f.jobWaits.Held(); n != 0 {
		t.Errorf("Held() = %d, want 0", n)
	}
}
