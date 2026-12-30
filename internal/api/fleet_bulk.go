// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"

	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/updates"
)

// Updating and skipping many workloads across the fleet in one action (plan 12-30, ENV-10, IMG-06, D-10, D-11, D-14, D-15). The
// request names the workloads and the environment of each; the server judges every one of them itself, for the caller and as it is
// now, and a workload that fails any test is named in the answer and does not stop the others. One job runs for each environment.
//
// The run takes an Idempotency-Key, one for all its jobs (D-18). A repeat starts nothing, and since no policy of the route
// names an environment, it is judged for each environment again: it says nothing of one the caller can no longer see.

const (
	// The reasons an item of a bulk request was not taken.
	bulkNoPermission   = updates.BulkNoPermission
	bulkNotSelectable  = "not_selectable"
	bulkOffline        = "offline"
	bulkLocked         = updates.BulkLocked
	bulkMoved          = updates.BulkMoved
	bulkNotUpdatable   = updates.BulkNotUpdatable
	bulkTooManyJobs    = "too_many_jobs"
	bulkNotRecorded    = "jobs_unavailable"
	bulkReasonsDocText = "no_permission: the caller may not do this to that workload there (or may not see the environment), or, in an update run, their session or API token ended before it got there. not_selectable: it is not an update that is available now (skipped, ignored, rolled back, up to date, running, gone). offline: the environment could not be read. locked: another operation holds the environment. moved: the newest version changed since it was confirmed. not_updatable: it is a kind of workload this does not update, with code saying why. too_many_jobs: the caller, or the API token it uses, already has the most jobs running. jobs_unavailable: nothing was started for that workload, because TierPlan could not record its job or, in an update run, could not check the caller's credential, ran out of time or was stopping before it got to its environment"
)

// fleetRunTimeout is the longest a fleet update run takes to judge and start its environments, which it does on a context
// of its own, not the request's: a run whose client has left goes on, so that the answer its Idempotency-Key keeps is about
// the environments as they are (D-18).
//
// For each environment a run makes a few database reads, one read of the engine or the cluster, which through an agent has
// up to 20 seconds when nothing is cached, and the write of the job's start, which has 5. The updates themselves run in the
// jobs and are not under this limit. fleetParallel environments are judged at once, so two minutes are at least four rounds
// of environments that each take all of that, and far more of healthy ones, which answer in well under a second. It is also
// the longest a repeat with the same key waits for the run.
const fleetRunTimeout = 2 * time.Minute

// FleetBulkItem names one workload and the environment it is in.
type FleetBulkItem struct {
	EnvID  string            `json:"envId" minLength:"1" maxLength:"128" doc:"The environment's ID"`
	Kind   string            `json:"kind" enum:"service,container" doc:"service for a swarm service, container for a standalone container"`
	Name   string            `json:"name" minLength:"1" maxLength:"255" doc:"The service's or container's name"`
	Expect map[string]string `json:"expect,omitempty" maxProperties:"100" doc:"For each service name (the compose service name for a container of a stack; the container's name otherwise), the digest the confirm showed. The server compares it with what the registry says now and skips the item as moved when they differ; it never deploys a digest from the request"`
}

// FleetBulkRunRequest is the body of POST /api/fleet/updates/run.
type FleetBulkRunRequest struct {
	Items []FleetBulkItem `json:"items" minItems:"1" maxItems:"500" doc:"The workloads to update, at most 500"`
}

// FleetBulkSkipItem names a workload without the digests, for skipping the version it is offered.
type FleetBulkSkipItem struct {
	EnvID string `json:"envId" minLength:"1" maxLength:"128" doc:"The environment's ID"`
	Kind  string `json:"kind" enum:"service,container" doc:"service for a swarm service, container for a standalone container"`
	Name  string `json:"name" minLength:"1" maxLength:"255" doc:"The service's or container's name"`
}

// FleetBulkSkipRequest is the body of POST /api/fleet/updates/skip.
type FleetBulkSkipRequest struct {
	Items []FleetBulkSkipItem `json:"items" minItems:"1" maxItems:"500" doc:"The workloads whose offered version is skipped, at most 500"`
}

// FleetBulkJob is the job that updates the workloads taken in one environment.
type FleetBulkJob struct {
	httpx.JobLink
	EnvID string `json:"envId" doc:"The environment's ID"`
	JobID string `json:"jobId" doc:"The job: follow it at its statusUrl, GET /api/jobs/{jobId}, or at GET /api/env/{envId}/update-jobs/{jobId} or its stream. Its items are the workloads, in the order they are updated, then a summary"`
}

// FleetBulkRefused is a workload that was not taken, and why.
type FleetBulkRefused struct {
	EnvID  string `json:"envId" doc:"The environment's ID"`
	Kind   string `json:"kind" enum:"service,container" doc:"service or container"`
	Name   string `json:"name" doc:"The workload's name"`
	Reason string `json:"reason" enum:"no_permission,not_selectable,offline,locked,moved,not_updatable,too_many_jobs,jobs_unavailable" doc:"Why it was not taken"`
	Code   string `json:"code,omitempty" doc:"For not_updatable, why in TierPlan's words (agent, job_mode, managed_by_stack, pinned_in_file, compose_unmanaged, task_container, ambiguous_name, own_service, workload_gone and the like)"`
}

// FleetBulkRunBody is the answer of POST /api/fleet/updates/run.
type FleetBulkRunBody struct {
	BulkID  string             `json:"bulkId" doc:"The ID that ties every audit entry of the selection together (detail bulk). Empty only in the answer to a repeat whose first answer TierPlan lost"`
	Jobs    []FleetBulkJob     `json:"jobs" doc:"One job for each environment that had workloads to update"`
	Skipped []FleetBulkRefused `json:"skipped" doc:"The workloads that were not taken, and why. Items the caller may not update in an environment they may not read are named no_permission, as an environment that does not exist is"`
}

// FleetBulkRunOutput wraps FleetBulkRunBody for huma: 202 when at least one job started, 200 when every workload was skipped (D-20).
// Each job has its own statusUrl and the answer sends no Location, because several jobs have no single status URL (D-22).
// A repeat of a request with an Idempotency-Key whose jobs have all ended is a 200 too, with the first answer (D-18).
type FleetBulkRunOutput struct {
	httpx.JobsRetryAfter
	JobReplay
	Status       int
	CacheControl string `header:"Cache-Control"`
	Body         FleetBulkRunBody
}

// FleetBulkRunInput is the request of POST /api/fleet/updates/run.
type FleetBulkRunInput struct {
	IdempotencyParams
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	Body      FleetBulkRunRequest
}

// FleetBulkSkipBody is the answer of POST /api/fleet/updates/skip.
type FleetBulkSkipBody struct {
	BulkID  string             `json:"bulkId" doc:"The ID that ties every audit entry of the selection together (detail bulk)"`
	Skipped int                `json:"skipped" minimum:"0" doc:"How many versions are skipped now, those that were skipped already included"`
	Refused []FleetBulkRefused `json:"refused" doc:"The workloads whose version was not skipped, and why"`
}

// FleetBulkSkipOutput wraps FleetBulkSkipBody for huma.
type FleetBulkSkipOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         FleetBulkSkipBody
}

// FleetBulkSkipInput is the request of POST /api/fleet/updates/skip.
type FleetBulkSkipInput struct {
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	Body      FleetBulkSkipRequest
}

// holdsEnvPerm reports whether the grants listed for each environment include perm on that environment.
func holdsEnvPerm(perEnv map[string][]rbac.Perm, id string, perm rbac.Perm) bool {
	return slices.Contains(perEnv[id], perm) || slices.Contains(perEnv[rbac.AllEnvironments], perm)
}

// bulkKey names a workload within an environment.
func bulkKey(kind, name string) string { return kind + "/" + strings.TrimPrefix(name, "/") }

// groupByEnv groups items by environment, in the order each environment first appears.
func groupByEnv[T any](items []T, envOf func(T) string) (order []string, groups map[string][]T) {
	groups = map[string][]T{}
	for _, it := range items {
		id := envOf(it)
		if _, seen := groups[id]; !seen {
			order = append(order, id)
		}
		groups[id] = append(groups[id], it)
	}
	return order, groups
}

// bulkEnvResult is what one environment's part of a request gave.
type bulkEnvResult struct {
	jobID   string
	skipped []FleetBulkRefused
}

// registerFleetBulk registers the fleet's bulk update and bulk skip routes.
func registerFleetBulk(r *httpx.Router, d UpdatesDeps) {
	registerFleetStart(r, d, huma.Operation{
		OperationID: "runFleetUpdates", Method: http.MethodPost, Path: "/api/fleet/updates/run",
		Summary: "Update the selected workloads across environments",
		Description: "Updates the chosen services and containers to the newest version of their image, in one action: one job for each environment, which takes the environment's operation lock once and updates its workloads one at a time, so a workload whose update fails is put back by itself and the job goes on with the next. " +
			"Every workload is judged by the server, for the caller, as it is now: the caller needs services.control on its environment (and containers.control for a container, and stacks.deploy for a service of a stack TierPlan manages, which is updated as its own 'update images' revision of that stack inside the job), " +
			"and only a workload whose update is available now is taken (a skipped, ignored, rolled back, running or held back one is not_selectable, and a rolled back version is never retried here). " +
			"Each workload's newest version is asked of the registry again when its turn comes, and one that moved since expect is skipped as moved. A workload that is not taken is named in skipped and the others go on. " +
			"While a job waits, its workloads read queued, then updating. At most 500 workloads. One bulk ID ties together the audit entries image.updated, image.update_failed and image.update_rolled_back of every workload, and each job ends with one image.bulk_updated entry. " +
			"Answers 202 when at least one job started, each job with its statusUrl at GET /api/jobs/{jobId} and a Retry-After header, and 200 with no job when every workload was skipped. " +
			"At most 5 jobs of one user run at once, and at most 3 for one API token: a token's run starts jobs in at most three environments, one less for each job the token already has running, " +
			"and the workloads of the other environments are too_many_jobs. Which environments are started is not promised. " +
			"503 jobs_unavailable with Retry-After when no job started because one could not be recorded; when other environments did start, the workloads of those that could not be recorded are skipped jobs_unavailable. " +
			"The route takes no wait: follow each job at its statusUrl. " +
			"Once the request is accepted the run goes on if the client disconnects, for at most 2 minutes, and less when TierPlan is stopping: the workloads of an environment it did not get to are skipped jobs_unavailable. " +
			"Open to every signed-in person; what they may update is judged for each workload. Reasons: " + bulkReasonsDocText + ".",
		Tags: []string{"fleet"}, DefaultStatus: http.StatusAccepted,
		Responses: map[string]*huma.Response{
			"200": {
				Description: "Nothing was started: every workload is named in skipped",
				Headers:     map[string]*huma.Param{"Cache-Control": {Schema: &huma.Schema{Type: "string"}}},
				Content: map[string]*huma.MediaType{"application/json": {
					Schema: r.API().OpenAPI().Components.Schemas.Schema(reflect.TypeFor[FleetBulkRunBody](), true, "FleetBulkRunBody"),
				}},
			},
			// Two success answers make huma leave out the default error answer it adds for one, so it is stated here.
			"default": {
				Description: "Error",
				Content: map[string]*huma.MediaType{"application/problem+json": {
					Schema: r.API().OpenAPI().Components.Schemas.Schema(reflect.TypeFor[huma.ErrorModel](), true, "ErrorModel"),
				}},
			},
		},
	})
	httpx.Register(r, huma.Operation{
		OperationID: "skipFleetUpdates", Method: http.MethodPost, Path: "/api/fleet/updates/skip",
		Summary: "Skip the offered version of the selected workloads across environments",
		Description: "Hides the version of its image each chosen service or container is offered now, until the tag points at a newer one, as skipping one does, for many at once. " +
			"Needs updates.manage (an Environment Admin) on each environment: a workload in an environment where the caller lacks it is refused no_permission and the others are skipped. " +
			"A workload that has no update available now is refused not_selectable. One audit entry image.update_skipped for each workload, all with the same bulk ID in the detail bulk. At most 500 workloads. " +
			"Open to every signed-in person; what they may skip is judged for each workload. Reasons: " + bulkReasonsDocText + ".",
		Tags: []string{"fleet"},
	}, rbac.SelfServiceWrite, func(ctx context.Context, in *FleetBulkSkipInput) (*FleetBulkSkipOutput, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		body, err := skipFleetUpdates(ctx, d, p, in)
		if err != nil {
			return nil, err
		}
		return &FleetBulkSkipOutput{CacheControl: "no-store", Body: body}, nil
	})
}

// fleetKeyDescription is what the Idempotency-Key does on the fleet run, where one key covers a job in each environment.
const fleetKeyDescription = " With an Idempotency-Key header the same request can be sent again, after a lost connection for one, and starts nothing twice: one key covers all jobs of the run. " +
	"While any of them runs, a repeat answers 409 job_running with the envId, jobId and statusUrl of each in jobs, and Retry-After. " +
	"Once all have ended, interrupted included, a repeat answers 200 with the first answer: the same jobs and the same skipped workloads. " +
	"The selection is not judged again, so to try again, the skipped workloads too, use a new key. " +
	"A repeat names only the environments you can see now: the jobs and the skipped workloads of the others are left out of it, those skipped as no_permission aside. " +
	"If TierPlan lost the first answer, that 200 has the jobs with their environments, and an empty bulkId and skipped list. " +
	"A repeat never answers 202, and every answer to one carries Idempotency-Replayed: true." +
	jobKeyOwnDescription

// registerFleetStart registers the fleet run with its Idempotency-Key. It runs a keyed start in the order registerStart
// does, without the wait, which the run does not offer (D-14).
func registerFleetStart(r *httpx.Router, d UpdatesDeps, op huma.Operation) {
	starts := d.Starts
	if starts == nil {
		starts = NewJobStarts(JobsDeps{})
	}
	route := op.Method + " " + op.Path
	describeKeyed(r, &op, fleetKeyDescription, "whose jobs have all ended", false)
	// Appended, so it runs after the policy, which httpx.Register puts in front.
	op.Middlewares = append(op.Middlewares, captureStart)

	httpx.Register(r, op, rbac.SelfServiceWrite, func(ctx context.Context, in *FleetBulkRunInput) (*FleetBulkRunOutput, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		slot := &waitSlot{waits: starts.deps.Waits, p: p}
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
			see := fleetSight(ctx, d, p)
			conflict := func(all []jobs.Job) error { return fleetRunning(r, see, all) }
			ended, err := starts.repeat(ctx, r, route, p, key, rec, JobStartParams{}, slot, conflict)
			if err != nil {
				return nil, asRepeat(err)
			}
			out, err := replayFleetRun(starts, see, rec, ended)
			return out, asRepeat(err)
		}
		// Held only while waiting for another request with the same key.
		slot.release()

		// One request for all environments of the run, so the hub counts the jobs of a token across them (D-22, D-23) and
		// records the one key with each of them.
		q := &jobs.Request{Key: key}
		if p.Token != nil {
			q.TokenID = p.Token.ID
		}
		runCtx, cancel := fleetRunContext(ctx, starts.deps.Waits.stopping, d.FleetRunTimeout)
		defer cancel()
		body, err := runFleetUpdates(runCtx, d, p, q, in)
		if err != nil {
			return nil, err
		}
		starts.saveAnswer(ctx, q, &body)
		out := &FleetBulkRunOutput{Status: http.StatusAccepted, CacheControl: "no-store", Body: body}
		if len(body.Jobs) == 0 {
			out.Status = http.StatusOK
		}
		return out, nil
	})
}

// fleetRunContext is the context of a fleet update run: the values of the request's, the caller and their address among
// them, without its cancellation. It ends after limit, fleetRunTimeout when that is zero, and at once when stopping is
// closed, so a run never holds up a stop of the server.
func fleetRunContext(ctx context.Context, stopping <-chan struct{}, limit time.Duration) (context.Context, context.CancelFunc) {
	if limit <= 0 {
		limit = fleetRunTimeout
	}
	run, cancel := context.WithTimeout(context.WithoutCancel(ctx), limit)
	select {
	case <-stopping:
		cancel()
	default:
		go func() {
			select {
			case <-stopping:
				cancel()
			case <-run.Done():
			}
		}()
	}
	return run, cancel
}

// fleetSight reports, for a repeat of a fleet run, whether the caller can see an environment now: the test the run itself
// makes before it says anything of one. It is stricter than the job route, which shows a session the jobs it started
// wherever they were. A check that cannot be made is an error, so that nothing is told or left out on a guess.
func fleetSight(ctx context.Context, d UpdatesDeps, p *rbac.Principal) func(envID string) (bool, error) {
	var perEnv map[string][]rbac.Perm
	seen := map[string]bool{}
	return func(envID string) (bool, error) {
		if v, ok := seen[envID]; ok {
			return v, nil
		}
		if d.Checker == nil {
			return false, keyUnchecked()
		}
		if perEnv == nil {
			_, perms, err := d.Checker.EffectivePermissions(ctx, p)
			if err != nil {
				d.log().Warn("could not check the permissions for a repeated bulk update", "error", err)
				return false, keyUnchecked()
			}
			perEnv = perms
		}
		_, readable, err := bulkEnv(ctx, d, perEnv, envID)
		// A disabled environment is still listed to those who may read it.
		if err != nil && !errors.Is(err, httpx.ErrEnvDisabled) {
			d.log().Warn("could not resolve an environment of a repeated bulk update", "environment", envID, "error", err)
			return false, keyUnchecked()
		}
		seen[envID] = readable
		return readable, nil
	}
}

// fleetRunning is the 409 of a repeated run while a job of it runs, one the caller cannot see included (D-18). It names the
// jobs of the environments the caller can see.
func fleetRunning(r *httpx.Router, see func(string) (bool, error), all []jobs.Job) error {
	var named []JobStartRef
	for _, job := range all {
		ok, err := see(job.EnvID)
		if err != nil {
			return err
		}
		if ok {
			named = append(named, JobStartRef{EnvID: job.EnvID, JobID: job.ID, StatusURL: r.JobStatusURL(job.ID)})
		}
	}
	return jobRunningProblem("", "", named)
}

// replayFleetRun is the 200 of a repeated run whose jobs have ended: the first answer, or without one the jobs on record
// (D-36), less what is of an environment the caller can no longer see. A workload skipped as no_permission stays: that is
// what a run tells someone who cannot see its environment, or names one that does not exist.
func replayFleetRun(starts *JobStarts, see func(string) (bool, error), rec jobs.RecordedKey, ended []jobs.Job) (*FleetBulkRunOutput, error) {
	var first FleetBulkRunBody
	recorded := rec.Answer != nil
	if recorded {
		if err := json.Unmarshal(rec.Answer, &first); err != nil {
			starts.deps.Log.Error("could not read the first answer of a start with an Idempotency-Key", "error", err)
			first, recorded = FleetBulkRunBody{}, false
		}
	}
	if !recorded {
		for _, job := range ended {
			first.Jobs = append(first.Jobs, FleetBulkJob{EnvID: job.EnvID, JobID: job.ID})
		}
	}
	body := FleetBulkRunBody{BulkID: first.BulkID, Jobs: []FleetBulkJob{}, Skipped: []FleetBulkRefused{}}
	for _, job := range first.Jobs {
		ok, err := see(job.EnvID)
		if err != nil {
			return nil, err
		}
		if ok {
			body.Jobs = append(body.Jobs, job)
		}
	}
	for _, s := range first.Skipped {
		ok := s.Reason == bulkNoPermission
		if !ok {
			var err error
			if ok, err = see(s.EnvID); err != nil {
				return nil, err
			}
		}
		if ok {
			body.Skipped = append(body.Skipped, s)
		}
	}
	return &FleetBulkRunOutput{JobReplay: JobReplay{Replayed: "true"}, Status: http.StatusOK, CacheControl: "no-store", Body: body}, nil
}

// bulkEnv resolves an environment of a request, as a person may know it: one that does not exist, or that the caller may not read,
// is the same answer as an environment the caller has no permission in.
func bulkEnv(ctx context.Context, d UpdatesDeps, perEnv map[string][]rbac.Perm, envID string) (*httpx.Env, bool, error) {
	if !holdsEnvPerm(perEnv, envID, rbac.PermEnvironmentsRead) || d.Stacks.Envs == nil {
		return nil, false, nil
	}
	env, err := d.Stacks.Envs.Resolve(ctx, envID)
	switch {
	case errors.Is(err, httpx.ErrEnvNotFound):
		return nil, false, nil
	case err != nil:
		return nil, true, err
	}
	return &env, true, nil
}

// bulkReadiness answers the problem to give when the bulk routes cannot run.
func (d UpdatesDeps) bulkReadiness() error {
	if d.Applier == nil || d.Updates == nil || d.Checker == nil {
		return httpx.Problem(http.StatusServiceUnavailable, problemJobsUnavail, "Updates are not available right now.")
	}
	return nil
}

// runFleetUpdates judges the items of a request and starts one bulk job for each environment that has some left, each for q.
func runFleetUpdates(ctx context.Context, d UpdatesDeps, p *rbac.Principal, q *jobs.Request, in *FleetBulkRunInput) (FleetBulkRunBody, error) {
	if err := d.bulkReadiness(); err != nil {
		return FleetBulkRunBody{}, err
	}
	bulkID, err := uuid.NewV7()
	if err != nil {
		return FleetBulkRunBody{}, httpx.Problem(http.StatusInternalServerError, "", "internal error")
	}
	_, perEnv, err := d.Checker.EffectivePermissions(ctx, p)
	if err != nil {
		return FleetBulkRunBody{}, snapshotProblem(d.log(), "", err)
	}
	order, groups := groupByEnv(in.Body.Items, func(it FleetBulkItem) string { return it.EnvID })

	ctx = jobs.WithRequest(ctx, q)

	results := make([]bulkEnvResult, len(order))
	var g errgroup.Group
	g.SetLimit(fleetParallel)
	for i, envID := range order {
		g.Go(func() error {
			results[i] = runFleetEnv(ctx, d, p, perEnv, in.UserAgent, bulkID.String(), envID, groups[envID])
			return nil
		})
	}
	_ = g.Wait()

	// A run in which nothing was started because a job could not be recorded is no answer about the workloads (D-08).
	if q.NotRecorded() && len(q.JobIDs()) == 0 {
		return FleetBulkRunBody{}, jobNotRecorded()
	}

	body := FleetBulkRunBody{BulkID: bulkID.String(), Jobs: []FleetBulkJob{}, Skipped: []FleetBulkRefused{}}
	for i, envID := range order {
		if results[i].jobID != "" {
			body.Jobs = append(body.Jobs, FleetBulkJob{EnvID: envID, JobID: results[i].jobID})
		}
		body.Skipped = append(body.Skipped, results[i].skipped...)
	}
	return body, nil
}

// runFleetEnv is runFleetUpdates for the items of one environment.
func runFleetEnv(ctx context.Context, d UpdatesDeps, p *rbac.Principal, perEnv map[string][]rbac.Perm, userAgent, bulkID, envID string, items []FleetBulkItem) bulkEnvResult {
	var res bulkEnvResult
	refuse := func(it FleetBulkItem, reason, code string) {
		res.skipped = append(res.skipped, FleetBulkRefused{EnvID: envID, Kind: it.Kind, Name: it.Name, Reason: reason, Code: code})
	}
	refuseAll := func(reason string) {
		for _, it := range items {
			refuse(it, reason, "")
		}
	}
	// cut reports that the run's time is over or the server is stopping. What a read made of an environment then says
	// nothing about it: its workloads were not reached, and are not called offline or anything else they may not be.
	cut := func() bool { return ctx.Err() != nil }
	refuseCut := func(list []FleetBulkItem) {
		d.log().Warn("a bulk update ran out of time or was stopped before it got to an environment", "environment", envID, "error", ctx.Err())
		for _, it := range list {
			refuse(it, bulkNotRecorded, "")
		}
	}
	env, readable, err := bulkEnv(ctx, d, perEnv, envID)
	switch {
	case err != nil && cut():
		refuseCut(items)
		return res
	case err != nil:
		d.log().Warn("could not resolve an environment of a bulk update", "environment", envID, "error", err)
		refuseAll(bulkOffline)
		return res
	case !readable || env == nil:
		refuseAll(bulkNoPermission)
		return res
	}

	// What the caller may do to each item here. A service of a stack TierPlan manages also needs stacks.deploy, which the applier
	// asks (BulkRequest.StackDeploy) once it knows which services those are.
	canControl := holdsEnvPerm(perEnv, envID, rbac.PermServicesControl)
	canContainers := holdsEnvPerm(perEnv, envID, rbac.PermContainersControl)
	var permitted []FleetBulkItem
	for _, it := range items {
		if !canControl || (it.Kind == fleetKindContainer && !canContainers) {
			refuse(it, bulkNoPermission, "")
			continue
		}
		permitted = append(permitted, it)
	}
	if len(permitted) == 0 {
		return res
	}

	// What the server sees now decides what can be taken, never what the client saw.
	selectable, err := bulkSelectable(ctx, d, envID)
	if cut() {
		refuseCut(permitted)
		return res
	}
	if err != nil {
		d.log().Warn("could not read an environment to update its workloads in bulk", "environment", envID, "error", err)
		for _, it := range permitted {
			refuse(it, bulkOffline, "")
		}
		return res
	}
	var taken []updates.BulkItem
	for _, it := range permitted {
		switch selectable[bulkKey(it.Kind, it.Name)] {
		case bulkTakeable:
			taken = append(taken, updates.BulkItem{Kind: it.Kind, Name: it.Name, Expect: it.Expect})
		case bulkHeldBack:
			refuse(it, bulkLocked, "")
		case bulkOwn:
			refuse(it, bulkNotUpdatable, updates.NotUpdatableOwn)
		default:
			refuse(it, bulkNotSelectable, "")
		}
	}
	if len(taken) == 0 {
		return res
	}

	req := updates.BulkRequest{
		EnvID: envID, EnvName: env.Name, BulkID: bulkID, Items: taken,
		Actor: p.AuditActor(), IP: httpx.ClientIP(ctx), UserAgent: userAgent, Owner: stackJobOwner(p),
		StackDeploy: holdsEnvPerm(perEnv, envID, rbac.PermStacksDeploy),
	}
	if d.Stacks.Store != nil && d.Stacks.Locks != nil {
		req.StackItem = bulkStackItem(d, p, env)
	}
	takenItems := func() []FleetBulkItem {
		list := make([]FleetBulkItem, 0, len(taken))
		for _, it := range taken {
			list = append(list, FleetBulkItem{Kind: it.Kind, Name: it.Name})
		}
		return list
	}
	// The run goes on without its client, so the credential is asked again before each start: one that was revoked or has
	// expired since the run was accepted starts nothing more.
	valid, err := httpx.StillAuthorizedErr(ctx)
	switch {
	case cut():
		refuseCut(takenItems())
		return res
	case err != nil:
		// The recheck has logged why.
		for _, it := range takenItems() {
			refuse(it, bulkNotRecorded, "")
		}
		return res
	case !valid:
		for _, it := range takenItems() {
			refuse(it, bulkNoPermission, "")
		}
		return res
	}
	jobID, skipped, err := d.Applier.StartBulk(ctx, req)
	switch {
	// A hub that closed starts nothing. A start that was refused, or that skipped everything, after the run was cut off
	// was judged on reads that were cut off with it.
	case errors.Is(err, jobs.ErrHubClosed), jobID == "" && cut():
		refuseCut(takenItems())
		return res
	case errors.Is(err, jobs.ErrTooMany):
		for _, it := range taken {
			refuse(FleetBulkItem{Kind: it.Kind, Name: it.Name}, bulkTooManyJobs, "")
		}
		return res
	case errors.Is(err, jobs.ErrNotRecorded):
		d.log().Warn("could not record a bulk image update, so it was not started", "environment", envID, "error", err)
		for _, it := range taken {
			refuse(FleetBulkItem{Kind: it.Kind, Name: it.Name}, bulkNotRecorded, "")
		}
		return res
	case err != nil:
		d.log().Warn("could not start a bulk image update", "environment", envID, "error", err)
		for _, it := range taken {
			refuse(FleetBulkItem{Kind: it.Kind, Name: it.Name}, bulkOffline, "")
		}
		return res
	}
	for _, s := range skipped {
		// A workload skipped beside a started job, by reads that may have been cut off, is one that was not reached.
		if cut() && s.Reason != bulkNoPermission {
			s.Reason, s.Code = bulkNotRecorded, ""
		}
		refuse(FleetBulkItem{Kind: s.Kind, Name: s.Name}, s.Reason, s.Code)
	}
	res.jobID = jobID
	return res
}

// The verdicts of bulkSelectable's answer.
const (
	bulkTakeable = "takeable"
	bulkHeldBack = "held_back"
	bulkOwn      = "own"
)

// bulkSelectable reads the environment's workloads as the fleet's Updates tab does and says, for each (kind and name), whether it
// can be updated now: bulkTakeable when an update is available and nothing is wrong with it, bulkOwn when TierPlan runs in it,
// bulkHeldBack when another operation holds the environment, and nothing else. It is the same rule as FleetUpdateItem.Selectable, which the server applies itself here.
func bulkSelectable(ctx context.Context, d UpdatesDeps, envID string) (map[string]string, error) {
	list, _, err := d.Updates.EnvVerdicts(ctx, envID)
	if err != nil {
		return nil, err
	}
	// A container of a managed stack reads "adopt first" without the stacks, so a failed read refuses the environment's items.
	known, err := readStackIDs(ctx, d.Store, envID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(list))
	for _, wv := range list {
		item := fleetUpdateItem(wv, known)
		key := bulkKey(item.Kind, item.Name)
		switch {
		case item.Update.Refusal == updates.NotUpdatableOwn:
			// Named with its reason rather than as not selectable: the person wants to update TierPlan.
			out[key] = bulkOwn
		case item.Selectable:
			out[key] = bulkTakeable
		case wv.Verdict.State == updates.StateBusy:
			out[key] = bulkHeldBack
		}
	}
	return out, nil
}

// bulkStackItem is the deploy of a stack's share of a bulk update, as the caller: it finds the stack TierPlan manages and updates the
// chosen services as one revision of it inside the bulk job.
func bulkStackItem(d UpdatesDeps, p *rbac.Principal, env *httpx.Env) func(context.Context, *jobs.Reporter, updates.StackItemInput) error {
	return func(ctx context.Context, r *jobs.Reporter, in updates.StackItemInput) error {
		st, err := d.Stacks.repo().Stack(ctx, in.EnvID, in.StackID)
		switch {
		case errors.Is(err, stackops.ErrStackNotFound):
			return &updates.BulkRefusal{Reason: bulkNotUpdatable, Code: updates.NotUpdatableComposeUnmanaged}
		case err != nil:
			return err
		}
		return bulkRefusalOf(updateStackImagesInJob(ctx, d.Stacks, d.Applier, p, env, st, in, r))
	}
}

// bulkRefusalOf turns the problem a stack update refused with into the refusal the bulk job records, and leaves any other error as
// it is. A problem of the server's own (5xx) is not a refusal.
func bulkRefusalOf(err error) error {
	if err == nil {
		return nil
	}
	var he *huma.ErrorModel
	if !errors.As(err, &he) || he.Status >= http.StatusInternalServerError {
		return err
	}
	code := func() string {
		if len(he.Errors) > 0 {
			return he.Errors[0].Message
		}
		return ""
	}
	switch he.Type {
	case problemUpdateMoved:
		return &updates.BulkRefusal{Reason: bulkMoved, Code: bulkMoved}
	case problemOperationLocked:
		return &updates.BulkRefusal{Reason: bulkLocked, Code: bulkLocked}
	case problemNothingToUpdate:
		return &updates.BulkRefusal{Reason: bulkNotUpdatable, Code: updates.CodeNothingToUpdate}
	case problemPreviouslyFailed:
		return &updates.BulkRefusal{Reason: bulkNotUpdatable, Code: updates.CodePreviouslyFail}
	case problemUpdateCheckFailed:
		return &updates.BulkRefusal{Reason: bulkNotUpdatable, Code: updates.CodeCheckFailed}
	case problemNotUpdatable:
		return &updates.BulkRefusal{Reason: bulkNotUpdatable, Code: code()}
	}
	return &updates.BulkRefusal{Reason: bulkNotUpdatable, Code: he.Type}
}

// skipFleetUpdates skips the offered version of each item the caller may, with one bulk ID on every audit entry. Each skip is its
// own transaction, so an item that fails on the server's side is refused as offline and the others go on.
func skipFleetUpdates(ctx context.Context, d UpdatesDeps, p *rbac.Principal, in *FleetBulkSkipInput) (FleetBulkSkipBody, error) {
	if d.Checker == nil {
		return FleetBulkSkipBody{}, httpx.Problem(http.StatusServiceUnavailable, "", "Update checks are not available on this server.")
	}
	if err := d.ignoresReady(); err != nil {
		return FleetBulkSkipBody{}, err
	}
	bulkID, err := uuid.NewV7()
	if err != nil {
		return FleetBulkSkipBody{}, httpx.Problem(http.StatusInternalServerError, "", "internal error")
	}
	_, perEnv, err := d.Checker.EffectivePermissions(ctx, p)
	if err != nil {
		return FleetBulkSkipBody{}, snapshotProblem(d.log(), "", err)
	}
	body := FleetBulkSkipBody{BulkID: bulkID.String(), Refused: []FleetBulkRefused{}}
	var mu sync.Mutex
	refuse := func(envID string, it FleetBulkSkipItem, reason string) {
		mu.Lock()
		defer mu.Unlock()
		body.Refused = append(body.Refused, FleetBulkRefused{EnvID: envID, Kind: it.Kind, Name: it.Name, Reason: reason})
	}
	order, groups := groupByEnv(in.Body.Items, func(it FleetBulkSkipItem) string { return it.EnvID })
	for _, envID := range order {
		_, readable, err := bulkEnv(ctx, d, perEnv, envID)
		switch {
		case err != nil:
			d.log().Warn("could not resolve an environment of a bulk skip", "environment", envID, "error", err)
			for _, it := range groups[envID] {
				refuse(envID, it, bulkOffline)
			}
			continue
		case !readable || !holdsEnvPerm(perEnv, envID, rbac.PermUpdatesManage):
			for _, it := range groups[envID] {
				refuse(envID, it, bulkNoPermission)
			}
			continue
		}
		for _, it := range groups[envID] {
			// The skip of a single workload, as its own route does it: the version is the one the last check found, read here.
			// An item that was skipped already counts: the first skip stands.
			_, err := skipImageUpdate(ctx, d, p, envID, &UpdateSkipInput{
				UserAgent: in.UserAgent, Body: UpdateSkipRequest{Kind: it.Kind, Name: it.Name, Bulk: bulkID.String()},
			})
			if err == nil {
				body.Skipped++
				continue
			}
			// Earlier items are saved already, each with its own audit row under this bulk ID: a failure of this one is
			// reported beside the others, never as the failure of the whole request.
			var he *huma.ErrorModel
			switch {
			case errors.As(err, &he) && he.Type == problemOperationLocked:
				refuse(envID, it, bulkLocked)
			case errors.As(err, &he) && he.Status < http.StatusInternalServerError:
				refuse(envID, it, bulkNotSelectable)
			default:
				d.log().Warn("could not skip a workload of a bulk skip", "environment", envID, "kind", it.Kind, "workload", it.Name, "error", err)
				refuse(envID, it, bulkOffline)
			}
		}
	}
	return body, nil
}
