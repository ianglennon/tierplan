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

// The seven ingress operations that start a job answer a caller who already has the most jobs running with a
// 500 that has no code, not with the 429 every other start route gives (Phase 43 D-30 left it; the job API is
// not changed in Phase 45). Their own reference text says so (D-18). This test holds the text to the
// behaviour: it needs the route to answer 500 at the cap, so the sentence has to go when the answer is fixed.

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
	return fmt.Sprintf("When you already have %d jobs running, the answer is 500 with no code, not 429; wait for one of them to finish and try again.", jobs.DefaultMaxRunningPerUser)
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

	t.Run("the route answers 500 at the cap", func(t *testing.T) {
		t.Parallel()
		f := newDeployFix(t, false)
		fillOwnersCap(t, f.hub, f.envA, "user:id-ing-admin-a")

		rec := f.credCall(t, f.adminA, http.MethodPost, "/api/env/"+f.envA+"/ingress/enable", `{}`)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("at the cap: %d %s, want 500: if the route now answers 429, the sentence on the seven operations must go", rec.Code, rec.Body)
		}
		if got := problemType(t, rec); strings.HasPrefix(got, "too_many") {
			t.Errorf("the 500 carries the code %q: the sentence says it has none", got)
		}
		if got := rec.Header().Get("Retry-After"); got != "" {
			t.Errorf("Retry-After = %q on the 500: the sentence says nothing of one", got)
		}
		// The same owner below the cap is not refused, so the 500 above is the cap and nothing else.
		g := newDeployFix(t, false)
		if rec := g.credCall(t, g.adminA, http.MethodPost, "/api/env/"+g.envA+"/ingress/enable", `{}`); rec.Code != http.StatusAccepted {
			t.Fatalf("below the cap: %d %s, want 202", rec.Code, rec.Body)
		}
	})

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
			if strings.Count(d, "jobs running, the answer is 500") != 1 {
				t.Errorf("%s does not hold the sentence exactly once", id)
			}
		}
		for _, id := range ingressPreviewOperations {
			d, ok := descs[id]
			if !ok {
				t.Errorf("%s is not in the document", id)
				continue
			}
			if strings.Contains(d, "answer is 500") {
				t.Errorf("%s starts no job and must not carry the note", id)
			}
		}
	})
}
