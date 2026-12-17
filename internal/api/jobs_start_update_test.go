// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"net/http"
	"testing"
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
