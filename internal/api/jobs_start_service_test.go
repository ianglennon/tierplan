// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/stackops/stackopstest"
	"github.com/ianglennon/tierplan/proto/testsupport"
)

// The status link on the service write routes and the ingress start routes (Phase 43, JOB-01, D-03, D-25,
// D-26): a service write links its status only in the answer that started a job.

// assertNoLink requires an answer that started no job to carry no status link: no Location, no
// Retry-After and no statusUrl key.
func assertNoLink(t *testing.T, h http.Header, body []byte) {
	t.Helper()
	if _, ok := h["Location"]; ok {
		t.Errorf("Location = %q, want none when no job started", h.Get("Location"))
	}
	if _, ok := h["Retry-After"]; ok {
		t.Errorf("Retry-After = %q, want none when no job started", h.Get("Retry-After"))
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(body, &keys); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	if _, ok := keys["statusUrl"]; ok {
		t.Errorf("answer %s carries statusUrl, want none when no job started", body)
	}
}

// An Operator's checked service apply answers 202 with its status link, and the starter follows the link
// to the finished job (tracer).
func TestJobStartServiceApplyLinksTheStatus(t *testing.T) {
	t.Parallel()
	gate := stackopstest.NewFakeScanGate()
	f, e := gatedServiceEnv(t, gate, editableService(nil))
	op := f.caller(t, e, "operator-1", "operator")
	_, body := op.maskedSpec("svc-api", func(spec map[string]any) {
		containerSpecOf(spec)["Image"] = "localhost:5000/app/api:2"
	})

	rec := op.apply("svc-api", body)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("apply: %d %s, want 202", rec.Code, rec.Body)
	}
	id := startedJobID(t, rec)
	assertLinked(t, rec, id)

	var link struct {
		StatusURL string `json:"statusUrl"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &link); err != nil {
		t.Fatal(err)
	}
	if _, err := f.jobHub.Wait(testsupport.Context(t), id); err != nil {
		t.Fatal(err)
	}
	got := f.call(t, authReq{method: http.MethodGet, path: link.StatusURL, cookie: op.cookie, csrf: op.csrf})
	if got.Code != http.StatusOK {
		t.Fatalf("GET %s as the starter: %d %s, want 200", link.StatusURL, got.Code, got.Body)
	}
	var job jobAnswerBody
	if err := json.Unmarshal(got.Body.Bytes(), &job); err != nil {
		t.Fatalf("decode %s: %v", got.Body, err)
	}
	if job.ID != id || job.Kind != "service_write" || job.State != jobs.JobDone {
		t.Errorf("the status link answered %+v, want job %s of kind service_write, done", job, id)
	}
}

// An apply that keeps the image answers synchronously, with no job, so no link: no Location, no
// Retry-After and no statusUrl key (D-25, T-43-16).
func TestJobStartServiceApplyWithoutAJobHasNoLink(t *testing.T) {
	t.Parallel()
	gate := stackopstest.NewFakeScanGate()
	f, e := gatedServiceEnv(t, gate, editableService(nil))
	op := f.caller(t, e, "operator-1", "operator")
	_, body := op.maskedSpec("svc-api", func(spec map[string]any) {
		containerSpecOf(spec)["Env"] = []any{"DB=<hidden>", "LEVEL=debug"}
	})

	rec := op.apply("svc-api", body)
	wantSyncApply(t, f, gate, rec)
	assertNoLink(t, rec.Header(), rec.Body.Bytes())
}

// A service write refused at the owner's cap answers 429 too_many_deploys with Retry-After and no link
// (D-26).
func TestJobCapRetryAfterOnServiceJobs(t *testing.T) {
	t.Parallel()
	gate := stackopstest.NewFakeScanGate()
	f, e := gatedServiceEnv(t, gate, editableService(nil))
	op := f.caller(t, e, "operator-1", "operator")
	fillOwnersCap(t, f.jobHub, e.ID, "user:id-operator-1")
	_, body := op.maskedSpec("svc-api", func(spec map[string]any) {
		containerSpecOf(spec)["Image"] = "localhost:5000/app/api:2"
	})

	assertRefusedAtCap(t, op.apply("svc-api", body), "too_many_deploys")
}
