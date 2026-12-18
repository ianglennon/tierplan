// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/ianglennon/tierplan/internal/jobs"
)

// The status link on the image update route (Phase 43, JOB-01, D-03, D-20): POST /api/env/{envId}/updates/run
// answers 202 with the job's link, where it answered 200 before.

// A write token's image update answers 202 with its status link, and the token follows the link to the
// finished update (tracer, JOB-01 success criterion 1).
func TestJobStartImageUpdateLinksTheStatus(t *testing.T) {
	t.Parallel()
	heads := newScriptedHeads(map[string]headAnswer{"team/web": {digest: updDigest('b')}})
	f, e := updateEnvOf(t, heads, nil, plainService("web", 'a'))
	if rec := f.checkNow(t, e); rec.code != http.StatusOK {
		t.Fatalf("check now: %d %s", rec.code, rec.body)
	}
	f.addEnvUser(t, "operator-1", e.ID, "operator")
	_, write := mintModeToken(t, f.authFixture, "operator-1", "write")

	rec := f.bearerDo(t, write, http.MethodPost, "/api/env/"+e.ID+"/updates/run", updateRunBody("web", map[string]string{"web": updDigest('b')}))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("update with a write token: %d %s, want 202", rec.Code, rec.Body)
	}
	id := startedJobID(t, rec)
	assertLinked(t, rec, id)
	f.awaitUpdate(t, id)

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
	if job.ID != id || job.Kind != "image_update" || job.State != "done" {
		t.Errorf("the status link answered %+v, want job %s of kind image_update in state done", job, id)
	}
}

// An update of a service of a managed stack answers with the stack deploy's job, linked to its status, and the
// link answers 200 with kind stack_deploy; stackId stays in the body.
func TestJobStartStackImageUpdateLinksTheDeploy(t *testing.T) {
	t.Parallel()
	s := newShop(t, "web", "api")
	s.move(t, "web", 'b')

	rec := s.operator.do(http.MethodPost, "updates/run", stackRunBody("service", "shop_web", map[string]string{"shop_web": updDigest('b')}))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("update a service of a stack: %d %s, want 202", rec.Code, rec.Body)
	}
	id := startedJobID(t, rec)
	assertLinked(t, rec, id)
	var body struct {
		StatusURL string `json:"statusUrl"`
		StackID   string `json:"stackId"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.StackID != s.st.ID {
		t.Errorf("stackId = %q, want %q", body.StackID, s.st.ID)
	}
	s.f.awaitDeploy(t, id)

	op := s.operator
	got := s.f.call(t, authReq{method: http.MethodGet, path: body.StatusURL, cookie: op.cookie, csrf: op.csrf})
	if got.Code != http.StatusOK {
		t.Fatalf("GET %s as the starter: %d %s, want 200", body.StatusURL, got.Code, got.Body)
	}
	var job jobAnswerBody
	if err := json.Unmarshal(got.Body.Bytes(), &job); err != nil {
		t.Fatalf("decode %s: %v", got.Body, err)
	}
	if job.ID != id || job.Kind != "stack_deploy" {
		t.Errorf("the status link answered %+v, want job %s of kind stack_deploy", job, id)
	}
}

// An update refused at the owner's cap answers 429 too_many_deploys with Retry-After: 2 and no Location.
func TestJobCapRetryAfterOnImageUpdates(t *testing.T) {
	t.Parallel()
	heads := newScriptedHeads(map[string]headAnswer{"team/web": {digest: updDigest('b')}})
	f, e := updateEnvOf(t, heads, nil, plainService("web", 'a'))
	if rec := f.checkNow(t, e); rec.code != http.StatusOK {
		t.Fatalf("check now: %d %s", rec.code, rec.body)
	}
	f.addEnvUser(t, "operator-1", e.ID, "operator")
	_, write := mintModeToken(t, f.authFixture, "operator-1", "write")

	owner := "user:id-operator-1"
	var running []string
	for range 5 {
		job, err := f.jobHub.Start(jobs.Spec{Kind: "pull", EnvID: e.ID, Owner: owner}, func(ctx context.Context, _ *jobs.Reporter) { <-ctx.Done() })
		if err != nil {
			t.Fatalf("starting a job to fill the cap: %v", err)
		}
		running = append(running, job.ID)
	}
	t.Cleanup(func() {
		for _, id := range running {
			_ = f.jobHub.Cancel(id)
		}
	})

	rec := f.bearerDo(t, write, http.MethodPost, "/api/env/"+e.ID+"/updates/run", updateRunBody("web", map[string]string{"web": updDigest('b')}))
	if rec.Code != http.StatusTooManyRequests || problemType(t, rec) != "too_many_deploys" {
		t.Fatalf("update at the cap: %d %s, want 429 too_many_deploys", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Errorf("Retry-After = %q, want 2", got)
	}
	if _, ok := rec.Header()["Location"]; ok {
		t.Errorf("Location = %q, want none on a refused start", rec.Header().Get("Location"))
	}
}

// The status link on the fleet update route (Phase 43, JOB-01, D-20, D-22): POST /api/fleet/updates/run answers
// 202 when it started at least one job and 200 when it started none, each job with its own statusUrl and no Location.

// A write token's fleet update answers 202 with a status link for each job and no Location, a skipped workload
// has no link, and the token follows a job's link to the finished update. The answer is the real FleetBulkRunBody,
// Jobs beside Skipped, so it also runs through the 43-03 hook's selection of the job slice.
func TestJobStartFleetUpdatesLinkEveryJob(t *testing.T) {
	t.Parallel()
	heads := newScriptedHeads(map[string]headAnswer{"team/web": {digest: updDigest('b')}, "team/fresh": {digest: updDigest('b')}})
	f, e := bulkSwarm(t, heads, nil, plainService("web", 'a'), plainService("fresh", 'b'))
	f.addEnvUser(t, "operator-1", e.ID, "operator")
	_, write := mintModeToken(t, f.authFixture, "operator-1", "write")

	rec := f.bearerDo(t, write, http.MethodPost, "/api/fleet/updates/run", bulkBody(bulkItem(e.ID, "service", "web", nil), bulkItem(e.ID, "service", "fresh", nil)))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("fleet update with a write token: %d %s, want 202", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Errorf("Retry-After = %q, want 2", got)
	}
	if got := rec.Header().Get("Location"); got != "" {
		t.Errorf("Location = %q, want none: several jobs have no single status URL (D-22)", got)
	}
	var body struct {
		Jobs []struct {
			EnvID     string `json:"envId"`
			JobID     string `json:"jobId"`
			StatusURL string `json:"statusUrl"`
		} `json:"jobs"`
		Skipped []map[string]any `json:"skipped"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %s: %v", rec.Body, err)
	}
	if len(body.Jobs) == 0 || len(body.Skipped) == 0 {
		t.Fatalf("answer = %s, want at least one job and one skipped entry", rec.Body)
	}
	for _, j := range body.Jobs {
		if j.StatusURL != "/api/jobs/"+j.JobID {
			t.Errorf("job %s statusUrl = %q, want /api/jobs/%s", j.JobID, j.StatusURL, j.JobID)
		}
	}
	for _, s := range body.Skipped {
		if _, has := s["statusUrl"]; has {
			t.Errorf("skipped entry %v has a statusUrl, want none", s)
		}
	}

	f.awaitUpdate(t, body.Jobs[0].JobID)
	got := f.bearerDo(t, write, http.MethodGet, body.Jobs[0].StatusURL, "")
	if got.Code != http.StatusOK {
		t.Fatalf("GET %s with the same token: %d %s, want 200", body.Jobs[0].StatusURL, got.Code, got.Body)
	}
	var job jobAnswerBody
	if err := json.Unmarshal(got.Body.Bytes(), &job); err != nil {
		t.Fatalf("decode %s: %v", got.Body, err)
	}
	if job.ID != body.Jobs[0].JobID || job.State != "done" {
		t.Errorf("the status link answered %+v, want job %s in state done", job, body.Jobs[0].JobID)
	}
}

// A fleet update that starts no job answers 200 with an empty jobs list and no Retry-After.
func TestJobStartFleetUpdatesWithNothingStartedIs200(t *testing.T) {
	t.Parallel()
	heads := newScriptedHeads(map[string]headAnswer{"team/web": {digest: updDigest('b')}})
	f, e := bulkSwarm(t, heads, nil, plainService("web", 'a'))
	f.addEnvUser(t, "viewer-1", e.ID, "viewer")
	_, write := mintModeToken(t, f.authFixture, "viewer-1", "write")

	rec := f.bearerDo(t, write, http.MethodPost, "/api/fleet/updates/run", bulkBody(bulkItem(e.ID, "service", "web", nil)))
	if rec.Code != http.StatusOK {
		t.Fatalf("fleet update by a viewer: %d %s, want 200", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Retry-After"); got != "" {
		t.Errorf("Retry-After = %q, want none", got)
	}
	var body struct {
		Jobs    []json.RawMessage `json:"jobs"`
		Skipped []bulkSkipped     `json:"skipped"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %s: %v", rec.Body, err)
	}
	if len(body.Jobs) != 0 || len(body.Skipped) != 1 || body.Skipped[0].Reason != "no_permission" {
		t.Errorf("answer = %s, want no job and web skipped no_permission", rec.Body)
	}
}
