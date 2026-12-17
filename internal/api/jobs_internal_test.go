// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"strings"
	"testing"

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
	for _, want := range []string{"10 minutes", "200 newest jobs", "lost when TierPlan restarts", "job_not_found", "not visible to you", "environments.read"} {
		if !strings.Contains(item.Get.Description, want) {
			t.Errorf("the description lacks %q: %s", want, item.Get.Description)
		}
	}
}
