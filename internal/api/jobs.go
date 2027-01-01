// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/acme"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/ingresscert"
	"github.com/ianglennon/tierplan/internal/janitor"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/jobstore"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/selfupdate/driver"
	"github.com/ianglennon/tierplan/internal/updates"
	"github.com/ianglennon/tierplan/internal/vulnscan"
)

// problemJobNotFound is the one problem code of every job the unified route does not show: unknown,
// no longer kept, not served or not visible to the caller (Phase 43, D-08, D-17).
const problemJobNotFound = "job_not_found"

// jobRestoreKind is the kind of the restore job that runs on a private hub of its own, never on the shared one
// (internal/api/updates_stack.go). It has no environment and is named here so the table says it is not served.
const jobRestoreKind = "stack.restore"

// restoreJobKind is the kind of the restore of a backup from Settings, a job of the whole instance (D-28, D-29). It is not
// jobRestoreKind, which is the step of an image update.
const restoreJobKind = "backup_restore"

// RestoreJobKind and RestoreJobLabel are the kind and the one item's label of the restore of a backup, for the start after
// it, which writes how it ended (D-30).
const (
	RestoreJobKind  = restoreJobKind
	RestoreJobLabel = "Restore the backup"
)

// jobRouteDescription is the OpenAPI description of GET /api/jobs/{jobId} (D-17, D-29, D-31, D-33).
const jobRouteDescription = "The status of one job: its state and each item's progress and result. Poll it at the statusUrl a start route answers. " +
	"A job's status can be read for 7 days after it ends. Only the 5,000 newest ended jobs are kept, so when there are many an older one is dropped sooner, but never one that ended in the last 24 hours. " +
	"A restart of TierPlan does not lose it, and a job that was running when TierPlan stopped reads interrupted. A large result read later can come back without its detail texts and results, and then says shortened. " +
	"A 404 job_not_found means the job is unknown, is no longer kept, or is not visible to you; the answer is the same in every case. " +
	"A 503 jobs_unavailable means the status could not be checked right now, not that the job is gone: try again after the Retry-After, during a wait too. " +
	"The person who started a job sees it, and so does anyone who can see the job's environment (environments.read there), whatever the job's kind; only the person who started a service change sees its problem and result body. " +
	"A token sees a job only in an environment it can still reach, its owner's jobs included. " +
	"A job of the whole instance, such as the runs that get TierPlan's own HTTPS certificate and the restore of a backup, is shown only to a signed-in instance admin and never to a token, whoever started it. " +
	"Open to sessions and to tokens, read-only ones included. " +
	"With wait=true the answer waits until the job ends, for at most timeout seconds (1 to 50 seconds, 30 when left out): 200 with the final status, or, when the time is up, 202 with the status as it stands, a Location and a Retry-After. " +
	"A timeout is not an error, and timeout without wait=true has no effect. Leaving early does not stop the job. " +
	"A wait holds one of your 8 wait slots (429 too_many_streams with Retry-After when all are held), ends with 401 or 403 when your credential is revoked, expires or API tokens are turned off, " +
	"and answers at once with the status as it stands when the server stops. The wait lasts at most 50 seconds and answers 202 with the current status when it times out."

// JobRecord reads a job from what was recorded of it, for one the hub no longer holds (JOB-01).
type JobRecord interface {
	// Get is the recorded job of that ID, and false when there is none. It has no Meta.
	Get(ctx context.Context, id string) (jobs.Job, bool, error)
}

// JobsDeps are the dependencies of the unified job status route.
type JobsDeps struct {
	// Hub is the job hub every start route puts its job in. Nil answers 503 jobs_unavailable.
	Hub *jobs.Hub
	// Store is read for a job the hub does not have. Nil leaves only the hub's jobs readable.
	Store JobRecord
	// Checker decides who sees the job's environment and who is an instance admin. Nil leaves only a session's own jobs of
	// an environment readable, and no job of the whole instance.
	Checker *rbac.Checker
	Log     *slog.Logger
	// Waits holds the open waits of ?wait=true: their slots and the stop signal. Nil makes RegisterJobs use NewJobWaits(0).
	Waits *JobWaits
	// RecheckEvery is how often an open wait re-checks its credential and its visibility; 0 means 5 seconds.
	RecheckEvery time.Duration
	// recheck replaces recheckWait in a test, so a recheck that blocks can be driven; nil is recheckWait.
	recheck func(ctx context.Context, d JobsDeps, p *rbac.Principal, id string) error
	// TokensEnabled reports whether API tokens are turned on, so a wait ended by the off switch answers 403. Nil means on.
	TokensEnabled func() bool
	// IdempotencySecret is the key under which a start's Idempotency-Key and request are stored as HMACs. With none, or
	// with a Store that keeps no keys, a start that sends a key is 503 jobs_unavailable and starts nothing.
	IdempotencySecret []byte
	// Now is the clock a key's age is judged by. Nil means time.Now.
	Now func() time.Time
}

// withDefaults is d with what was left out filled in, for the job route and the start routes alike.
func (d JobsDeps) withDefaults() JobsDeps {
	if d.Log == nil {
		d.Log = slog.Default()
	}
	if d.Waits == nil {
		d.Waits = NewJobWaits(0)
	}
	if d.RecheckEvery <= 0 {
		d.RecheckEvery = defaultJobWaitRecheck
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	return d
}

// JobPathInput is the path of the unified job route.
type JobPathInput struct {
	JobID   string `path:"jobId" minLength:"1" maxLength:"64" doc:"The job's ID, as the start route answered it"`
	Wait    bool   `query:"wait" doc:"Wait for the job to end, for at most timeout seconds"`
	Timeout int    `query:"timeout" minimum:"1" maximum:"50" default:"30" doc:"How long to wait, in seconds, with wait=true; ignored without it"`
}

// JobItemBody is one item of a job as the unified route shows it. It is a whitelist (D-10): it has no field for an
// item's sub-parts.
type JobItemBody struct {
	ID      string            `json:"id" doc:"The item's ID, stable within the job"`
	Label   string            `json:"label" doc:"The item's name: a step's words, a service's name or a node's"`
	Parent  string            `json:"parent" doc:"The ID of the item this one belongs to, empty for a top-level item"`
	Kind    string            `json:"kind" doc:"What sort of item this is (step, service, task, group ...), empty for none"`
	State   string            `json:"state" enum:"waiting,running,done,failed,skipped,cancelled" doc:"Where the item is. skipped is an item that was not run because an earlier one failed"`
	Code    string            `json:"code" doc:"A stable word for how an item failed or was not run, empty otherwise"`
	Message string            `json:"message" doc:"A sentence for the code"`
	Detail  string            `json:"detail" doc:"The engine's own words about a failed item, cleaned and clipped, with secret values hidden. Empty when there are none"`
	Current int64             `json:"current" doc:"How many of total were done, in unit"`
	Total   int64             `json:"total" doc:"How many there are to do, 0 until known"`
	Unit    string            `json:"unit" doc:"What current and total count (bytes, services, tasks ...), or empty"`
	Done    int               `json:"done" doc:"How many parts of the item (the layers of an image) have finished"`
	Count   int               `json:"count" doc:"How many parts the item has"`
	Result  map[string]string `json:"result" doc:"What the item produced, as named strings; an empty object when it has produced nothing. The item of a self_update_download says in phase what is under way: signature while the signature of the release is checked, then download while the image is pulled"`
}

// JobBody is a job as the unified route shows it. It is a whitelist (D-10): it has no field for the job's Meta, its
// owner or its output lines, which hold request data and identities that must not cross.
type JobBody struct {
	ID         string        `json:"id" doc:"The job's ID"`
	Kind       string        `json:"kind" doc:"What the job is: pull, stack_deploy, stack_remove, stack_stop, stack_start, service_write, image_update, vuln_scan, janitor_run, an ingress_ kind, ingress-cert, acme (a run for TierPlan's own HTTPS certificate), backup_restore (a restore of a backup from Settings), self_update_download (a download of the next release of TierPlan), self_update (an update of TierPlan itself) or fleet.update (the update of the proxies, keepalived and agents that follows it)"`
	EnvID      string        `json:"envId" doc:"The environment the job works on, empty for a job of the whole instance"`
	State      string        `json:"state" enum:"running,done,partial,failed,cancelled,interrupted" doc:"running until every item has ended, then done when every item is done, partial when some are and some are not, failed when none is and one failed, cancelled when it was stopped before any item finished, and interrupted when the server stopped before the job had ended"`
	CreatedAt  string        `json:"createdAt" doc:"When the job started, RFC 3339 UTC"`
	FinishedAt string        `json:"finishedAt" doc:"When the job ended, RFC 3339 UTC, empty while it runs"`
	Items      []JobItemBody `json:"items" doc:"The job's items, in order"`
	Shortened  bool          `json:"shortened,omitempty" doc:"True when the stored job was too large and the detail texts, and then the results, of its items were left out"`
}

// JobOutput wraps JobBody for huma. Status is 200, or 202 when a wait timed out or the server is stopping; Location and
// RetryAfter are sent with a 202 only.
type JobOutput struct {
	Status       int
	CacheControl string `header:"Cache-Control"`
	Location     string `header:"Location" doc:"The job's status URL. Sent with a 202 only"`
	RetryAfter   string `header:"Retry-After" doc:"Seconds to wait before the next poll. Sent with a 202 only"`
	Body         JobBody
}

// jobRule is what the unified route knows of one kind of job. It holds no permission: per D-31 anyone who can see the job's
// environment reads every served kind there, and the per-kind routes keep their own, narrower rules (D-06).
type jobRule struct {
	// notServed says the route never shows jobs of this kind (D-08 step 1).
	notServed bool
	// instance says a job of this kind is about the whole server, not one environment: only a session of an instance admin
	// reads it, never a token (Phase 49, D-26).
	instance bool
	// state is the state an answer gives the job; nil for the job's own.
	state func(jobs.Job) string
	// scrub removes what only the job's starter may see; nil for none (D-27, D-33).
	scrub func(jobs.Job) jobs.Job
}

// jobPrefixRule is a rule for every kind that starts with prefix.
type jobPrefixRule struct {
	prefix string
	rule   jobRule
}

// jobRules is the table of the kinds the shared hub carries, by exact kind (D-09, D-32). A kind missing from it and from
// jobPrefixRules is not served: deny by default. TestJobKindTableCoversEveryStartedKind fails when a started kind is in neither.
var jobRules = map[string]jobRule{
	pullJobKind:         {},
	serviceJobKind:      {scrub: scrubServiceResults},
	updates.JobKind:     {},
	vulnscan.JobKind:    {},
	janitor.JobKind:     {},
	ingresscert.JobKind: {},
	acme.JobKind:        {instance: true, state: acmeJobState},
	restoreJobKind:      {instance: true},
	jobRestoreKind:      {notServed: true},
	// Written into the record by the server that accepts an update and by the one that runs after it (Phase 52, D-15).
	jobstore.SelfUpdateJobKind: {instance: true},
	jobstore.RolloutJobKind:    {instance: true},
	driver.DownloadJobKind:     {instance: true},
}

// jobPrefixRules holds the families of kinds: every stack job and every ingress job.
var jobPrefixRules = []jobPrefixRule{
	{prefix: stackJobKindPrefix},
	{prefix: ingressJobKindPrefix},
}

// jobRuleFor is the rule for a kind, and false for a kind the table does not know.
func jobRuleFor(kind string) (jobRule, bool) {
	if r, ok := jobRules[kind]; ok {
		return r, true
	}
	for _, pr := range jobPrefixRules {
		if strings.HasPrefix(kind, pr.prefix) {
			return pr.rule, true
		}
	}
	return jobRule{}, false
}

// scrubServiceResults is a copy of the job whose item results lack the keys only the person who started a service change may
// see: its problem and its result body, which hold Docker's words and the write's warnings (D-27, D-33). serviceId stays.
func scrubServiceResults(j jobs.Job) jobs.Job {
	items := make([]jobs.Item, len(j.Items))
	for i, it := range j.Items {
		it.Result = withoutKeys(it.Result, serviceResultProblem, serviceResultBody)
		items[i] = it
	}
	j.Items = items
	return j
}

// acmeJobState is the state an ACME run reads on the unified route: the one its own stream gives an ended run, since the hub
// ends a run whose account step was skipped as partial (D-39). A running and an interrupted run keep the job's own state.
func acmeJobState(j jobs.Job) string {
	if !j.Finished() || j.State == jobs.JobInterrupted {
		return j.State
	}
	return acmeRunState(j)
}

// jobVisible reports whether the caller may read the job on the unified route, and whether it does as the job's owner. The order
// is D-08 with D-31 as its last step: a kind that is not served or not known is never visible; a job of the whole instance is
// visible to a session of an instance admin and to nobody else, its starter included (D-26); any other job with no environment
// is never visible; a token must still reach the job's environment after narrowing, its owner's jobs included; the owner sees
// the job; anyone else needs environments.read on the job's environment. A session is not narrowed (D-23).
//
// A lookup that fails is an error, not a denial: the caller gets 503 jobs_unavailable, never the 404 that tells a script its
// job is gone (review WR-01). D-08's one 404 covers the denials only.
func jobVisible(ctx context.Context, d JobsDeps, p *rbac.Principal, job jobs.Job) (visible, owner bool, err error) {
	rule, ok := jobRuleFor(job.Kind)
	if !ok || rule.notServed {
		return false, false, nil
	}
	if rule.instance {
		if p.Type != rbac.PrincipalUser || p.Token != nil || d.Checker == nil {
			return false, false, nil
		}
		// Asked at every read and every recheck of a wait, so an admin who lost the flag loses the job (T-49-10).
		a, err := d.Checker.Access(ctx, p)
		if err != nil {
			return false, false, err
		}
		if !a.Active || !a.InstanceAdmin {
			return false, false, nil
		}
		return true, job.Owner == stackJobOwner(p), nil
	}
	if job.EnvID == "" {
		return false, false, nil
	}
	if p.Token != nil {
		if d.Checker == nil {
			return false, false, nil
		}
		ea, err := d.Checker.EnvAccess(ctx, p, job.EnvID)
		if err != nil {
			return false, false, err
		}
		if ea.Role == rbac.RoleNone {
			return false, false, nil
		}
	}
	if job.Owner == stackJobOwner(p) {
		return true, true, nil
	}
	if d.Checker == nil {
		return false, false, nil
	}
	dec := d.Checker.Check(ctx, p, rbac.Requirement{Perm: rbac.PermEnvironmentsRead, Scope: rbac.ScopeEnvironment}, job.EnvID)
	if dec.Err != nil {
		return false, false, dec.Err
	}
	return dec.Allowed, false, nil
}

// jobsUnavailable is the answer when the job hub is missing, or the recorded job or a visibility lookup could not be read:
// 503 jobs_unavailable with a Retry-After, so a script tries again instead of taking its job for gone. The error is logged here.
func jobsUnavailable(d JobsDeps, err error) error {
	if err != nil {
		d.Log.Warn("a job's status could not be checked", "error", err)
	}
	return huma.ErrorWithHeaders(httpx.Problem(http.StatusServiceUnavailable, problemJobsUnavail, "Job status is not available right now."),
		http.Header{"Retry-After": {httpx.JobRetryAfter}})
}

// jobNotFound is the one answer for every job the caller may not read, so the body cannot tell the reasons apart (D-08, D-17).
// Cache-Control: no-store comes from the route's operation middleware.
func jobNotFound() error {
	return httpx.Problem(http.StatusNotFound, problemJobNotFound,
		"This job is not here: it is unknown, it is no longer kept, or it is not visible to you. A job is kept for 7 days after it ends; only the 5,000 newest ended jobs are kept, and one that ended in the last 24 hours is never dropped for that.")
}

// jobBody is the whitelisted body of a job, field by field.
func jobBody(j jobs.Job) JobBody {
	b := JobBody{
		ID: j.ID, Kind: j.Kind, EnvID: j.EnvID, State: j.State,
		CreatedAt: rfc3339(j.CreatedAt), FinishedAt: rfc3339(j.FinishedAt),
		Items: make([]JobItemBody, 0, len(j.Items)), Shortened: j.Shortened,
	}
	for _, it := range j.Items {
		res := it.Result
		if res == nil {
			res = map[string]string{}
		}
		b.Items = append(b.Items, JobItemBody{
			ID: it.ID, Label: it.Label, Parent: it.Parent, Kind: it.Kind, State: it.State, Code: it.Code, Message: it.Message,
			Detail: it.Detail, Current: it.Current, Total: it.Total, Unit: it.Unit, Done: it.Done, Count: it.Count, Result: res,
		})
	}
	return b
}

// RegisterJobs registers GET /api/jobs/{jobId}, one read route over the job hub that a script polls to follow any job
// (Phase 43, JOB-02, JOB-04).
func RegisterJobs(r *httpx.Router, d JobsDeps) {
	d = d.withDefaults()
	httpx.Register(r, huma.Operation{
		OperationID: "getJob", Method: http.MethodGet, Path: "/api/jobs/{jobId}",
		Summary: "A job's status", Description: jobRouteDescription, Tags: []string{"jobs"},
		// Every answer of the route is private and never cached, huma's own 422 included (D-11).
		Middlewares: huma.Middlewares{func(ctx huma.Context, next func(huma.Context)) {
			ctx.SetHeader("Cache-Control", "no-store")
			next(ctx)
		}},
		// Two success answers make huma leave out the default error answer it adds for one, so it is stated here.
		Responses: map[string]*huma.Response{
			"202": {
				Description: "The wait timed out or the server is stopping: the job as it stands",
				Headers:     jobAcceptedHeaders(),
				Content: map[string]*huma.MediaType{"application/json": {
					Schema: r.API().OpenAPI().Components.Schemas.Schema(reflect.TypeFor[JobBody](), true, "JobBody"),
				}},
			},
			"default": {
				Description: "Error",
				Content: map[string]*huma.MediaType{"application/problem+json": {
					Schema: r.API().OpenAPI().Components.Schemas.Schema(reflect.TypeFor[huma.ErrorModel](), true, "ErrorModel"),
				}},
			},
		},
	}, rbac.SelfServiceRead,
		func(ctx context.Context, in *JobPathInput) (*JobOutput, error) {
			p := httpx.PrincipalFrom(ctx)
			if p == nil {
				return nil, huma.Error500InternalServerError("internal error")
			}
			if d.Hub == nil {
				return nil, jobsUnavailable(d, nil)
			}
			// The hub is the authority for the jobs it holds; the record answers for the others (D-01). A recorded job goes
			// through the same visibility and scrub rules as one from the hub.
			job, ok := d.Hub.Get(in.JobID)
			if !ok && d.Store != nil {
				var err error
				if job, ok, err = d.Store.Get(ctx, in.JobID); err != nil {
					return nil, jobsUnavailable(d, err)
				}
			}
			if !ok {
				return nil, jobNotFound()
			}
			visible, owner, err := jobVisible(ctx, d, p, job)
			if err != nil {
				return nil, jobsUnavailable(d, err)
			}
			if !visible {
				return nil, jobNotFound()
			}
			if in.Wait {
				return waitForJob(ctx, r, d, p, job, time.Duration(in.Timeout)*time.Second)
			}
			return jobAnswer(job, owner, http.StatusOK), nil
		})
}

// jobAnswer is the output for a job the caller may read: the job as the starter or anyone else sees it, with the status.
// job is a copy, so the state its kind gives it never reaches the hub's job or the record.
func jobAnswer(job jobs.Job, owner bool, status int) *JobOutput {
	rule, _ := jobRuleFor(job.Kind)
	if rule.state != nil {
		job.State = rule.state(job)
	}
	if !owner && rule.scrub != nil {
		job = rule.scrub(job)
	}
	return &JobOutput{Status: status, CacheControl: "no-store", Body: jobBody(job)}
}

// jobAcceptedHeaders are the headers of the 202 of the wait: the status link, a Retry-After and the no-store.
func jobAcceptedHeaders() map[string]*huma.Param {
	h := httpx.JobLinkHeaders()
	h["Cache-Control"] = &huma.Param{Schema: &huma.Schema{Type: huma.TypeString, Description: "Always no-store"}}
	return h
}
