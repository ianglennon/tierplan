// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package httpx

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"reflect"

	"github.com/danielgtaylor/huma/v2"
)

// JobRetryAfter is the seconds a script waits before its first poll of a job it just started (D-03).
// It is also the Retry-After of the cap answer, where it tells a client to back off (D-26).
const JobRetryAfter = "2"

// jobLocationDoc and jobRetryAfterDoc are the docs of the two headers, shared by the mixins and by
// JobLinkHeaders so the contract reads the same on every route.
const (
	jobLocationDoc   = "The job's status URL, GET /api/jobs/{jobId}. Sent when the answer carries a jobId"
	jobRetryAfterDoc = "Seconds to wait before the first poll. Sent when the answer carries a jobId"
)

// JobLocation is the output mixin of an answer that starts one job: embed it in the output struct
// and JobLink in its Body, and Register fills Location, Retry-After and statusUrl from the body's
// JobID (D-03). No handler sets them by hand. An answer whose int Status field is 200, as a start
// that waited for its job to end, gets statusUrl only: there is nothing left to poll (D-12).
type JobLocation struct {
	Location   string `header:"Location" doc:"The job's status URL, GET /api/jobs/{jobId}. Sent when the answer carries a jobId"`
	RetryAfter string `header:"Retry-After" doc:"Seconds to wait before the first poll. Sent when the answer carries a jobId"`
}

// JobsRetryAfter is the output mixin of an answer that starts several jobs (D-22): the body holds a
// slice whose elements embed JobLink and have a JobID, and each gets its own statusUrl. There is no
// single Location for such an answer. An answer whose int Status field is 200 gets no Retry-After.
type JobsRetryAfter struct {
	RetryAfter string `header:"Retry-After" doc:"Seconds to wait before the first poll. Sent when at least one job started"`
}

// JobLink is the body mixin that carries the job's status URL (D-25). It is left out of the JSON
// when there is no job.
type JobLink struct {
	StatusURL string `json:"statusUrl,omitempty" doc:"The job's status at GET /api/jobs/{jobId}: poll it to follow the job to its end. Left out when there is no job"`
}

// JobStatusURL is the URL of a job's status: the instance's base path, then /api/jobs/, then the
// job ID (D-21). It reads nothing from the request, so no header can steer it (T-43-10).
func (r *Router) JobStatusURL(id string) string {
	base := ""
	if r.opts.BasePath != nil {
		base = r.opts.BasePath()
	}
	return base + "/api/jobs/" + url.PathEscape(id)
}

// TooManyJobs is the 429 of a start route refused at the owner's job cap. It carries Retry-After so a
// well-behaved client backs off (D-26).
func TooManyJobs(ptype, detail string) error {
	return huma.ErrorWithHeaders(Problem(http.StatusTooManyRequests, ptype, detail), http.Header{"Retry-After": {JobRetryAfter}})
}

// JobLinkHeaders are the Location and Retry-After response headers, for a route that adds its 202
// answer by hand because its default status is not 202.
func JobLinkHeaders() map[string]*huma.Param {
	return map[string]*huma.Param{
		"Location":    {Schema: &huma.Schema{Type: huma.TypeString, Description: jobLocationDoc}},
		"Retry-After": {Schema: &huma.Schema{Type: huma.TypeString, Description: jobRetryAfterDoc}},
	}
}

var (
	jobLocationType    = reflect.TypeFor[JobLocation]()
	jobsRetryAfterType = reflect.TypeFor[JobsRetryAfter]()
	jobLinkType        = reflect.TypeFor[JobLink]()
)

// embedIndex is the index of the anonymous field of type t in the struct type s, or -1.
func embedIndex(s reflect.Type, t reflect.Type) int {
	for i := 0; i < s.NumField(); i++ {
		if f := s.Field(i); f.Anonymous && f.Type == t {
			return i
		}
	}
	return -1
}

// jobIDIndex is the index of a string field named JobID in the struct type s, or -1.
func jobIDIndex(s reflect.Type) int {
	f, ok := s.FieldByName("JobID")
	if !ok || f.Type.Kind() != reflect.String || len(f.Index) != 1 {
		return -1
	}
	return f.Index[0]
}

// structOf is the struct type behind t (a pointer is followed once), or nil.
func structOf(t reflect.Type) reflect.Type {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return nil
	}
	return t
}

// linkPlan is what the hook computed once at registration: where the fields it fills are.
type linkPlan struct {
	multi bool
	// output: the index path of Location and Retry-After (single) or Retry-After (multi) in the output.
	locationPath, retryPath []int
	// body: the index of Body in the output.
	bodyIdx int
	// the index of the output's int Status, or -1.
	codeIdx int
	// single shape: the body's JobID and StatusURL.
	jobIDIdx  int
	statusIdx int
	// multi shape: the index of the job slice in Body, and the element's JobID and StatusURL.
	sliceIdx                 int
	elemJobIDIdx, elemStatus int
}

// planLink inspects the output type of one route. It returns nil when the output embeds neither mixin,
// and panics, naming the route, when it embeds one and the body cannot be filled (T-43-11).
func planLink(route string, out reflect.Type) *linkPlan {
	s := structOf(out)
	if s == nil {
		return nil
	}
	locIdx := embedIndex(s, jobLocationType)
	retIdx := embedIndex(s, jobsRetryAfterType)
	if locIdx < 0 && retIdx < 0 {
		return nil
	}
	fail := func(format string, a ...any) {
		panic("httpx: " + route + ": " + fmt.Sprintf(format, a...))
	}
	if locIdx >= 0 && retIdx >= 0 {
		fail("the output embeds both httpx.JobLocation and httpx.JobsRetryAfter")
	}
	bf, ok := s.FieldByName("Body")
	if !ok || len(bf.Index) != 1 {
		fail("the output embeds a job link mixin but has no Body field")
	}
	body := bf.Type
	if body.Kind() != reflect.Struct {
		fail("the output embeds a job link mixin but its Body is not a struct")
	}
	p := &linkPlan{bodyIdx: bf.Index[0], codeIdx: -1}
	if f, ok := s.FieldByName("Status"); ok && len(f.Index) == 1 && f.Type.Kind() == reflect.Int {
		p.codeIdx = f.Index[0]
	}

	if locIdx >= 0 {
		p.locationPath = []int{locIdx, 0}
		p.retryPath = []int{locIdx, 1}
		p.jobIDIdx = jobIDIndex(body)
		if p.jobIDIdx < 0 {
			fail("the body has no string JobID")
		}
		p.statusIdx = embedIndex(body, jobLinkType)
		if p.statusIdx < 0 {
			fail("the body does not embed httpx.JobLink")
		}
		return p
	}

	p.multi = true
	p.retryPath = []int{retIdx, 0}
	p.sliceIdx = -1
	var found []string
	for i := 0; i < body.NumField(); i++ {
		f := body.Field(i)
		if !f.IsExported() || f.Type.Kind() != reflect.Slice {
			continue
		}
		et := structOf(f.Type.Elem())
		if et == nil || embedIndex(et, jobLinkType) < 0 {
			continue // some other slice: left exactly as the handler wrote it (D-22)
		}
		found = append(found, f.Name)
		if p.sliceIdx < 0 {
			p.sliceIdx = i
		}
	}
	switch {
	case len(found) == 0:
		fail("the body has no slice of jobs embedding httpx.JobLink")
	case len(found) > 1:
		fail("the body has more than one slice of jobs embedding httpx.JobLink (%s and %s)", found[0], found[1])
	}
	et := structOf(body.Field(p.sliceIdx).Type.Elem())
	p.elemJobIDIdx = jobIDIndex(et)
	if p.elemJobIDIdx < 0 {
		fail("the job slice's element has no string JobID")
	}
	p.elemStatus = embedIndex(et, jobLinkType)
	return p
}

// linkJob wraps a handler so the answer of a start route carries its status link. The shape of the
// output is checked once, here, and a route that cannot be filled panics at registration, so the
// server and the openapi subcommand fail at start instead of shipping a route without its link.
func linkJob[I, O any](r *Router, route string, h func(context.Context, *I) (*O, error)) func(context.Context, *I) (*O, error) {
	p := planLink(route, reflect.TypeFor[O]())
	if p == nil {
		return h
	}
	return func(ctx context.Context, in *I) (*O, error) {
		out, err := h(ctx, in)
		if err != nil || out == nil {
			return out, err
		}
		ov := reflect.ValueOf(out).Elem()
		body := ov.Field(p.bodyIdx)
		if !p.multi {
			id := body.Field(p.jobIDIdx).String()
			if id == "" {
				return out, nil
			}
			link := r.JobStatusURL(id)
			body.Field(p.statusIdx).Field(0).SetString(link)
			if p.codeIdx >= 0 && ov.Field(p.codeIdx).Int() == http.StatusOK {
				return out, nil
			}
			ov.FieldByIndex(p.locationPath).SetString(link)
			ov.FieldByIndex(p.retryPath).SetString(JobRetryAfter)
			return out, nil
		}
		jobs := body.Field(p.sliceIdx)
		started := false
		for i := 0; i < jobs.Len(); i++ {
			el := jobs.Index(i)
			if el.Kind() == reflect.Pointer {
				if el.IsNil() {
					continue
				}
				el = el.Elem()
			}
			id := el.Field(p.elemJobIDIdx).String()
			if id == "" {
				continue
			}
			el.Field(p.elemStatus).Field(0).SetString(r.JobStatusURL(id))
			started = true
		}
		// An answer of 200 with jobs is a repeat whose jobs have all ended (D-18): nothing is left to poll.
		if started && (p.codeIdx < 0 || ov.Field(p.codeIdx).Int() != http.StatusOK) {
			ov.FieldByIndex(p.retryPath).SetString(JobRetryAfter)
		}
		return out, nil
	}
}
