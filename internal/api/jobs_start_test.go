// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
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
