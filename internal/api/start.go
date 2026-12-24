// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// This file is the one helper a route that starts a job is registered through. It gives the route wait=true and timeout
// (D-11 to D-13) and tells the job hub who asked, so the hub counts a token's jobs as the token's own (D-22). A route
// whose input embeds IdempotencyParams also takes an Idempotency-Key (idempotency.go).

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/rbac"
)

// JobStartParams are the query parameters of a route that starts a job. A start's input embeds it. It is exported because
// huma reads embedded exported structs only. The tags are those of JobPathInput, so both routes take the same pair.
type JobStartParams struct {
	Wait    bool `query:"wait" doc:"Wait for the job to end, for at most timeout seconds"`
	Timeout int  `query:"timeout" minimum:"1" maximum:"50" default:"30" doc:"How long to wait, in seconds, with wait=true; ignored without it"`
}

// JobOutcome is the body mixin of a start: the job, when the start waited for it and it ended in time (D-12).
type JobOutcome struct {
	Job *JobBody `json:"job,omitempty" doc:"With wait=true, the job once it has ended, as GET /api/jobs/{jobId} answers it. Left out otherwise"`
}

// JobStarts is what the start routes share. Its waits are those of the job route: one limiter and one stop signal (D-13).
type JobStarts struct {
	deps JobsDeps
	// keys is the record of jobs as the place of the idempotency keys, nil when it keeps none.
	keys JobKeys
	// claims are the idempotency keys a request is at work on.
	claims keyClaims
}

// NewJobStarts makes the shared state of the start routes from the dependencies of the job route. Give both the same Waits,
// or each makes its own.
func NewJobStarts(d JobsDeps) *JobStarts {
	keys, _ := d.Store.(JobKeys)
	return &JobStarts{deps: d.withDefaults(), keys: keys}
}

// jobStartWaitDescription is what wait does on a start route. registerStart adds it to the description of every one.
const jobStartWaitDescription = " With wait=true the request also waits for the job to end, for at most timeout seconds (1 to 50 seconds, 30 when left out): " +
	"200 with the usual body and, in job, the ended job as GET /api/jobs/{jobId} answers it. A job that failed is a 200 too: read job.state. " +
	"When the time is up or TierPlan stops, the answer is the usual 202 and the job runs on. Leaving early does not stop the job. " +
	"timeout without wait=true has no effect, and a start that needs no job answers as without wait. " +
	"A wait holds one of your 8 wait slots, which it shares with the waits of GET /api/jobs/{jobId}: with all held the answer is 429 too_many_streams with Retry-After and nothing is started. " +
	"A wait ends with 401 or 403 when your credential is revoked, expires or API tokens are turned off; the job runs on."

// startShape is where registerStart finds what it needs in a start's input and output. It is computed once, at
// registration.
type startShape struct {
	// params is the index of JobStartParams in the input.
	params int
	// status and body are the indexes of Status and Body in the output; jobID and outcome those of JobID and JobOutcome in
	// the body.
	status, body, jobID, outcome int
	bodyType                     reflect.Type
	// replay is the index of JobReplay in the output of a route that takes an Idempotency-Key, -1 for one that does not.
	replay int
}

// planStart checks the input and output types of one start route. It panics, naming the route, when one of them cannot be
// served, so the server and the openapi subcommand fail at start instead of shipping a route without its wait.
func planStart(route string, in, out reflect.Type) startShape {
	fail := func(why string) { panic("api: " + route + ": " + why) }
	var s startShape
	embedded := func(t, want reflect.Type) int {
		if t.Kind() == reflect.Struct {
			for i := range t.NumField() {
				if f := t.Field(i); f.Anonymous && f.Type == want {
					return i
				}
			}
		}
		return -1
	}
	field := func(t reflect.Type, name string, kind reflect.Kind) int {
		if t.Kind() == reflect.Struct {
			if f, ok := t.FieldByName(name); ok && len(f.Index) == 1 && f.Type.Kind() == kind {
				return f.Index[0]
			}
		}
		return -1
	}
	if s.params = embedded(in, reflect.TypeFor[JobStartParams]()); s.params < 0 {
		fail("the input does not embed api.JobStartParams")
	}
	if embedded(out, reflect.TypeFor[httpx.JobLocation]()) < 0 {
		fail("the output does not embed httpx.JobLocation")
	}
	if s.status = field(out, "Status", reflect.Int); s.status < 0 {
		fail("the output has no int Status")
	}
	if s.body = field(out, "Body", reflect.Struct); s.body < 0 {
		fail("the output has no struct Body")
	}
	s.bodyType = out.Field(s.body).Type
	if s.jobID = field(s.bodyType, "JobID", reflect.String); s.jobID < 0 {
		fail("the body has no string JobID")
	}
	if s.outcome = embedded(s.bodyType, reflect.TypeFor[JobOutcome]()); s.outcome < 0 {
		fail("the body does not embed api.JobOutcome")
	}
	s.replay = -1
	if embedded(in, reflect.TypeFor[IdempotencyParams]()) >= 0 {
		if s.replay = embedded(out, reflect.TypeFor[JobReplay]()); s.replay < 0 {
			fail("the input embeds api.IdempotencyParams and the output does not embed api.JobReplay")
		}
	}
	return s
}

// describeStart adds to op what every start route answers beside its own: the 200 of a wait that saw the job end, and the
// default error answer, which huma leaves out once a second success answer is stated. An answer the operation already
// declares is kept.
func describeStart(r *httpx.Router, op *huma.Operation, bodyType reflect.Type) {
	op.Description += jobStartWaitDescription
	schemas := r.API().OpenAPI().Components.Schemas
	responses := map[string]*huma.Response{}
	for status, resp := range op.Responses {
		responses[status] = resp
	}
	if responses["200"] == nil {
		responses["200"] = &huma.Response{
			Description: "With wait=true: the job ended in time, and job holds it",
			Headers:     map[string]*huma.Param{"Cache-Control": {Schema: &huma.Schema{Type: huma.TypeString}}},
			Content: map[string]*huma.MediaType{"application/json": {
				Schema: schemas.Schema(bodyType, true, bodyType.Name()),
			}},
		}
	}
	if responses["default"] == nil {
		responses["default"] = &huma.Response{
			Description: "Error",
			Content: map[string]*huma.MediaType{"application/problem+json": {
				Schema: schemas.Schema(reflect.TypeFor[huma.ErrorModel](), true, "ErrorModel"),
			}},
		}
	}
	op.Responses = responses
}

// jobNotRecordedDetail is what a start whose job could not be recorded is told.
const jobNotRecordedDetail = "TierPlan could not record this job, so nothing was started. Try again shortly."

// jobNotRecorded is the answer of a start whose job could not be recorded, so nothing was started (D-08): 503
// jobs_unavailable with Retry-After, in words about the start and not about reading a job.
func jobNotRecorded() error {
	return huma.ErrorWithHeaders(httpx.Problem(http.StatusServiceUnavailable, problemJobsUnavail, jobNotRecordedDetail),
		http.Header{"Retry-After": {httpx.JobRetryAfter}})
}

// startRefusal is the answer of a start whose handler failed with err. What the hub noted on the request outranks what the
// handler made of the hub's error: a job that could not be recorded is 503 jobs_unavailable whatever the route calls it
// (D-08), and a token at its own cap keeps the route's 429 and Retry-After with a detail that says whose limit it is
// (D-24). Any other error passes through as it is.
func startRefusal(q *jobs.Request, err error) error {
	switch {
	case q.NotRecorded() && len(q.JobIDs()) == 0:
		return jobNotRecorded()
	case q.TokenCapped():
		var model *huma.ErrorModel
		if !errors.As(err, &model) || model.Status != http.StatusTooManyRequests {
			return err
		}
		refused := *model
		refused.Detail = tokenCapDetail
		var headers huma.HeadersError
		if errors.As(err, &headers) {
			return huma.ErrorWithHeaders(&refused, headers.GetHeaders())
		}
		return &refused
	}
	return err
}

// tokenCapDetail is what a token at its own cap of running jobs is told (D-24).
var tokenCapDetail = "This API token already has " + strconv.Itoa(jobs.DefaultMaxRunningPerToken) + " jobs running, the most one token may have. Wait for one to finish. " +
	"The limit is the token's own: its owner can still start work, up to " + strconv.Itoa(jobs.DefaultMaxRunningPerUser) + " running jobs in all, this token's included."

// registerStart registers a route that starts a job, as httpx.Register does, with wait=true and timeout (D-11).
//
// The input embeds JobStartParams. The output embeds httpx.JobLocation and has an int Status; its Body has a string JobID
// and embeds httpx.JobLink and JobOutcome. The handler starts the job with the context it is given, which tells the hub who
// asked, and fills JobID when a job started. It may leave Status 0, which answers 202.
//
// With wait=true the request takes one of the principal's wait slots before the handler runs, so with none free nothing is
// started (D-13), and waits for the job the handler started: 200 with the job in the body once it ends, or the handler's
// own answer when the time is up or the server is stopping (D-12).
//
// An input that embeds IdempotencyParams gives the route the Idempotency-Key; its output then embeds JobReplay. A request
// with a key is claimed and looked up before the handler, and a repeat is answered without it (D-17, D-19). The key is
// recorded with the handler's first job, by the hub, and the first answer here.
func registerStart[I, O any](r *httpx.Router, starts *JobStarts, op huma.Operation, req rbac.Requirement, handler func(context.Context, *I) (*O, error)) {
	if starts == nil {
		starts = NewJobStarts(JobsDeps{})
	}
	route := op.Method + " " + op.Path
	shape := planStart(route, reflect.TypeFor[I](), reflect.TypeFor[O]())
	describeStart(r, &op, shape.bodyType)
	if shape.replay >= 0 {
		describeKeyed(r, &op, jobStartKeyDescription, "whose job has ended", true)
		// Appended, so it runs after the policy, which httpx.Register puts in front.
		op.Middlewares = append(op.Middlewares, captureStart)
	}

	httpx.Register(r, op, req, func(ctx context.Context, in *I) (*O, error) {
		p := httpx.PrincipalFrom(ctx)
		params, ok := reflect.ValueOf(in).Elem().Field(shape.params).Interface().(JobStartParams)
		if p == nil || !ok {
			return nil, huma.Error500InternalServerError("internal error")
		}
		d := starts.deps
		slot := &waitSlot{waits: d.Waits, p: p}
		// Deferred, so the slot comes back however the request ends, a panic included. The claim below is the same.
		defer slot.release()

		key, err := starts.startKey(ctx, p)
		if err != nil {
			return nil, err
		}
		rec, found, unclaim, err := starts.earlierStart(ctx, key, slot)
		if err != nil {
			return nil, err
		}
		defer unclaim()
		if found {
			conflict := func(all []jobs.Job) error { return jobRunningConflict(r, all) }
			ended, err := starts.repeat(ctx, r, route, p, key, rec, params, slot, conflict)
			if err != nil {
				return nil, asRepeat(err)
			}
			out, err := replayed[O](ctx, starts, shape, p, rec, ended)
			return out, asRepeat(err)
		}

		waits := false
		if params.Wait && !d.Waits.isStopping() {
			if err := slot.take(); err != nil {
				return nil, err
			}
			waits = true
		} else {
			// Held only while waiting for another request with the same key.
			slot.release()
		}

		q := &jobs.Request{Key: key}
		if p.Token != nil {
			q.TokenID = p.Token.ID
		}
		out, err := handler(jobs.WithRequest(ctx, q), in)
		if err != nil {
			return nil, startRefusal(q, err)
		}
		if out == nil {
			return nil, nil
		}
		ov := reflect.ValueOf(out).Elem()
		status, body := ov.Field(shape.status), ov.Field(shape.body)
		if status.Int() == 0 {
			status.SetInt(http.StatusAccepted)
		}
		id := body.Field(shape.jobID).String()
		starts.saveAnswer(ctx, q, body.Addr().Interface())
		// Given back before the wait, so that a repeat is told the job runs instead of waiting here.
		unclaim()
		if !waits || id == "" {
			return out, nil
		}

		// From here a job has started. A script reads an error as "nothing happened" and would start it again, so only the
		// credential's own end is one (D-41): a wait that lost sight of the job, could not check it, or whose hub no longer
		// has it answers the plain 202, which keeps the jobId.
		//
		// The wait asks of the credential what a wait of the job route asks, not what starting the job took: the job has
		// started, and reading it takes no more than seeing it (D-13, D-41).
		timeout := time.Duration(params.Timeout) * time.Second
		job, owner, err := awaitJob(r.WithCredentialRecheck(ctx, route), d, p, id, timeout)
		switch {
		case err == nil:
			answer := jobAnswer(job, owner, http.StatusOK)
			body.Field(shape.outcome).Field(0).Set(reflect.ValueOf(&answer.Body))
			status.SetInt(http.StatusOK)
			return out, nil
		case errors.Is(err, errWaitCredential):
			return nil, credentialEnded(d, p)
		case ctx.Err() != nil:
			// The client left: nothing is written, and the job runs on.
			return nil, ctx.Err()
		}
		return out, nil
	})
}

// replayed is the 200 of a repeat whose jobs have ended: the first answer, and in job the job as the caller may see it now
// (D-17). Without a recorded answer it has the job's ID only (D-36). The handler does not run, so no lock is taken, nothing
// is written and no audit row is added.
func replayed[O any](ctx context.Context, starts *JobStarts, shape startShape, p *rbac.Principal, rec jobs.RecordedKey, ended []jobs.Job) (*O, error) {
	out := new(O)
	ov := reflect.ValueOf(out).Elem()
	body := ov.Field(shape.body)
	recorded := rec.Answer != nil
	if recorded {
		if err := json.Unmarshal(rec.Answer, body.Addr().Interface()); err != nil {
			starts.deps.Log.Error("could not read the first answer of a start with an Idempotency-Key", "error", err)
			body.SetZero()
			recorded = false
		}
	}
	if !recorded {
		emptyLists(body)
	}
	id := body.Field(shape.jobID)
	if id.String() == "" && len(ended) > 0 {
		id.SetString(ended[0].ID)
	}
	for _, job := range ended {
		if job.ID != id.String() {
			continue
		}
		answer, err := starts.jobForReplay(ctx, p, job)
		if err != nil {
			return nil, err
		}
		body.Field(shape.outcome).Field(0).Set(reflect.ValueOf(answer))
	}
	ov.Field(shape.status).SetInt(http.StatusOK)
	ov.Field(shape.replay).Field(0).SetString("true")
	if cc := ov.FieldByName("CacheControl"); cc.IsValid() && cc.Kind() == reflect.String {
		cc.SetString("no-store")
	}
	return out, nil
}
