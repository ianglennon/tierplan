// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/ianglennon/tierplan/internal/api"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/jobs"
)

// The seven ingress operations that start a job answer a caller who already has the most jobs running with the
// 429 and Retry-After every other start route gives, and their reference text says so.

// ingressStartOperations are the operations that start an ingress job. The previews start none.
var ingressStartOperations = []string{
	"enableIngress", "disableIngress",
	"enableIngressSelfRoute", "disableIngressSelfRoute",
	"enableIngressVIP", "changeIngressVIP", "disableIngressVIP",
}

// ingressPreviewOperations start no job and carry no note.
var ingressPreviewOperations = []string{
	"previewIngressEnable", "previewIngressDisable",
	"previewIngressSelfRoute", "previewIngressSelfRouteOff",
	"previewIngressVIP", "previewIngressVIPDisable",
}

// jobCapSentence is what the seven descriptions say, written out here from the constant the hub's cap is
// built from, not taken from the code under test.
func jobCapSentence() string {
	return fmt.Sprintf("429 too_many_deploys, with Retry-After, when you already have %d jobs running; wait for one of them to finish and try again.", jobs.DefaultMaxRunningPerUser)
}

// ingressDescriptions is the description of every ingress operation the three registrations add, by operation ID.
func ingressDescriptions(t *testing.T) map[string]string {
	t.Helper()
	r := httpx.New(httpx.Options{})
	api.RegisterIngressDeploy(r, api.IngressDeployDeps{})
	api.RegisterIngressSelfRoute(r, api.IngressDeployDeps{})
	api.RegisterIngressVIP(r, api.IngressDeployDeps{})
	out := map[string]string{}
	for _, item := range r.API().OpenAPI().Paths {
		if item.Get != nil {
			out[item.Get.OperationID] = item.Get.Description
		}
		if item.Post != nil {
			out[item.Post.OperationID] = item.Post.Description
		}
		if item.Put != nil {
			out[item.Put.OperationID] = item.Put.Description
		}
		if item.Delete != nil {
			out[item.Delete.OperationID] = item.Delete.Description
		}
	}
	return out
}

func TestIngressStartRoutesSayWhatTheJobCapAnswers(t *testing.T) {
	t.Parallel()

	// refused fills the owner's cap, makes the call and requires the 429, with no operation lock left behind.
	refused := func(t *testing.T, f *deployFix, cred credentialUser, owner, method, path, body string) {
		t.Helper()
		fillOwnersCap(t, f.hub, f.envA, owner)
		rec := f.credCall(t, cred, method, "/api/env/"+f.envA+"/ingress"+path, body)
		assertRefusedAtCap(t, rec, "too_many_deploys")
		if _, detail := deployProblem(t, rec.Body.Bytes()); detail != "You already have 5 jobs running. Wait for one to finish." {
			t.Errorf("detail = %q", detail)
		}
		if h, held := f.stackLocks.Held(f.envA); held {
			t.Errorf("the refused start left the environment locked: %+v", h)
		}
	}
	const envAdmin, instanceAdmin = "user:id-ing-admin-a", "user:id-admin"

	t.Run("enableIngress", func(t *testing.T) {
		t.Parallel()
		f := newDeployFix(t, false)
		refused(t, f, f.adminA, envAdmin, http.MethodPost, "/enable", `{}`)
	})
	t.Run("disableIngress", func(t *testing.T) {
		t.Parallel()
		f := newVIPWriteFix(t, nil)
		refused(t, f.deployFix, f.adminA, envAdmin, http.MethodPost, "/disable", "")
	})
	t.Run("enableIngressSelfRoute", func(t *testing.T) {
		t.Parallel()
		f := newSelfRouteFix(t, nil)
		refused(t, f.deployFix, f.admin, instanceAdmin, http.MethodPost, "/self", selfRouteHostBody)
	})
	t.Run("disableIngressSelfRoute", func(t *testing.T) {
		t.Parallel()
		f := newSelfRouteFix(t, nil)
		f.claim(t)
		refused(t, f.deployFix, f.admin, instanceAdmin, http.MethodDelete, "/self", "")
	})
	t.Run("enableIngressVIP", func(t *testing.T) {
		t.Parallel()
		f := newVIPWriteFix(t, nil)
		refused(t, f.deployFix, f.adminA, envAdmin, http.MethodPost, "/vip", vipBody(vipWriteAddress))
	})
	for _, c := range []struct{ op, method, body string }{
		{"changeIngressVIP", http.MethodPut, vipBody("10.9.0.60/24")},
		{"disableIngressVIP", http.MethodDelete, ""},
	} {
		t.Run(c.op, func(t *testing.T) {
			t.Parallel()
			f := newVIPWriteFix(t, nil)
			if job := f.startAndWait(t, http.MethodPost, "/api/env/"+f.envA+"/ingress/vip", vipBody(vipWriteAddress)); job.State != jobs.JobDone {
				t.Fatalf("enable job = %+v, want done", job)
			}
			refused(t, f.deployFix, f.adminA, envAdmin, c.method, "/vip", c.body)
		})
	}

	t.Run("the seven operations say so and the previews do not", func(t *testing.T) {
		t.Parallel()
		descs := ingressDescriptions(t)
		want := jobCapSentence()
		for _, id := range ingressStartOperations {
			d, ok := descs[id]
			if !ok {
				t.Errorf("%s is not in the document", id)
				continue
			}
			if !strings.Contains(d, want) {
				t.Errorf("%s does not hold the sentence %q", id, want)
			}
			if strings.Count(d, "too_many_deploys") != 1 {
				t.Errorf("%s does not hold the sentence exactly once", id)
			}
		}
		for _, id := range ingressPreviewOperations {
			d, ok := descs[id]
			if !ok {
				t.Errorf("%s is not in the document", id)
				continue
			}
			if strings.Contains(d, "too_many_deploys") {
				t.Errorf("%s starts no job and must not carry the note", id)
			}
		}
	})
}
