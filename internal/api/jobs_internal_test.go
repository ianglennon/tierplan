// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/acme"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
)

// The route's description tells a script how long a job can be read, by the constants of the record, that a restart does
// not lose it, what a 404 means and who may read it (D-04, D-17, D-31, JOB-01, JOB-04). The 404's own detail gives the
// same numbers.
func TestJobRouteDescription(t *testing.T) {
	t.Parallel()
	r := httpx.New(httpx.Options{})
	RegisterJobs(r, JobsDeps{})
	item := r.API().OpenAPI().Paths["/api/jobs/{jobId}"]
	if item == nil || item.Get == nil {
		t.Fatal("GET /api/jobs/{jobId} is not in the OpenAPI document")
	}
	// The record keeps at least 1,000 jobs, so the number is written with a comma.
	kept := []string{
		fmt.Sprintf("%d days after it ends", int(jobstore.Retention/(24*time.Hour))),
		fmt.Sprintf("%d,%03d newest ended jobs", jobstore.MaxEnded/1000, jobstore.MaxEnded%1000),
		fmt.Sprintf("in the last %d hours", int(jobstore.MinRetention/time.Hour)),
	}
	for _, want := range append([]string{"A restart of TierPlan does not lose it", "reads interrupted", "says shortened", "job_not_found", "jobs_unavailable", "not visible to you", "environments.read", "50 seconds", "answers 202", "does not stop the job",
		"A job of the whole instance", "the restore of a backup", "only to a signed-in instance admin and never to a token"}, kept...) {
		if !strings.Contains(item.Get.Description, want) {
			t.Errorf("the description lacks %q: %s", want, item.Get.Description)
		}
	}
	// The hub's own limits are no longer a promise to a caller.
	for _, gone := range []string{"in memory", "10 minutes", "200 newest", "lost when", "Restores are not served"} {
		if strings.Contains(item.Get.Description, gone) {
			t.Errorf("the description still says %q: %s", gone, item.Get.Description)
		}
	}
	notFound := jobNotFound().Error()
	for _, want := range kept {
		if !strings.Contains(notFound, want) {
			t.Errorf("the 404 detail lacks %q: %s", want, notFound)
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

// An ACME run reads on the unified route as it does on its own stream (D-39): the hub ends a run whose account step was
// skipped as partial, and it is done. A running run keeps its state, and an interrupted one stays interrupted. The job
// handed in is not changed, so the hub's copy and a stored row keep the state they have.
func TestJobBodyReadsAnEndedACMERunAsTheStreamDoes(t *testing.T) {
	t.Parallel()
	items := func(states ...string) []jobs.Item {
		out := make([]jobs.Item, len(states))
		for i, s := range states {
			out[i] = jobs.Item{ID: fmt.Sprintf("i%d", i), State: s}
		}
		return out
	}
	for _, tc := range []struct {
		name  string
		kind  string
		state string
		items []jobs.Item
		want  string
	}{
		{"running", acme.JobKind, jobs.JobRunning, items(jobs.ItemSkipped, jobs.ItemRunning), jobs.JobRunning},
		{"the account step skipped", acme.JobKind, jobs.JobPartial, items(jobs.ItemSkipped, jobs.ItemDone), jobs.JobDone},
		{"every step done", acme.JobKind, jobs.JobDone, items(jobs.ItemDone, jobs.ItemDone), jobs.JobDone},
		{"a failed step", acme.JobKind, jobs.JobPartial, items(jobs.ItemSkipped, jobs.ItemDone, jobs.ItemFailed, jobs.ItemSkipped), jobs.JobFailed},
		{"a cancelled step", acme.JobKind, jobs.JobPartial, items(jobs.ItemSkipped, jobs.ItemDone, jobs.ItemCancelled), jobs.JobCancelled},
		{"cancelled before any step", acme.JobKind, jobs.JobCancelled, items(jobs.ItemSkipped, jobs.ItemSkipped), jobs.JobCancelled},
		{"interrupted", acme.JobKind, jobs.JobInterrupted, items(jobs.ItemSkipped, jobs.ItemFailed), jobs.JobInterrupted},
		{"interrupted with no step recorded", acme.JobKind, jobs.JobInterrupted, nil, jobs.JobInterrupted},
		{"another kind keeps its own state", pullJobKind, jobs.JobPartial, items(jobs.ItemSkipped, jobs.ItemDone), jobs.JobPartial},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			job := jobs.Job{ID: "job-1", Kind: tc.kind, State: tc.state, Items: tc.items}
			if job.State != jobs.JobRunning {
				job.FinishedAt = time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
			}
			for _, owner := range []bool{true, false} {
				if got := jobAnswer(job, owner, http.StatusOK).Body.State; got != tc.want {
					t.Errorf("state for owner=%v = %q, want %q", owner, got, tc.want)
				}
			}
			if job.State != tc.state {
				t.Errorf("the job handed in now reads %q, want %q", job.State, tc.state)
			}
		})
	}
}

// A job read from the record whose texts were left out says so, and one that lost nothing has no such field (D-03). The
// hub never sets it, so a job it still holds answers without it.
func TestJobBodySaysShortened(t *testing.T) {
	t.Parallel()
	for _, shortened := range []bool{true, false} {
		job := jobs.Job{ID: "j", Kind: pullJobKind, State: jobs.JobDone, Shortened: shortened}
		for _, owner := range []bool{true, false} {
			out := jobAnswer(job, owner, http.StatusOK)
			raw, err := json.Marshal(out.Body)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(string(raw), `"shortened":true`); got != shortened {
				t.Errorf("shortened %v, owner %v: the body is %s", shortened, owner, raw)
			}
			if !shortened && strings.Contains(string(raw), "shortened") {
				t.Errorf("a job that lost nothing has the field: %s", raw)
			}
		}
	}
}
