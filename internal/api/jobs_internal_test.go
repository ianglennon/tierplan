// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/httpx"
)

// The route's description tells a script how long a job is kept, that it can be dropped sooner or lost on a restart, what
// a 404 means and who may read it (D-17, D-29, D-31, JOB-04).
func TestJobRouteDescription(t *testing.T) {
	t.Parallel()
	r := httpx.New(httpx.Options{})
	RegisterJobs(r, JobsDeps{})
	item := r.API().OpenAPI().Paths["/api/jobs/{jobId}"]
	if item == nil || item.Get == nil {
		t.Fatal("GET /api/jobs/{jobId} is not in the OpenAPI document")
	}
	for _, want := range []string{"10 minutes", "200 newest jobs", "lost when TierPlan restarts", "job_not_found", "jobs_unavailable", "not visible to you", "environments.read", "50 seconds", "answers 202", "does not stop the job"} {
		if !strings.Contains(item.Get.Description, want) {
			t.Errorf("the description lacks %q: %s", want, item.Get.Description)
		}
	}
	op := item.Get
	var timeout *huma.Param
	for _, p := range op.Parameters {
		if p.Name == "timeout" && p.In == "query" {
			timeout = p
		}
	}
	if timeout == nil || timeout.Schema == nil || timeout.Schema.Minimum == nil || *timeout.Schema.Minimum != 1 || timeout.Schema.Maximum == nil || *timeout.Schema.Maximum != 50 || timeout.Schema.Default != float64(30) && timeout.Schema.Default != 30 && timeout.Schema.Default != int64(30) {
		t.Errorf("the timeout parameter is %+v, want a query parameter with minimum 1, maximum 50 and default 30", timeout)
	}
	accepted := op.Responses["202"]
	if accepted == nil || accepted.Headers["Location"] == nil || accepted.Headers["Retry-After"] == nil {
		t.Errorf("the 202 response is %+v, want it to document Location and Retry-After", accepted)
	}
}
