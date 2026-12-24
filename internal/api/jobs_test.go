// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/access"
	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/ingresscert"
	"github.com/ianglennon/tierplan/internal/ingressdeploy"
	"github.com/ianglennon/tierplan/internal/janitor"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/updates"
	"github.com/ianglennon/tierplan/internal/vulnscan"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The unified job route GET /api/jobs/{jobId} (Phase 43, JOB-02, JOB-04): the fixtures are the stack deploy
// and token tests': a fake swarm manager behind the real router, policy, composite authenticator and job hub.

// getJobAs reads a job's status with a personal token and nothing else.
func getJobAs(t *testing.T, f *envFix, secret, id string) *httptest.ResponseRecorder {
	t.Helper()
	return f.bearerDo(t, secret, http.MethodGet, "/api/jobs/"+id, "")
}

// jobAnswerBody is the body of the unified route.
type jobAnswerBody struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	EnvID      string `json:"envId"`
	State      string `json:"state"`
	CreatedAt  string `json:"createdAt"`
	FinishedAt string `json:"finishedAt"`
	Items      []struct {
		ID    string `json:"id"`
		State string `json:"state"`
	} `json:"items"`
}

// A token that started a deploy follows it to the end at the unified route, with a read token of the same
// owner: the whole path of the route, the visibility chain and the kind table in one go (tracer).
func TestJobRouteFollowsATokenDeployToTheEnd(t *testing.T) {
	t.Parallel()
	f, e := stackEnv(t, nil)
	stackID, version := deployableStack(t, f, e)
	f.addEnvUser(t, "operator-1", e.ID, "operator")
	_, write := mintModeToken(t, f.authFixture, "operator-1", "write")
	_, read := mintModeToken(t, f.authFixture, "operator-1", "read")

	rec := f.bearerDo(t, write, http.MethodPost, deployPath(e, stackID), `{"draftVersion":`+itoaT(version)+`}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("deploy with a write token: %d %s, want 202", rec.Code, rec.Body)
	}
	var started struct {
		JobID string `json:"jobId"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &started); err != nil || started.JobID == "" {
		t.Fatalf("deploy answer = %s (%v)", rec.Body, err)
	}

	rec = getJobAs(t, f, read, started.JobID)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/jobs/%s with a read token: %d %s, want 200", started.JobID, rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	var first jobAnswerBody
	if err := json.Unmarshal(rec.Body.Bytes(), &first); err != nil {
		t.Fatalf("decode %s: %v", rec.Body, err)
	}
	if first.ID != started.JobID || first.Kind != "stack_deploy" || first.EnvID != e.ID || first.CreatedAt == "" || len(first.Items) == 0 {
		t.Fatalf("first read = %+v, want the deploy's id, kind stack_deploy, env %s, a createdAt and items", first, e.ID)
	}

	if _, err := f.jobHub.Wait(testsupport.Context(t), started.JobID); err != nil {
		t.Fatalf("waiting for the deploy: %v", err)
	}
	rec = getJobAs(t, f, read, started.JobID)
	if rec.Code != http.StatusOK {
		t.Fatalf("second read: %d %s, want 200", rec.Code, rec.Body)
	}
	var last jobAnswerBody
	if err := json.Unmarshal(rec.Body.Bytes(), &last); err != nil {
		t.Fatalf("decode %s: %v", rec.Body, err)
	}
	if last.State != "done" || last.FinishedAt == "" {
		t.Fatalf("second read = %+v, want state done with a finishedAt", last)
	}
	for _, it := range last.Items {
		if it.State != "done" {
			t.Errorf("item %s is %q, want done", it.ID, it.State)
		}
	}
	t.Logf("second read at state %s, finishedAt %s, %d items", last.State, last.FinishedAt, len(last.Items))
}

// startFinishedJob starts a job on the fixture's hub whose one item ends done with the result, waits for it to end and
// returns its ID. A spec with no items gets one, "i1".
func startFinishedJob(t *testing.T, f *envFix, spec jobs.Spec, result map[string]string) string {
	t.Helper()
	return startFinishedJobFor(context.Background(), t, f, spec, result)
}

// startFinishedJobFor is startFinishedJob for the request ctx carries, if any.
func startFinishedJobFor(ctx context.Context, t *testing.T, f *envFix, spec jobs.Spec, result map[string]string) string {
	t.Helper()
	if len(spec.Items) == 0 {
		spec.Items = []jobs.ItemSpec{{ID: "i1", Label: "one"}}
	}
	id := spec.Items[0].ID
	job, err := f.jobHub.StartFor(ctx, spec, func(_ context.Context, rep *jobs.Reporter) {
		rep.Finish(id, jobs.ItemDone, "", "", result)
	})
	if err != nil {
		t.Fatalf("start a %s job: %v", spec.Kind, err)
	}
	if _, err := f.jobHub.Wait(testsupport.Context(t), job.ID); err != nil {
		t.Fatalf("wait for the %s job: %v", spec.Kind, err)
	}
	return job.ID
}

// jsonObjectKeys is the sorted top-level keys of a JSON object.
func jsonObjectKeys(t *testing.T, raw []byte) []string {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("not an object: %v: %s", err, raw)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// The body is a whitelist (D-10): a job's Meta, owner, token and output never leave the hub, whatever the kind. Every served
// kind is started by a token with a sentinel in its Meta and read back.
func TestJobBodyNeverCarriesMetaOrOwner(t *testing.T) {
	t.Parallel()
	f, e := stackEnv(t, nil)
	const sentinel = "SENTINEL-request-data-9f3a"
	const owner = "user:id-admin"
	const tokenID = "SENTINEL-token-id-51c2"
	asToken := jobs.WithRequest(context.Background(), &jobs.Request{TokenID: tokenID})
	kinds := []string{
		"pull", "stack_deploy", "stack_remove", "stack_stop", "stack_start", "service_write", updates.JobKind, vulnscan.JobKind,
		janitor.JobKind, ingressdeploy.JobKindEnable, ingressdeploy.JobKindEnsure, ingresscert.JobKind,
	}
	wantTop := []string{"createdAt", "envId", "finishedAt", "id", "items", "kind", "state"}
	wantItem := []string{"code", "count", "current", "detail", "done", "id", "kind", "label", "message", "parent", "result", "state", "total", "unit"}
	for _, kind := range kinds {
		id := startFinishedJobFor(asToken, t, f, jobs.Spec{Kind: kind, EnvID: e.ID, Owner: owner, Meta: map[string]string{"request": sentinel, "hostname": sentinel}},
			map[string]string{"digest": "sha256:abc"})
		if job, ok := f.jobHub.Get(id); !ok || job.TokenID != tokenID {
			t.Fatalf("%s: the hub's job names the token %q, want the one that started it", kind, job.TokenID)
		}
		rec := f.call(t, authReq{method: http.MethodGet, path: "/api/jobs/" + id, cookie: f.cookie, csrf: f.csrf})
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s, want 200", kind, rec.Code, rec.Body)
		}
		body := rec.Body.String()
		for _, bad := range []string{sentinel, `"meta"`, `"owner"`, owner, `"tokenId"`, tokenID, `"output"`, `"subs"`} {
			if strings.Contains(body, bad) {
				t.Errorf("%s: the body holds %q: %s", kind, bad, body)
			}
		}
		if got := jsonObjectKeys(t, rec.Body.Bytes()); !slices.Equal(got, wantTop) {
			t.Errorf("%s: top-level keys = %v, want %v", kind, got, wantTop)
		}
		var parsed struct {
			Items []json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil || len(parsed.Items) != 1 {
			t.Fatalf("%s: items = %s (%v)", kind, rec.Body, err)
		}
		if got := jsonObjectKeys(t, parsed.Items[0]); !slices.Equal(got, wantItem) {
			t.Errorf("%s: item keys = %v, want %v", kind, got, wantItem)
		}
	}
}

// Only the person who started a service change sees its problem and result body (D-27, D-33): an Operator and a Viewer of the
// environment who did not start it read the item result's serviceId and nothing else.
func TestJobBodyScrubsServiceResultsForOthers(t *testing.T) {
	t.Parallel()
	f, e := stackEnv(t, nil)
	starter := f.caller(t, e, "starter-1", "operator")
	operator := f.caller(t, e, "operator-2", "operator")
	viewer := f.caller(t, e, "viewer-1", "viewer")
	id := startFinishedJob(t, f, jobs.Spec{Kind: "service_write", EnvID: e.ID, Owner: "user:id-starter-1"},
		map[string]string{"problem": `{"status":409}`, "body": `{"id":"svc-1"}`, "serviceId": "svc-1"})
	results := func(c *roleCaller) map[string]string {
		t.Helper()
		rec := f.call(t, authReq{method: http.MethodGet, path: "/api/jobs/" + id, cookie: c.cookie, csrf: c.csrf})
		if rec.Code != http.StatusOK {
			t.Fatalf("read: %d %s, want 200", rec.Code, rec.Body)
		}
		var b struct {
			Items []struct {
				Result map[string]string `json:"result"`
			} `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil || len(b.Items) != 1 {
			t.Fatalf("body = %s (%v)", rec.Body, err)
		}
		return b.Items[0].Result
	}
	if got := results(starter); len(got) != 3 || got["problem"] == "" || got["body"] == "" || got["serviceId"] != "svc-1" {
		t.Errorf("the starter reads %v, want problem, body and serviceId", got)
	}
	for name, c := range map[string]*roleCaller{"an Operator": operator, "a Viewer": viewer} {
		if got := results(c); len(got) != 1 || got["serviceId"] != "svc-1" {
			t.Errorf("%s who did not start it reads %v, want serviceId only", name, got)
		}
	}
}

// A Viewer of the environment reads a deploy that an Operator's token started (D-31, over HTTP); a user with no role there
// gets the 404 of a job that does not exist.
func TestJobRouteShowsAJobToEveryReaderOfItsEnvironment(t *testing.T) {
	t.Parallel()
	f, e := stackEnv(t, nil)
	stackID, version := deployableStack(t, f, e)
	f.addEnvUser(t, "operator-1", e.ID, "operator")
	f.addEnvUser(t, "viewer-1", e.ID, "viewer")
	f.addUser(t, "nobody-1", false)
	_, write := mintModeToken(t, f.authFixture, "operator-1", "write")
	_, viewerRead := mintModeToken(t, f.authFixture, "viewer-1", "read")
	_, nobodyRead := mintModeToken(t, f.authFixture, "nobody-1", "read")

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

	rec = getJobAs(t, f, viewerRead, started.JobID)
	var got jobAnswerBody
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil || got.Kind != "stack_deploy" {
		t.Fatalf("a Viewer's read token: %d %s, want 200 with kind stack_deploy", rec.Code, rec.Body)
	}
	rec = getJobAs(t, f, nobodyRead, started.JobID)
	if rec.Code != http.StatusNotFound || problemType(t, rec) != "job_not_found" {
		t.Fatalf("a user with no role: %d %s, want 404 job_not_found", rec.Code, rec.Body)
	}
	if _, err := f.jobHub.Wait(testsupport.Context(t), started.JobID); err != nil {
		t.Fatal(err)
	}
}

// Every job the caller may not read answers one 404 whose body cannot tell the reasons apart, and every answer, huma's own 422
// included, carries Cache-Control: no-store once (D-08, D-11, T-43-05).
func TestJobRouteAnswersTheSame404ForEveryHiddenJob(t *testing.T) {
	t.Parallel()
	f, e := stackEnv(t, nil)
	f.addEnvUser(t, "operator-1", e.ID, "operator")
	f.addUser(t, "nobody-1", false)
	_, operatorRead := mintModeToken(t, f.authFixture, "operator-1", "read")
	_, nobodyRead := mintModeToken(t, f.authFixture, "nobody-1", "read")
	_, listedSecret, err := f.access.CreateToken(context.Background(), tokenActor("operator-1"), "id-operator-1",
		access.CreateTokenInput{Name: "listed", Mode: "read", EnvScope: "listed", EnvIDs: []string{e.ID}})
	if err != nil {
		t.Fatalf("create a listed token: %v", err)
	}

	otherUsers := startFinishedJob(t, f, jobs.Spec{Kind: "pull", EnvID: e.ID, Owner: "user:id-operator-1"}, nil)
	wholeInstance := startFinishedJob(t, f, jobs.Spec{Kind: "acme", EnvID: e.ID, Owner: "user:id-operator-1"}, nil)
	elsewhere := startFinishedJob(t, f, jobs.Spec{Kind: "pull", EnvID: "env-elsewhere", Owner: "user:id-operator-1"}, nil)

	cases := []struct{ name, secret, id string }{
		{"an ID the hub never held", operatorRead, "00000000-0000-7000-8000-000000000000"},
		{"another user's job read by a user with no role", nobodyRead, otherUsers},
		{"a job of the whole instance read with a token, although it names an environment", operatorRead, wholeInstance},
		{"a token narrowed away from the job's environment", listedSecret, elsewhere},
	}
	var first []byte
	for _, tc := range cases {
		rec := getJobAs(t, f, tc.secret, tc.id)
		if rec.Code != http.StatusNotFound || problemType(t, rec) != "job_not_found" {
			t.Errorf("%s: %d %s, want 404 job_not_found", tc.name, rec.Code, rec.Body)
			continue
		}
		if cc := rec.Header().Values("Cache-Control"); len(cc) != 1 || cc[0] != "no-store" {
			t.Errorf("%s: Cache-Control = %v, want one no-store", tc.name, cc)
		}
		var m map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		delete(m, "instance")
		norm, _ := json.Marshal(m)
		if first == nil {
			first = norm
		} else if string(norm) != string(first) {
			t.Errorf("%s: body %s differs from %s", tc.name, norm, first)
		}
	}

	rec := getJobAs(t, f, operatorRead, strings.Repeat("a", 65))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("a 65 character jobId: %d %s, want 422", rec.Code, rec.Body)
	}
	if cc := rec.Header().Values("Cache-Control"); len(cc) != 1 || cc[0] != "no-store" {
		t.Errorf("the 422's Cache-Control = %v, want one no-store", cc)
	}
}

// fakeRecord is a record of jobs the hub no longer holds: its jobs by ID, or the error every read answers.
type fakeRecord struct {
	jobs map[string]jobs.Job
	err  error
}

func (r fakeRecord) Get(_ context.Context, id string) (jobs.Job, bool, error) {
	if r.err != nil {
		return jobs.Job{}, false, r.err
	}
	job, ok := r.jobs[id]
	return job, ok, nil
}

// A record that cannot be read says nothing about the job, so the answer is 503 with a Retry-After and never the 404 that
// tells a script its job is gone. A job the hub holds does not need the record.
func TestJobRouteAnswers503WhenTheRecordCannotBeRead(t *testing.T) {
	t.Parallel()
	f, e := stackEnvTuned(t, func(f *envFix) { f.jobRecord = fakeRecord{err: errors.New("database is locked")} })
	_, secret := mintModeToken(t, f.authFixture, "admin", "read")

	rec := getJobAs(t, f, secret, "00000000-0000-7000-8000-000000000000")
	if rec.Code != http.StatusServiceUnavailable || problemType(t, rec) != "jobs_unavailable" || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("a record that fails: %d %s, want 503 jobs_unavailable with a Retry-After", rec.Code, rec.Body)
	}
	held := startFinishedJob(t, f, jobs.Spec{Kind: "pull", EnvID: e.ID, Owner: "user:id-admin"}, nil)
	if rec := getJobAs(t, f, secret, held); rec.Code != http.StatusOK {
		t.Fatalf("a job the hub holds: %d %s, want 200", rec.Code, rec.Body)
	}
}

// The unified route answers for a job of an earlier run of the server from the record; the per-kind status routes are the
// hub's alone and answer 404 for it, as they did before there was a record (D-10).
func TestJobOfAnEarlierRunIsNotServedByThePerKindRoutes(t *testing.T) {
	t.Parallel()
	// Each route's own code proves that the route was reached and refused the job, and not that there is no such route.
	routes := []struct{ kind, path, code string }{
		{"pull", "/api/pulls/", "pull_not_found"},
		{"service_write", "/api/env/{env}/service-jobs/", "service_job_not_found"},
		{updates.JobKind, "/api/env/{env}/update-jobs/", "update_job_not_found"},
		{vulnscan.JobKind, "/api/env/{env}/vulns/scan/jobs/", "vuln_scan_job_not_found"},
	}
	record := fakeRecord{jobs: map[string]jobs.Job{}}
	heads := newScriptedHeads(map[string]headAnswer{"team/web": {digest: updDigest('b')}})
	f, e := updateEnvTuned(t, heads, func(f *envFix) {
		f.jobRecord = record
		f.jobHub = jobs.New(jobs.Options{})
		t.Cleanup(f.jobHub.Close)
		f.vulnscan = &api.VulnScanDeps{Jobs: f.jobHub}
	}, nil, plainService("web", 'a'))
	_, secret := mintModeToken(t, f.authFixture, "admin", "read")
	for _, r := range routes {
		id := "earlier-" + r.kind
		record.jobs[id] = jobs.Job{
			ID: id, Kind: r.kind, EnvID: e.ID, Owner: "user:id-admin", State: jobs.JobDone,
			CreatedAt: f.clk.t, FinishedAt: f.clk.t, Items: []jobs.Item{},
		}
		if rec := getJobAs(t, f, secret, id); rec.Code != http.StatusOK {
			t.Errorf("%s on the unified route: %d %s, want 200", r.kind, rec.Code, rec.Body)
		}
		path := strings.Replace(r.path, "{env}", e.ID, 1) + id
		rec := f.call(t, authReq{method: http.MethodGet, path: path, cookie: f.cookie, csrf: f.csrf})
		if rec.Code != http.StatusNotFound || problemType(t, rec) != r.code {
			t.Errorf("%s: GET %s = %d %s, want 404 %s", r.kind, path, rec.Code, rec.Body, r.code)
		}
	}
	// A wait on an ended job answers at once, from the record too.
	rec := f.bearerDo(t, secret, http.MethodGet, "/api/jobs/earlier-pull?wait=true", "")
	if rec.Code != http.StatusOK || f.jobWaits.Held() != 0 {
		t.Errorf("a wait on a recorded job: %d %s with %d waits held, want 200 and none", rec.Code, rec.Body, f.jobWaits.Held())
	}
}

// A finished job is kept for 10 minutes, then it is the same 404 as a job that never was (JOB-04).
func TestJobExpires(t *testing.T) {
	t.Parallel()
	f, e := stackEnvTuned(t, func(f *envFix) {
		f.jobHub = jobs.New(jobs.Options{Now: f.clk.now})
		t.Cleanup(f.jobHub.Close)
	})
	_, secret := mintModeToken(t, f.authFixture, "admin", "read")
	id := startFinishedJob(t, f, jobs.Spec{Kind: "pull", EnvID: e.ID, Owner: "user:id-admin"}, nil)

	if rec := getJobAs(t, f, secret, id); rec.Code != http.StatusOK {
		t.Fatalf("a finished job: %d %s, want 200", rec.Code, rec.Body)
	}
	f.clk.t = f.clk.t.Add(10*time.Minute + time.Second)
	rec := getJobAs(t, f, secret, id)
	if rec.Code != http.StatusNotFound || problemType(t, rec) != "job_not_found" {
		t.Fatalf("a job finished 10 minutes and a second ago: %d %s, want 404 job_not_found", rec.Code, rec.Body)
	}
}
