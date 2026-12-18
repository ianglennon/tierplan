// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/stackops"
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

// A checked service create answers 202 with its status link; one that is not checked answers 201 with no
// job and so no link (D-25, T-43-16).
func TestJobStartServiceCreateLinksTheStatus(t *testing.T) {
	t.Parallel()
	t.Run("checked", func(t *testing.T) {
		t.Parallel()
		gate := stackopstest.NewFakeScanGate()
		f, e := gatedServiceEnv(t, gate, editableService(nil))
		admin := f.caller(t, e, "envadmin-1", "admin")

		rec := admin.create(chatBody(t, nil, nil))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("create: %d %s, want 202", rec.Code, rec.Body)
		}
		id := startedJobID(t, rec)
		assertLinked(t, rec, id)
		if _, err := f.jobHub.Wait(testsupport.Context(t), id); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("not checked", func(t *testing.T) {
		t.Parallel()
		gate := stackopstest.NewFakeScanGate()
		gate.PolicyAnswer = stackops.GatePolicy{Gated: false, Skip: stackops.SkipAgentNeeded}
		f, e := gatedServiceEnv(t, gate, editableService(nil))
		admin := f.caller(t, e, "envadmin-1", "admin")

		rec := admin.create(chatBody(t, nil, nil))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create: %d %s, want 201", rec.Code, rec.Body)
		}
		assertNoLink(t, rec.Header(), rec.Body.Bytes())
	})
}

// createService's hand-added 202 response documents Location and Retry-After beside Cache-Control, and its
// body schema has statusUrl.
func TestJobStartServiceCreateDocumentsTheLink(t *testing.T) {
	t.Parallel()
	r := httpx.New(httpx.Options{})
	api.RegisterServices(r, api.ServicesDeps{})
	doc := r.API().OpenAPI()
	item := doc.Paths["/api/env/{envId}/services"]
	if item == nil || item.Post == nil {
		t.Fatal("POST /api/env/{envId}/services is not in the OpenAPI document")
	}
	resp := item.Post.Responses["202"]
	if resp == nil {
		t.Fatal("createService has no 202 response")
	}
	for _, h := range []string{"Location", "Retry-After", "Cache-Control"} {
		if resp.Headers[h] == nil {
			t.Errorf("the 202 response lacks the %s header: %v", h, resp.Headers)
		}
	}
	schema := resp.Content["application/json"].Schema
	if schema == nil {
		t.Fatal("the 202 response has no body schema")
	}
	if schema.Ref != "" {
		name := schema.Ref[strings.LastIndex(schema.Ref, "/")+1:]
		schema = doc.Components.Schemas.Map()[name]
		if schema == nil {
			t.Fatalf("the 202 body schema %s is not in the components", name)
		}
	}
	if schema.Properties["statusUrl"] == nil {
		t.Errorf("the 202 body schema has no statusUrl: %v", schema.Properties)
	}
}

// linkedIngressStart requires an ingress start answer to be a 202 that carries its status link, then waits
// for its job so the next step starts from a settled swarm. The ingress jobs run on their own hub in the
// fixture, so the link is asserted and not followed (the server's one hub is covered by 43-02).
func linkedIngressStart(t *testing.T, hub *jobs.Hub, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusAccepted {
		t.Fatalf("start: %d %s, want 202", rec.Code, rec.Body)
	}
	id := startedJobID(t, rec)
	assertLinked(t, rec, id)
	if _, err := hub.Wait(testsupport.Context(t), id); err != nil {
		t.Fatalf("wait for the job: %v", err)
	}
}

// Every ingress start answer carries the status link (D-03): the enable, the disable, the self route's
// switch-on and switch-off, and the virtual IP's enable, change and disable.
func TestJobStartIngressLinksTheStatus(t *testing.T) {
	t.Parallel()

	t.Run("enableIngress", func(t *testing.T) {
		t.Parallel()
		f := newDeployFix(t, false)
		linkedIngressStart(t, f.hub, f.credCall(t, f.adminA, http.MethodPost, "/api/env/"+f.envA+"/ingress/enable", `{}`))
	})

	t.Run("disableIngress", func(t *testing.T) {
		t.Parallel()
		f := newDeployFix(t, false)
		f.enableThroughTheRoute(t)
		linkedIngressStart(t, f.hub, f.credCall(t, f.adminA, http.MethodPost, "/api/env/"+f.envA+"/ingress/disable", ``))
	})

	t.Run("enableIngressSelfRoute", func(t *testing.T) {
		t.Parallel()
		f := newSelfRouteFix(t, nil)
		linkedIngressStart(t, f.hub, f.credCall(t, f.admin, http.MethodPost, f.selfPath(""), selfRouteHostBody))
	})

	t.Run("disableIngressSelfRoute", func(t *testing.T) {
		t.Parallel()
		f := newSelfRouteFix(t, nil)
		f.claim(t)
		linkedIngressStart(t, f.hub, f.credCall(t, f.admin, http.MethodDelete, f.selfPath(""), ""))
	})

	t.Run("enableIngressVIP", func(t *testing.T) {
		t.Parallel()
		v := newVIPWriteFix(t, nil)
		base := "/api/env/" + v.envA + "/ingress/vip"
		linkedIngressStart(t, v.hub, v.credCall(t, v.adminA, http.MethodPost, base, vipBody(vipWriteAddress)))
	})

	t.Run("changeIngressVIP", func(t *testing.T) {
		t.Parallel()
		v := newVIPWriteFix(t, nil)
		base := "/api/env/" + v.envA + "/ingress/vip"
		if job := v.startAndWait(t, http.MethodPost, base, vipBody(vipWriteAddress)); job.State != jobs.JobDone {
			t.Fatalf("enable job = %+v, want done", job)
		}
		linkedIngressStart(t, v.hub, v.credCall(t, v.adminA, http.MethodPut, base, vipBody("10.9.0.60/24")))
	})

	t.Run("disableIngressVIP", func(t *testing.T) {
		t.Parallel()
		v := newVIPWriteFix(t, nil)
		base := "/api/env/" + v.envA + "/ingress/vip"
		if job := v.startAndWait(t, http.MethodPost, base, vipBody(vipWriteAddress)); job.State != jobs.JobDone {
			t.Fatalf("enable job = %+v, want done", job)
		}
		linkedIngressStart(t, v.hub, v.credCall(t, v.adminA, http.MethodDelete, base, ""))
	})
}
