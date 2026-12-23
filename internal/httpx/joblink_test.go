// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/rbac"
)

// The job link hook (Phase 43, D-03, D-21, D-22, D-25): the shapes it fills, the shapes it refuses at
// registration, the base path and the cap answer.

// testJob is one job of a multi-job answer, shaped like api.FleetBulkJob.
type testJob struct {
	JobLink
	EnvID string `json:"envId"`
	JobID string `json:"jobId"`
}

// testRefused is a non-job entry beside the jobs, shaped like api.FleetBulkRefused, with a JobID of its own
// that the hook must not touch because it does not embed JobLink.
type testRefused struct {
	EnvID  string `json:"envId"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
	JobID  string `json:"jobId"`
}

type singleBody struct {
	JobLink
	JobID string `json:"jobId"`
}

type singleOut struct {
	JobLocation
	Body singleBody
}

type multiBody struct {
	BulkID  string        `json:"bulkId"`
	Jobs    []testJob     `json:"jobs"`
	Skipped []testRefused `json:"skipped"`
}

type multiOut struct {
	JobsRetryAfter
	Body multiBody
}

// linkRoute registers a GET route answering what h returns, on a signed-in-only route, with a 202 default.
func linkRoute[O any](f *fixture, path string, out func() (*O, error)) {
	Register(f.r, huma.Operation{OperationID: "probe" + strings.ReplaceAll(path, "/", "_"), Method: http.MethodGet, Path: path, DefaultStatus: http.StatusAccepted},
		rbac.SelfServiceRead, func(context.Context, *struct{}) (*O, error) { return out() })
}

func probeGet(f *fixture, path string, mods ...func(*http.Request)) *httptest.ResponseRecorder {
	return do(f.r.Handler(), http.MethodGet, path, append([]func(*http.Request){as("admin-user")}, mods...)...)
}

// registers reports what Register panicked with, or "".
func registers(fn func()) (msg string) {
	defer func() {
		if v := recover(); v != nil {
			msg, _ = v.(string)
			if msg == "" {
				msg = "non-string panic"
			}
		}
	}()
	fn()
	return ""
}

func TestJobLinkFillsTheHeadersAndTheField(t *testing.T) {
	f := newFixture(t, nil)
	linkRoute(f, "/api/probe/job", func() (*singleOut, error) {
		return &singleOut{Body: singleBody{JobID: "abc"}}, nil
	})

	rec := probeGet(f, "/api/probe/job")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; %s", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Location"); got != "/api/jobs/abc" {
		t.Errorf("Location = %q, want /api/jobs/abc", got)
	}
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Errorf("Retry-After = %q, want 2", got)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["statusUrl"] != "/api/jobs/abc" || body["jobId"] != "abc" {
		t.Errorf("body = %v, want statusUrl and jobId set", body)
	}

	// The contract documents both headers on the default response and the field on the body.
	doc := f.r.API().OpenAPI()
	resp := doc.Paths["/api/probe/job"].Get.Responses["202"]
	if resp == nil || resp.Headers["Location"] == nil || resp.Headers["Retry-After"] == nil {
		t.Fatalf("202 response = %+v, want Location and Retry-After documented", resp)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"statusUrl"`) {
		t.Errorf("the OpenAPI document has no statusUrl property")
	}
}

func TestJobLinkLeavesAnAnswerWithoutAJobAlone(t *testing.T) {
	f := newFixture(t, nil)
	linkRoute(f, "/api/probe/nojob", func() (*singleOut, error) { return &singleOut{}, nil })

	rec := probeGet(f, "/api/probe/nojob")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; %s", rec.Code, rec.Body)
	}
	for _, h := range []string{"Location", "Retry-After"} {
		if _, ok := rec.Header()[h]; ok {
			t.Errorf("header %s = %q, want none for an empty jobId", h, rec.Header().Get(h))
		}
	}
	if strings.Contains(rec.Body.String(), "statusUrl") {
		t.Errorf("body = %s, want no statusUrl key (D-25)", rec.Body)
	}
}

// An answer whose Status is 200 is a start that waited for its job to end: it keeps statusUrl and has nothing to poll, so
// it sends no Location and no Retry-After (D-12). With 202 it is as any start.
func TestJobLinkSendsNoPollHeadersWithA200(t *testing.T) {
	type statusOut struct {
		JobLocation
		Status int
		Body   singleBody
	}
	f := newFixture(t, nil)
	for path, status := range map[string]int{"/api/probe/ended": http.StatusOK, "/api/probe/running": http.StatusAccepted} {
		linkRoute(f, path, func() (*statusOut, error) {
			return &statusOut{Status: status, Body: singleBody{JobID: "abc"}}, nil
		})
		rec := probeGet(f, path)
		if rec.Code != status || !strings.Contains(rec.Body.String(), `"statusUrl":"/api/jobs/abc"`) {
			t.Fatalf("%s: %d %s, want %d with the statusUrl", path, rec.Code, rec.Body, status)
		}
		location, retry := "", ""
		if status == http.StatusAccepted {
			location, retry = "/api/jobs/abc", "2"
		}
		if got := rec.Header().Get("Location"); got != location {
			t.Errorf("%s: Location = %q, want %q", path, got, location)
		}
		if got := rec.Header().Get("Retry-After"); got != retry {
			t.Errorf("%s: Retry-After = %q, want %q", path, got, retry)
		}
	}
}

func TestJobLinkUsesTheBasePath(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.BasePath = func() string { return "/tierplan" } })
	linkRoute(f, "/api/probe/job", func() (*singleOut, error) {
		return &singleOut{Body: singleBody{JobID: "abc"}}, nil
	})

	forged := func(r *http.Request) {
		r.Host = "evil.example"
		r.Header.Set("X-Forwarded-Host", "evil.example")
		r.Header.Set("X-Forwarded-Prefix", "/evil")
		r.Header.Set("X-Forwarded-Proto", "http")
	}
	for name, mods := range map[string][]func(*http.Request){"plain": nil, "forged headers": {forged}} {
		rec := probeGet(f, "/api/probe/job", mods...)
		if got := rec.Header().Get("Location"); got != "/tierplan/api/jobs/abc" {
			t.Errorf("%s: Location = %q, want /tierplan/api/jobs/abc", name, got)
		}
		if !strings.Contains(rec.Body.String(), `"statusUrl":"/tierplan/api/jobs/abc"`) {
			t.Errorf("%s: body = %s, want the base-path statusUrl", name, rec.Body)
		}
	}
}

func TestJobLinkFillsEveryJobOfAMultiJobAnswer(t *testing.T) {
	f := newFixture(t, nil)
	linkRoute(f, "/api/probe/jobs", func() (*multiOut, error) {
		return &multiOut{Body: multiBody{Jobs: []testJob{{EnvID: "e1", JobID: "a"}, {EnvID: "e2"}}}}, nil
	})
	linkRoute(f, "/api/probe/nojobs", func() (*multiOut, error) {
		return &multiOut{Body: multiBody{Jobs: []testJob{{EnvID: "e1"}}}}, nil
	})

	rec := probeGet(f, "/api/probe/jobs")
	var got struct {
		Jobs []map[string]any `json:"jobs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Jobs) != 2 {
		t.Fatalf("body = %s (%v)", rec.Body, err)
	}
	if got.Jobs[0]["statusUrl"] != "/api/jobs/a" {
		t.Errorf("first job = %v, want statusUrl /api/jobs/a", got.Jobs[0])
	}
	if _, ok := got.Jobs[1]["statusUrl"]; ok {
		t.Errorf("second job = %v, want no statusUrl (it has no ID)", got.Jobs[1])
	}
	if h := rec.Header().Get("Retry-After"); h != "2" {
		t.Errorf("Retry-After = %q, want 2", h)
	}
	if _, ok := rec.Header()["Location"]; ok {
		t.Errorf("Location = %q, want none for several jobs (D-22)", rec.Header().Get("Location"))
	}

	rec = probeGet(f, "/api/probe/nojobs")
	if _, ok := rec.Header()["Retry-After"]; ok {
		t.Errorf("Retry-After = %q, want none when no job started", rec.Header().Get("Retry-After"))
	}
}

// A body may carry other slices beside its jobs; the hook selects the one whose elements embed JobLink (D-22).
func TestJobLinkPicksTheJobSliceBesideOtherSlices(t *testing.T) {
	f := newFixture(t, nil)
	linkRoute(f, "/api/probe/bulk", func() (*multiOut, error) {
		return &multiOut{Body: multiBody{
			BulkID:  "bulk-1",
			Jobs:    []testJob{{EnvID: "e1", JobID: "a"}},
			Skipped: []testRefused{{EnvID: "e2", Name: "web", Reason: "locked", JobID: "ignored"}},
		}}, nil
	})

	rec := probeGet(f, "/api/probe/bulk")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; %s", rec.Code, rec.Body)
	}
	var got struct {
		BulkID  string           `json:"bulkId"`
		Jobs    []map[string]any `json:"jobs"`
		Skipped []map[string]any `json:"skipped"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.BulkID != "bulk-1" {
		t.Errorf("bulkId = %q, want it unchanged", got.BulkID)
	}
	if len(got.Jobs) != 1 || got.Jobs[0]["statusUrl"] != "/api/jobs/a" {
		t.Errorf("jobs = %v, want the one job linked", got.Jobs)
	}
	if len(got.Skipped) != 1 {
		t.Fatalf("skipped = %v, want one entry", got.Skipped)
	}
	if _, ok := got.Skipped[0]["statusUrl"]; ok {
		t.Errorf("skipped entry = %v, want no statusUrl key", got.Skipped[0])
	}
	if got.Skipped[0]["jobId"] != "ignored" {
		t.Errorf("skipped entry = %v, want its jobId as the handler wrote it", got.Skipped[0])
	}
	if h := rec.Header().Get("Retry-After"); h != "2" {
		t.Errorf("Retry-After = %q, want 2", h)
	}
	if _, ok := rec.Header()["Location"]; ok {
		t.Errorf("Location = %q, want none", rec.Header().Get("Location"))
	}
}

func TestJobLinkRefusesAShapeItCannotFill(t *testing.T) {
	type noIDBody struct{ JobLink }
	type noIDOut struct {
		JobLocation
		Body noIDBody
	}
	type noLinkBody struct {
		JobID string `json:"jobId"`
	}
	type noLinkOut struct {
		JobLocation
		Body noLinkBody
	}
	type onlyRefusedBody struct {
		Skipped []testRefused `json:"skipped"`
	}
	type onlyRefusedOut struct {
		JobsRetryAfter
		Body onlyRefusedBody
	}
	type twoBody struct {
		Alpha []testJob `json:"alpha"`
		Beta  []testJob `json:"beta"`
	}
	type twoOut struct {
		JobsRetryAfter
		Body twoBody
	}
	type idlessJob struct {
		JobLink
		EnvID string `json:"envId"`
	}
	type idlessBody struct {
		Jobs []idlessJob `json:"jobs"`
	}
	type idlessOut struct {
		JobsRetryAfter
		Body idlessBody
	}
	type bothOut struct {
		JobLocation
		JobsRetryAfter
		Body singleBody
	}
	type plainOut struct {
		Body struct {
			JobID string `json:"jobId"`
		}
	}

	f := newFixture(t, nil)
	cases := []struct {
		name string
		want []string
		fn   func(path string)
	}{
		{"single body without a JobID", []string{"no string JobID"}, func(p string) {
			linkRoute(f, p, func() (*noIDOut, error) { return &noIDOut{}, nil })
		}},
		{"single body without JobLink", []string{"does not embed httpx.JobLink"}, func(p string) {
			linkRoute(f, p, func() (*noLinkOut, error) { return &noLinkOut{}, nil })
		}},
		{"multi body with no job slice", []string{"no slice of jobs embedding httpx.JobLink"}, func(p string) {
			linkRoute(f, p, func() (*onlyRefusedOut, error) { return &onlyRefusedOut{}, nil })
		}},
		{"multi body with two job slices", []string{"more than one slice of jobs embedding httpx.JobLink", "Alpha", "Beta"}, func(p string) {
			linkRoute(f, p, func() (*twoOut, error) { return &twoOut{}, nil })
		}},
		{"multi element without a JobID", []string{"the job slice's element has no string JobID"}, func(p string) {
			linkRoute(f, p, func() (*idlessOut, error) { return &idlessOut{}, nil })
		}},
		{"both mixins", []string{"both httpx.JobLocation and httpx.JobsRetryAfter"}, func(p string) {
			linkRoute(f, p, func() (*bothOut, error) { return &bothOut{}, nil })
		}},
	}
	for i, c := range cases {
		path := "/api/probe/bad" + string(rune('a'+i))
		msg := registers(func() { c.fn(path) })
		if msg == "" {
			t.Errorf("%s: registered, want a panic", c.name)
			continue
		}
		if !strings.Contains(msg, "GET "+path) {
			t.Errorf("%s: panic %q does not name the method and path", c.name, msg)
		}
		for _, w := range c.want {
			if !strings.Contains(msg, w) {
				t.Errorf("%s: panic %q does not say %q", c.name, msg, w)
			}
		}
	}

	// An output with neither mixin registers as before.
	if msg := registers(func() { linkRoute(f, "/api/probe/plain", func() (*plainOut, error) { return &plainOut{}, nil }) }); msg != "" {
		t.Errorf("an output with no link mixin panicked: %s", msg)
	}
}

func TestTooManyJobsSendsRetryAfter(t *testing.T) {
	f := newFixture(t, nil)
	linkRoute(f, "/api/probe/cap", func() (*singleOut, error) {
		return nil, TooManyJobs("too_many_pulls", "You already have 5 jobs running.")
	})

	rec := probeGet(f, "/api/probe/cap")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429; %s", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Errorf("Retry-After = %q, want 2", got)
	}
	if got := problemType(t, rec); got != "too_many_pulls" {
		t.Errorf("problem type = %q, want too_many_pulls", got)
	}

	var model *huma.ErrorModel
	if !errors.As(TooManyJobs("too_many_pulls", "x"), &model) || model.Status != http.StatusTooManyRequests {
		t.Errorf("errors.As found %+v, want the *huma.ErrorModel with status 429", model)
	}
}
