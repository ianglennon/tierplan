// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"

	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/vulnscan"
)

// The on-demand scan routes (Phase 32, D-20, D-22): start a scan of an image, a stack or the whole environment as a job,
// read the job, and cancel it. A job is found only through the environment it belongs to.

// VulnScanStarter starts an on-demand scan as a job; *vulnscan.OnDemand is one.
type VulnScanStarter interface {
	Start(ctx context.Context, req vulnscan.StartRequest) (jobs.Job, error)
}

var _ VulnScanStarter = (*vulnscan.OnDemand)(nil)

// problemVulnScanJobNotFound is the 404 for a job that is not a scan of this environment: it is another environment's, it
// is another kind of job, it never existed, or it ended longer ago than the hub keeps a job.
const problemVulnScanJobNotFound = "vuln_scan_job_not_found"

// The refusals of the start route.
const (
	problemScanningOff    = "scanning_off"
	problemNothingToScan  = "nothing_to_scan"
	problemInvalidScope   = "invalid_scan_scope"
	problemTooManyScans   = "too_many_scans"
	vulnScanEvery         = 10 * time.Second
	vulnScanTooSoonDetail = "Too many scans started. Wait 10 seconds and try again."
)

const vulnScanJobGone = "This scan is no longer here. Scans are kept for 10 minutes after they end."

// VulnScanStartBody is what to scan: exactly one of image, stack and all.
type VulnScanStartBody struct {
	Image    string `json:"image,omitempty" maxLength:"512" doc:"One image, by its image ID (sha256:...) or by a reference such as nginx:1.27 or registry.example/app@sha256:..., which matches a held image by its names"`
	Platform string `json:"platform,omitempty" maxLength:"64" doc:"With image only: narrow the scan to one platform, os/arch or os/arch/variant. Empty means every platform the image is held as"`
	Stack    string `json:"stack,omitempty" maxLength:"512" doc:"Every image used by the containers of the stack with this name"`
	All      bool   `json:"all,omitempty" doc:"Every image the environment holds"`
	Force    bool   `json:"force,omitempty" doc:"Scan every image in full, even when a stored result is current. Without it an image that is already up to date is left alone and one whose result only needs a newer vulnerability DB is re-evaluated"`
}

// StartVulnScanInput is the request of the start route.
type StartVulnScanInput struct {
	EnvironmentPathInput
	JobStartParams
	IdempotencyParams
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	Body      VulnScanStartBody
}

// VulnScanStartedBody is the answer of the start route.
type VulnScanStartedBody struct {
	httpx.JobLink
	JobOutcome
	JobID string `json:"jobId" doc:"The scan job: read it at GET /api/env/{envId}/vulns/scan/jobs/{jobId} or follow it at .../stream"`
	Items int    `json:"items" minimum:"1" doc:"How many scans the job holds: one for each distinct image content and platform in scope"`
}

// StartVulnScanOutput wraps VulnScanStartedBody for huma.
type StartVulnScanOutput struct {
	httpx.JobLocation
	JobReplay
	Status       int
	CacheControl string `header:"Cache-Control"`
	Body         VulnScanStartedBody
}

// VulnScanItemBody is one image of a scan job.
type VulnScanItemBody struct {
	ID      string            `json:"id" doc:"The item, in the order the job created them"`
	Label   string            `json:"label" doc:"The image's name and platform"`
	State   string            `json:"state" enum:"waiting,running,done,failed,skipped,cancelled" doc:"Where the scan of the image is. A scan that found the stored result current ends done with the code up_to_date"`
	Code    string            `json:"code" doc:"A stable word for how the item ended when it was not a plain scan: up_to_date for a current result, otherwise why it failed or was left out. Empty otherwise"`
	Message string            `json:"message" doc:"A sentence for the code. The SPA words the code itself"`
	Detail  string            `json:"detail" doc:"While the scan runs, where it is: queued, assigned, exporting or scanning. Empty otherwise"`
	Current int64             `json:"current" minimum:"0" doc:"How many bytes of the image have been exported so far while it is exported, 0 otherwise"`
	Total   int64             `json:"total" minimum:"0" doc:"The image's size in bytes when known, 0 otherwise"`
	Result  map[string]string `json:"result" doc:"What a finished item produced: the findings by severity (critical, high, medium, low, unknown), keys when the item covered several contents, analysable false when the scanner could not analyse the image, and queue_position while it waits"`
}

// VulnScanJobBody is a scan job.
type VulnScanJobBody struct {
	ID         string             `json:"id" doc:"The job ID"`
	Scope      string             `json:"scope" enum:"image,stack,environment" doc:"What was asked to be scanned"`
	Image      string             `json:"image" doc:"The image asked for, empty unless the scope is image"`
	Platform   string             `json:"platform" doc:"The platform asked for, empty for every platform"`
	Stack      string             `json:"stack" doc:"The stack asked for, empty unless the scope is stack"`
	Force      bool               `json:"force" doc:"Whether every image is scanned in full"`
	State      string             `json:"state" enum:"running,done,partial,failed,cancelled" doc:"running until every item has ended, then done when every item is, partial when some are, failed when none is and one failed, cancelled when none is done and none failed"`
	CreatedAt  string             `json:"createdAt" doc:"When the job started, RFC 3339 UTC"`
	FinishedAt string             `json:"finishedAt" doc:"When the job ended, RFC 3339 UTC, empty while it runs"`
	Done       int                `json:"done" minimum:"0" doc:"How many items have ended"`
	Total      int                `json:"total" minimum:"0" doc:"How many items the job holds"`
	Items      []VulnScanItemBody `json:"items" doc:"One item for each image content and platform, ordered by image name, then platform"`
}

// VulnScanJobPathInput is the path of a scan job.
type VulnScanJobPathInput struct {
	EnvironmentPathInput
	JobID string `path:"jobId" doc:"The job ID the start answered with"`
}

// VulnScanJobOutput wraps VulnScanJobBody for huma.
type VulnScanJobOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         VulnScanJobBody
}

// VulnScanCancelBody is the answer to a cancel: the scan is being stopped.
type VulnScanCancelBody struct {
	JobID string `json:"jobId" doc:"The scan that is being stopped: follow it at GET .../vulns/scan/jobs/{jobId} or its stream until it reads cancelled"`
}

// VulnScanCancelOutput wraps VulnScanCancelBody for huma.
type VulnScanCancelOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         VulnScanCancelBody
}

// vulnScanJobOf reports whether a job in the hub is an on-demand scan of this environment.
func vulnScanJobOf(j jobs.Job, envID string) bool {
	return j.Kind == vulnscan.JobKind && j.EnvID == envID
}

func vulnScanItemBody(it jobs.Item) VulnScanItemBody {
	res := it.Result
	if res == nil {
		res = map[string]string{}
	}
	return VulnScanItemBody{
		ID: it.ID, Label: it.Label, State: it.State, Code: it.Code, Message: it.Message, Detail: it.Detail,
		Current: it.Current, Total: it.Total, Result: res,
	}
}

func vulnScanJobBody(j jobs.Job) VulnScanJobBody {
	done, total := janitorJobProgress(j)
	b := VulnScanJobBody{
		ID: j.ID, Scope: j.Meta["scope"], Image: j.Meta["image"], Platform: j.Meta["platform"], Stack: j.Meta["stack"],
		Force: j.Meta["force"] == strconv.FormatBool(true), State: j.State, CreatedAt: rfc3339(j.CreatedAt),
		Done: done, Total: total, Items: make([]VulnScanItemBody, 0, len(j.Items)),
	}
	if j.Finished() {
		b.FinishedAt = rfc3339(j.FinishedAt)
	}
	for _, it := range j.Items {
		b.Items = append(b.Items, vulnScanItemBody(it))
	}
	return b
}

// registerVulnScanJobs registers the on-demand scan routes.
func registerVulnScanJobs(r *httpx.Router, d VulnScanDeps) {
	if d.Heartbeat <= 0 {
		d.Heartbeat = defaultHeartbeat
	}
	if d.MaxLifetime <= 0 {
		d.MaxLifetime = defaultMaxStreamLifetime
	}
	if d.MaxStreamsPerUser <= 0 {
		d.MaxStreamsPerUser = defaultMaxStreams
	}
	// One start per person per environment in every vulnScanEvery: a whole-environment scan is the costly request.
	limiter := &intervalLimiter{every: vulnScanEvery}
	registerStart(r, d.Starts, huma.Operation{
		OperationID: "startVulnScan", Method: http.MethodPost, Path: "/api/env/{envId}/vulns/scan",
		Summary: "Scan an image, a stack or the whole environment now",
		Description: "Starts a scan of the images the environment holds as a job and answers 202 with the job ID and its item count at once; follow the job at GET .../vulns/scan/jobs/{jobId} or its stream. " +
			"The body names exactly one scope: image (an image ID or a reference, with an optional platform), stack, or all; none, or more than one, is 422 " + problemInvalidScope + ". " +
			"With force every image is scanned in full; without it an image whose stored result is current is left alone, and one that only needs a newer vulnerability DB is re-evaluated. " +
			"Scanning that is off for the environment is 409 " + problemScanningOff + "; a scope that matches no image the environment holds is 422 " + problemNothingToScan + ". " +
			"One start per person per environment every 10 seconds: another is 429 " + problemTooManyRequests + " and starts nothing. A start that is refused (409, 422, the 429 below or the 503) starts nothing and does not use the slot. " +
			"At most 5 jobs of one user run at once, and at most 3 for one API token (429 " + problemTooManyScans + " with Retry-After; the detail says when the limit is the token's). " +
			"503 jobs_unavailable with Retry-After when the job cannot be recorded, and nothing is scanned. " +
			"Writes one vuln.scan_started audit row. Needs vulns.scan (Operator) on the environment.",
		Tags: []string{"images"}, DefaultStatus: http.StatusAccepted,
	}, rbac.Requirement{Perm: rbac.PermVulnsScan, Scope: rbac.ScopeEnvironment},
		func(ctx context.Context, in *StartVulnScanInput) (*StartVulnScanOutput, error) {
			return startVulnScan(ctx, d, limiter, in)
		})
	httpx.Register(r, huma.Operation{
		OperationID: "getVulnScanJob", Method: http.MethodGet, Path: "/api/env/{envId}/vulns/scan/jobs/{jobId}",
		Summary: "One scan job and its items",
		Description: "The scan as it stands now. A job is kept for 10 minutes after it ends. A job of another environment, of another kind, or one that is gone is 404 " + problemVulnScanJobNotFound + ". " +
			"Needs images.read (Viewer).",
		Tags: []string{"images"},
	}, rbac.Requirement{Perm: rbac.PermImagesRead, Scope: rbac.ScopeEnvironment},
		func(ctx context.Context, in *VulnScanJobPathInput) (*VulnScanJobOutput, error) {
			return getVulnScanJob(ctx, d, in)
		})
	httpx.Register(r, huma.Operation{
		OperationID: "cancelVulnScanJob", Method: http.MethodPost, Path: "/api/env/{envId}/vulns/scan/jobs/{jobId}/cancel",
		Summary: "Cancel a scan that is running",
		Description: "Stops the scan from starting any image it has not reached and answers 202 at once; follow the job until it reads cancelled. " +
			"An image waiting in the queue is taken off it. A scan already running on an agent finishes and its result is stored, so that image ends done and the job ends partial. " +
			"A job that has ended answers 409 " + problemJobFinished + " and nothing changes, so cancelling twice is safe; a job of another environment, of another kind, or one that is gone is 404 " + problemVulnScanJobNotFound + ". " +
			"A cancel is a change and is never retried. Needs vulns.scan (Operator), not necessarily the person who started the scan.",
		Tags: []string{"images"}, DefaultStatus: http.StatusAccepted,
	}, rbac.Requirement{Perm: rbac.PermVulnsScan, Scope: rbac.ScopeEnvironment},
		func(ctx context.Context, in *VulnScanJobPathInput) (*VulnScanCancelOutput, error) {
			return cancelVulnScanJob(ctx, d, in)
		})

	lim := &streamLimiter{max: d.MaxStreamsPerUser, open: map[string]int{}}
	r.Guarded(http.MethodGet, "/api/env/{envId}/vulns/scan/jobs/{jobId}/stream",
		rbac.Requirement{Perm: rbac.PermImagesRead, Scope: rbac.ScopeEnvironment},
		http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			serveVulnScanJobStream(w, req, d, lim)
		}))
}

func startVulnScan(ctx context.Context, d VulnScanDeps, limiter *intervalLimiter, in *StartVulnScanInput) (*StartVulnScanOutput, error) {
	p, env := httpx.PrincipalFrom(ctx), httpx.EnvFrom(ctx)
	if p == nil {
		return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
	}
	if env == nil || d.OnDemand == nil || d.Jobs == nil {
		return nil, vulnImagesUnavailable()
	}
	b := in.Body
	// A body that names no scope, or two, is refused before the limiter, so it does not use the person's slot.
	if !vulnScanOneScope(b) {
		return nil, httpx.Problem(http.StatusUnprocessableEntity, problemInvalidScope,
			"Name exactly one thing to scan: an image (with an optional platform), a stack, or all images of the environment.")
	}
	slot := string(p.Type) + ":" + p.ID + "/" + env.ID
	if !limiter.allow(slot, d.now()) {
		return nil, httpx.Problem(http.StatusTooManyRequests, problemTooManyRequests, vulnScanTooSoonDetail)
	}
	// The audit row keeps the request's values (the caller's address) but not its cancellation: a browser that closes must
	// not leave a started scan without its record.
	job, err := d.OnDemand.Start(context.WithoutCancel(ctx), vulnscan.StartRequest{
		EnvID: env.ID, Scope: vulnscan.ScanScope{Image: b.Image, Platform: b.Platform, Stack: b.Stack, All: b.All}, Force: b.Force,
		Owner: pullOwner(p), Actor: p.AuditActor(), IP: httpx.ClientIP(ctx), UserAgent: in.UserAgent,
	})
	if err != nil {
		// A start that began no scan (scanning off, nothing to scan, a scope the service refuses, too many running,
		// an audit failure) gives the person's slot back, as the body checks before the limiter do.
		limiter.forget(slot)
		if problem := vulnScanStartProblem(err); problem != nil {
			return nil, problem
		}
		return nil, vulnScanFailure(d, "start a scan", err)
	}
	return &StartVulnScanOutput{CacheControl: "no-store", Body: VulnScanStartedBody{JobID: job.ID, Items: len(job.Items)}}, nil
}

// vulnScanOneScope reports whether the body names exactly one scope, and a platform only with an image.
func vulnScanOneScope(b VulnScanStartBody) bool {
	n := 0
	for _, set := range []bool{b.Image != "", b.Stack != "", b.All} {
		if set {
			n++
		}
	}
	return n == 1 && (b.Platform == "" || b.Image != "")
}

// vulnScanStartProblem maps a refusal of the start to its problem, and answers nil for any other error.
func vulnScanStartProblem(err error) error {
	switch {
	case errors.Is(err, vulnscan.ErrScanningOff):
		return httpx.Problem(http.StatusConflict, problemScanningOff,
			"Scanning is off for this environment. Turn it on in the environment's scan settings to scan its images.")
	case errors.Is(err, vulnscan.ErrNothingToScan):
		return httpx.Problem(http.StatusUnprocessableEntity, problemNothingToScan, "This environment holds no image that matches what you asked to scan.")
	case errors.Is(err, vulnscan.ErrBadScope):
		return httpx.Problem(http.StatusUnprocessableEntity, problemInvalidScope,
			"That is not something to scan. Name an image ID or reference (with an optional platform), a stack, or all images of the environment.")
	case errors.Is(err, jobs.ErrTooMany):
		return httpx.TooManyJobs(problemTooManyScans, "You already have the most scans running at once. Wait for one to finish.")
	case errors.Is(err, jobs.ErrNotRecorded):
		// The hub has logged it, and it is no fault of the scan service. The start helper words the answer (D-08).
		return httpx.Problem(http.StatusServiceUnavailable, problemJobsUnavail, "Scans are not available right now.")
	}
	return nil
}

func getVulnScanJob(_ context.Context, d VulnScanDeps, in *VulnScanJobPathInput) (*VulnScanJobOutput, error) {
	if d.Jobs == nil {
		return nil, httpx.Problem(http.StatusServiceUnavailable, problemJobsUnavail, "Scans are not available right now.")
	}
	job, ok := d.Jobs.Get(in.JobID)
	if !ok || !vulnScanJobOf(job, in.EnvID) {
		return nil, httpx.Problem(http.StatusNotFound, problemVulnScanJobNotFound, vulnScanJobGone)
	}
	return &VulnScanJobOutput{CacheControl: "no-store", Body: vulnScanJobBody(job)}, nil
}

// cancelVulnScanJob asks a running scan of this environment to stop. The job's context ends: a waiting image leaves the
// queue, and one already running on an agent finishes and is stored (vulnscan.OnDemand).
func cancelVulnScanJob(_ context.Context, d VulnScanDeps, in *VulnScanJobPathInput) (*VulnScanCancelOutput, error) {
	if d.Jobs == nil {
		return nil, httpx.Problem(http.StatusServiceUnavailable, problemJobsUnavail, "Scans are not available right now.")
	}
	gone := httpx.Problem(http.StatusNotFound, problemVulnScanJobNotFound, vulnScanJobGone)
	job, ok := d.Jobs.Get(in.JobID)
	if !ok || !vulnScanJobOf(job, in.EnvID) {
		return nil, gone
	}
	switch err := d.Jobs.Cancel(in.JobID); {
	case errors.Is(err, jobs.ErrFinished):
		return nil, httpx.Problem(http.StatusConflict, problemJobFinished, "This scan has already ended.")
	case errors.Is(err, jobs.ErrNotFound):
		return nil, gone
	case err != nil:
		return nil, vulnScanFailure(d, "cancel a scan", err)
	}
	return &VulnScanCancelOutput{CacheControl: "no-store", Body: VulnScanCancelBody{JobID: in.JobID}}, nil
}

// serveVulnScanJobStream follows one scan through the shared job stream: the job as it stands, an item frame for each image as
// it changes and a done frame at the end, resumed from Last-Event-ID. Only a scan of this environment can be followed; any
// other job is the same 404 as one that is gone. The scan does not depend on the stream: closing it stops nothing.
func serveVulnScanJobStream(w http.ResponseWriter, req *http.Request, d VulnScanDeps, lim *streamLimiter) {
	ctx := req.Context()
	p, env := httpx.PrincipalFrom(ctx), httpx.EnvFrom(ctx)
	if p == nil || env == nil {
		writeJSONProblem(w, http.StatusInternalServerError, "", "internal error")
		return
	}
	if d.Jobs == nil {
		writeJSONProblem(w, http.StatusServiceUnavailable, problemJobsUnavail, "Scans are not available right now.")
		return
	}
	jobID := chi.URLParam(req, "jobId")
	if job, ok := d.Jobs.Get(jobID); !ok || !vulnScanJobOf(job, env.ID) {
		writeJSONProblem(w, http.StatusNotFound, problemVulnScanJobNotFound, vulnScanJobGone)
		return
	}
	serveJobStream(w, req, jobStream{
		Hub: d.Jobs, JobID: jobID, Key: string(p.Type) + ":" + p.ID, Limiter: lim, What: "scan",
		GoneType: problemVulnScanJobNotFound, GoneDetail: vulnScanJobGone, TooManyType: problemTooManyStreams,
		Heartbeat: d.Heartbeat, MaxLifetime: d.MaxLifetime, Log: d.log(),
		Snapshot: func(j jobs.Job) any { return vulnScanJobBody(j) },
		Encode: func(ev jobs.Event) (any, bool) {
			switch {
			case ev.Type == jobs.EventItem && ev.Item != nil:
				return vulnScanItemBody(*ev.Item), true
			case ev.Type == jobs.EventDone && ev.Job != nil:
				return vulnScanJobBody(*ev.Job), true
			}
			return nil, false
		},
	})
}
