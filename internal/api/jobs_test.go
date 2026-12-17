// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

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
