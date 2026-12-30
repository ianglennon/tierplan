// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"

	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/updates"
)

// Updating a workload in one click (plan 12-15, IMG-06, D-05, D-07, D-10, D-13). The request names the workload and the
// digest the confirm showed; the server asks the registry again, refuses if the digest moved, and deploys the digest it
// read itself, never the one in the request.

const (
	problemUpdateMoved       = "update_moved"
	problemNothingToUpdate   = "nothing_to_update"
	problemNotUpdatable      = "not_updatable"
	problemUpdateJobNotFound = "update_job_not_found"
	problemUpdateCheckFailed = "update_check_failed"
	// problemPreviouslyFailed: an update to the newest version failed before, and the request did not ask to try it again (force).
	problemPreviouslyFailed = "previously_failed"

	updateJobGone = "This update is no longer being followed. Updates are kept for 10 minutes after they end."
)

// UpdateRunRequest names the workload to update and what the person confirmed.
type UpdateRunRequest struct {
	Kind   string            `json:"kind" enum:"service,container,stack" doc:"service for a swarm service (a service of a stack TierPlan manages is updated through a new revision of that stack), container for a plain container made with docker run (a container of a stack TierPlan manages is updated through that stack, one of a Compose project TierPlan does not manage is refused with not_updatable compose_unmanaged and a task container of a swarm service with task_container), stack for every service of a stack TierPlan manages that has an update available, leaving out the skipped and ignored ones"`
	Name   string            `json:"name" minLength:"1" maxLength:"255" doc:"The service's or container's name, or the stack's name for kind stack"`
	Force  bool              `json:"force,omitempty" doc:"True when a person chooses to try again, for this one service or container, a version whose update failed before (Update anyway). Without it such a workload is refused with 409 previously_failed and nothing is changed. It is ignored for a workload that has no failed update, and for kind stack, which never retries a failed version"`
	Expect map[string]string `json:"expect,omitempty" maxProperties:"100" doc:"For each service name (the compose service name on a standalone host; the container's name for kind container), the digest the confirm showed. The server compares it with what the registry says now and refuses with 409 update_moved when they differ; it never deploys a digest from the request"`
	// VulnOverride is a person's reasoned override of the vulnerability gate for this one update (D-14). It is request scoped: it
	// reaches the gate with the request and is kept nowhere. A bulk update never carries one (D-24).
	VulnOverride *VulnOverrideBody `json:"vulnOverride,omitempty" required:"false" doc:"Left out unless a person overrides a vulnerability refusal for this one update: why they accept the risk and the content keys the refusal named. Needs vulns.override on the environment and an environment that allows overrides; refused before anything starts with 403 vuln_override_forbidden, 409 vuln_override_not_allowed, 422 vuln_override_reason or 422 vuln_override_keys. It is judged again by the gate when the update holds the lock, and it is stored nowhere: not in the job, the run or the memory of a failed version. A bulk update takes none"`
}

// UpdateRunInput is the path and body of the update route.
type UpdateRunInput struct {
	EnvironmentPathInput
	JobStartParams
	IdempotencyParams
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	Body      UpdateRunRequest
}

// UpdateRunBody is the answer of an update that started.
type UpdateRunBody struct {
	httpx.JobLink
	JobID   string `json:"jobId" doc:"The update's job: follow it at GET /api/env/{envId}/update-jobs/{jobId} or its stream. For a stack, or a service of a stack TierPlan manages, the job is the stack's own deploy: follow it at GET /api/env/{envId}/stacks/{stackId}/deploys/{jobId}"`
	StackID string `json:"stackId,omitempty" doc:"Left out unless set: the stack whose new revision the update deploys. The job is then the stack's deploy job"`
	JobOutcome
}

// UpdateRunOutput wraps UpdateRunBody for huma.
type UpdateRunOutput struct {
	httpx.JobLocation
	JobReplay
	Status       int
	CacheControl string `header:"Cache-Control"`
	Body         UpdateRunBody
}

// UpdateJobPathInput is the path of a job of an update.
type UpdateJobPathInput struct {
	EnvironmentPathInput
	JobID string `path:"jobId" doc:"The update's job ID"`
}

// UpdateJobBody is the job of an image update, as the console shows it.
type UpdateJobBody struct {
	ID         string               `json:"id" doc:"The job ID"`
	RunID      string               `json:"runId" doc:"The update's run, kept after the job leaves the server's history"`
	Request    *UpdateRunRequest    `json:"request,omitempty" doc:"Left out unless set: the request a person started this update with, without any override. Send it again with vulnOverride to override a vulnerability refusal. A bulk update, and a service or stack the update deployed as a revision of its stack (see updateRequest on that stack's deploy job), have none"`
	Kind       string               `json:"kind" enum:"service,container,stack,bulk" doc:"What is updated; bulk for the job of a bulk update of several workloads of the environment, whose items are those workloads in order and a summary (see POST /api/fleet/updates/run)"`
	Workload   string               `json:"workload" doc:"The service's, container's or stack's name"`
	FromDigest string               `json:"fromDigest" doc:"The digest it ran"`
	ToDigest   string               `json:"toDigest" doc:"The digest it is updated to, as the server read it from the registry"`
	StartedBy  string               `json:"startedBy" doc:"Who started the update, as a name"`
	Bulk       string               `json:"bulk,omitempty" doc:"Left out unless set: the bulk update this one belongs to"`
	State      string               `json:"state" enum:"running,done,partial,failed,cancelled" doc:"running until every step has ended, then done when every step is"`
	CreatedAt  string               `json:"createdAt" doc:"When the job started, RFC 3339 UTC"`
	FinishedAt string               `json:"finishedAt" doc:"When the job ended, RFC 3339 UTC, empty while it runs"`
	Items      []StackJobItemBody   `json:"items" doc:"The steps, in the order they run: check, pull, update, wait and, when the image has a health check, health"`
	Output     []StackJobOutputLine `json:"output" doc:"The output log, oldest first"`
	RunState   string               `json:"runState,omitempty" enum:"queued,running,done,failed,rolled_back,rollback_failed" doc:"Left out unless the run can be read: how the update's run stands. The steps cannot tell a rollback that happened from a restore that found nothing to put back; this does. rolled_back means the previous version was put back, failed that it was not (the update failed before it changed anything, or was cut off by a restart that left the workload as it was)"`
	RunReason  string               `json:"runReason,omitempty" doc:"Left out unless set: why the run ended as it did, in TierPlan's codes (for example server_restarted)"`
}

// UpdateJobOutput wraps UpdateJobBody for huma.
type UpdateJobOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         UpdateJobBody
}

// NewManagedStackLookup answers the applier's question of whether the environment manages a stack: it has a record of it.
func NewManagedStackLookup(repo stackops.Repo) func(ctx context.Context, envID, stackID string) (bool, error) {
	return func(ctx context.Context, envID, stackID string) (bool, error) {
		_, err := repo.Stack(ctx, envID, stackID)
		switch {
		case err == nil:
			return true, nil
		case errors.Is(err, stackops.ErrStackNotFound):
			return false, nil
		}
		return false, err
	}
}

func registerUpdateRun(r *httpx.Router, d UpdatesDeps) {
	if d.Heartbeat <= 0 {
		d.Heartbeat = defaultHeartbeat
	}
	if d.MaxLifetime <= 0 {
		d.MaxLifetime = defaultMaxStreamLifetime
	}
	if d.MaxStreamsPerUser <= 0 {
		d.MaxStreamsPerUser = defaultMaxStreams
	}
	registerStart(r, d.Starts, huma.Operation{
		OperationID: "runImageUpdate", Method: http.MethodPost, Path: "/api/env/{envId}/updates/run",
		DefaultStatus: http.StatusAccepted,
		Summary:       "Update a service to its newer image",
		Description: "Asks the registry for the digest of the service's tag now, refuses with 409 update_moved (and the refreshed digest) when it is not the one in expect, " +
			"then updates the service to it as a job and answers, without wait, 202 with the job's jobId and its statusUrl (GET /api/jobs/{jobId}, also the Location header; Retry-After says how long to wait before the first poll): the image is pulled on the nodes that run its tasks, the service is changed in nothing but its image, and the update waits for the new tasks to run. " +
			"The digest deployed is always the one the server read. 409 operation_locked when another operation holds the environment, 409 nothing_to_update when the service runs the newest version already, " +
			"409 not_updatable (code agent, job_mode, managed_by_stack, pinned_in_file, not_from_registry, compose_unmanaged, task_container, ambiguous_name or own_service: TierPlan runs in the service, or in the stack or Compose project the update would deploy, and is updated in Settings > About), 409 update_check_failed when the registry could not be asked, 409 previously_failed when an update to this version failed before and the request does not carry force, 404 not_found when the service is not there. " +
			"force true is a person's choice to try that version again, for this one service or container: it is ignored for a workload that has no failed update and for kind stack, and it needs the same permissions as any update. A forced update that works forgets the failure. A version whose pull failed (nothing was changed) is retried the same way. " +
			"A service of a stack TierPlan manages, and kind stack (every service of the stack with an update available, leaving out the skipped and ignored ones), are updated as a new revision of the stack instead: the revision is the newest good one with only those services' images changed, deployed in the stack's own job, so History, roll back and drift stay right. " +
			"The answer then carries the stackId and the job is followed at GET /api/env/{envId}/stacks/{stackId}/deploys/{jobId}. A stack from a git repository keeps its commit and its automatic deploys. A stack that was only found on the engine is 409 adopt_first, and one TierPlan runs in is 409 not_updatable with own_service. Needs stacks.deploy as well for a stack. " +
			"A plain container (kind container) is recreated with the same settings and the new image: the replacement is created first, so a refusal changes nothing, then the old container is stopped and renamed, the replacement takes its name and starts, and only when it runs (and is healthy, when it has a health check) is the old container removed, without its volumes. If the replacement does not come up it is removed and the old container is put back and started. A container of a Compose project TierPlan does not manage is 409 not_updatable compose_unmanaged (adopt the stack first); a container name that more than one node of the environment has is 409 not_updatable ambiguous_name (nothing is changed on any node; rename one of the containers); a container of a stack TierPlan manages is updated as that stack's service. A container needs containers.control as well. " +
			"When a service or container update fails after the engine was changed, TierPlan puts the previous version back itself and the run ends rolled_back (or rollback_failed when that failed too); the digest that failed is then not offered again until the tag points at another. " +
			stackJobLimits +
			"503 jobs_unavailable with Retry-After when the job cannot be recorded: nothing is updated, and a revision made for a stack's update reads failed. " +
			"Audited as image.updated, or image.update_failed (and image.update_rolled_back when the previous version was put back) when it ends. Needs services.control (Operator) on the environment.",
		Tags: []string{"environments"},
	}, rbac.Requirement{Perm: rbac.PermServicesControl, Scope: rbac.ScopeEnvironment},
		func(ctx context.Context, in *UpdateRunInput) (*UpdateRunOutput, error) {
			p, env := httpx.PrincipalFrom(ctx), httpx.EnvFrom(ctx)
			if p == nil || env == nil {
				return nil, huma.Error500InternalServerError("internal error")
			}
			body, err := runImageUpdate(ctx, d, p, env, in)
			if err != nil {
				return nil, err
			}
			return &UpdateRunOutput{CacheControl: "no-store", Body: body}, nil
		})
	httpx.Register(r, huma.Operation{
		OperationID: "getImageUpdateJob", Method: http.MethodGet, Path: "/api/env/{envId}/update-jobs/{jobId}",
		Summary: "An image update's job",
		Description: "The job of an image update as it stands: its steps and output. Anyone who may read the environment may read it. " +
			"A job that is not an update of this environment, or that has left the server's history, is 404 update_job_not_found.",
		Tags: []string{"environments"},
	}, rbac.Requirement{Perm: rbac.PermEnvironmentsRead, Scope: rbac.ScopeEnvironment},
		func(ctx context.Context, in *UpdateJobPathInput) (*UpdateJobOutput, error) {
			env := httpx.EnvFrom(ctx)
			if env == nil {
				return nil, huma.Error500InternalServerError("internal error")
			}
			hub := d.hub()
			if hub == nil {
				return nil, httpx.Problem(http.StatusServiceUnavailable, problemJobsUnavail, "Updates are not available right now.")
			}
			job, ok := hub.Get(in.JobID)
			if !ok || job.Kind != updates.JobKind || job.EnvID != env.ID {
				return nil, httpx.Problem(http.StatusNotFound, problemUpdateJobNotFound, updateJobGone)
			}
			return &UpdateJobOutput{CacheControl: "no-store", Body: d.withRun(ctx, updateJobBody(job, outputOf(hub, job.ID)))}, nil
		})

	lim := &streamLimiter{max: d.MaxStreamsPerUser, open: map[string]int{}}
	r.Guarded(http.MethodGet, "/api/env/{envId}/update-jobs/{jobId}/stream",
		rbac.Requirement{Perm: rbac.PermEnvironmentsRead, Scope: rbac.ScopeEnvironment},
		http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			serveUpdateJobStream(w, req, d, lim)
		}))
}

// hub is the jobs hub the applier runs its jobs in, nil when updates are not wired.
func (d UpdatesDeps) hub() *jobs.Hub {
	if d.Applier == nil {
		return nil
	}
	return d.Applier.Jobs
}

// runImageUpdate starts the update of a service and answers its job.
func runImageUpdate(ctx context.Context, d UpdatesDeps, p *rbac.Principal, env *httpx.Env, in *UpdateRunInput) (UpdateRunBody, error) {
	if d.Applier == nil {
		return UpdateRunBody{}, httpx.Problem(http.StatusServiceUnavailable, problemJobsUnavail, "Updates are not available right now.")
	}
	// The first check of an override (D-15), for every kind, before anything is looked up or started: a person who could never be
	// honoured is told at once. The gate checks again when the update holds the lock.
	if err := checkVulnOverride(ctx, d.Checker, d.Applier.Scan, p, env.ID, in.Body.VulnOverride); err != nil {
		return UpdateRunBody{}, err
	}
	// A stack, and a service of a stack TierPlan manages, are updated through a revision of that stack (plan 12-18).
	switch in.Body.Kind {
	case "container":
		return runContainerUpdate(ctx, d, p, env, in)
	case "stack":
		// An update of a whole stack never retries a failed version, whatever the request says (D-14).
		return runStackUpdate(ctx, d, p, env, in, stackUpdateRun{Stack: in.Body.Name, VulnOverride: in.Body.VulnOverride.gate()})
	case "service":
		stackID, err := d.Applier.ManagedStackOf(ctx, env.ID, in.Body.Name)
		switch {
		case errors.Is(err, updates.ErrWorkloadGone):
			return UpdateRunBody{}, workloadGone("service")
		case err != nil:
			return UpdateRunBody{}, updateRunProblem(d, env, err)
		case stackID != "":
			return runStackUpdate(ctx, d, p, env, in, stackUpdateRun{StackID: stackID, Services: []string{strings.TrimPrefix(in.Body.Name, "/")}, Force: in.Body.Force, VulnOverride: in.Body.VulnOverride.gate()})
		}
	}
	jobID, err := d.Applier.Start(ctx, updates.Request{
		EnvID: env.ID, EnvName: env.Name, Kind: in.Body.Kind, Name: in.Body.Name, Expect: in.Body.Expect, Force: in.Body.Force,
		Actor: p.AuditActor(), IP: httpx.ClientIP(ctx), UserAgent: in.UserAgent, Owner: stackJobOwner(p),
		VulnOverride: in.Body.VulnOverride.gate(), Principal: p, Echo: updateEcho(in.Body),
	})
	if err != nil {
		return UpdateRunBody{}, updateRunProblem(d, env, err)
	}
	return UpdateRunBody{JobID: jobID}, nil
}

// updateContainerNeedsControl is the 403 for someone who may update services but not control containers.
const updateContainerNeedsControl = "Updating a container recreates it, which needs the permission to control containers here."

// runContainerUpdate starts the update of a plain container and answers its job. Recreating a container is a container action, so
// containers.control is checked beside the route's services.control. A container of a stack TierPlan manages is updated as that
// stack's service (which needs stacks.deploy as well); a container of a Compose project TierPlan does not manage, and a task
// container of a swarm service, are refused before anything is written.
func runContainerUpdate(ctx context.Context, d UpdatesDeps, p *rbac.Principal, env *httpx.Env, in *UpdateRunInput) (UpdateRunBody, error) {
	if d.Checker == nil {
		return UpdateRunBody{}, httpx.Problem(http.StatusServiceUnavailable, problemJobsUnavail, "Updates are not available right now.")
	}
	dec := d.Checker.Check(ctx, p, rbac.Require(rbac.PermContainersControl), env.ID)
	if dec.Err != nil {
		return UpdateRunBody{}, snapshotProblem(d.log(), env.ID, dec.Err)
	}
	if !dec.Allowed {
		return UpdateRunBody{}, httpx.Problem(http.StatusForbidden, "", updateContainerNeedsControl)
	}
	c, err := d.Applier.FindContainer(ctx, env.ID, in.Body.Name)
	switch {
	case errors.Is(err, updates.ErrWorkloadGone):
		return UpdateRunBody{}, workloadGone("container")
	case err != nil:
		return UpdateRunBody{}, updateRunProblem(d, env, err)
	case c.StackID != "":
		// A container of a managed stack is that stack's service: its update is a revision of the stack.
		if d.Stacks.Store == nil {
			return UpdateRunBody{}, httpx.Problem(http.StatusServiceUnavailable, problemJobsUnavail, "Updates are not available right now.")
		}
		st, serr := d.Stacks.repo().Stack(ctx, env.ID, c.StackID)
		switch {
		case errors.Is(serr, stackops.ErrStackNotFound), serr == nil && (st.Name != c.Workload.Stack || c.Service == ""):
			return UpdateRunBody{}, updateRunProblem(d, env, &updates.NotUpdatableError{Code: updates.NotUpdatableComposeUnmanaged})
		case serr != nil:
			return UpdateRunBody{}, stackLookupProblem(d.Stacks, env.ID, serr)
		}
		return runStackUpdate(ctx, d, p, env, in, stackUpdateRun{StackID: c.StackID, Services: []string{c.Service}, Force: in.Body.Force, VulnOverride: in.Body.VulnOverride.gate()})
	}
	jobID, err := d.Applier.Start(ctx, updates.Request{
		EnvID: env.ID, EnvName: env.Name, Kind: "container", Name: in.Body.Name, Expect: in.Body.Expect, Force: in.Body.Force,
		Actor: p.AuditActor(), IP: httpx.ClientIP(ctx), UserAgent: in.UserAgent, Owner: stackJobOwner(p),
		VulnOverride: in.Body.VulnOverride.gate(), Principal: p, Echo: updateEcho(in.Body),
	})
	if errors.Is(err, updates.ErrWorkloadGone) {
		return UpdateRunBody{}, workloadGone("container")
	}
	if err != nil {
		return UpdateRunBody{}, updateRunProblem(d, env, err)
	}
	return UpdateRunBody{JobID: jobID}, nil
}

// updateRunProblem words why an update was not started.
func updateRunProblem(d UpdatesDeps, env *httpx.Env, err error) error {
	var (
		moved     *updates.MovedError
		locked    *updates.LockedError
		notUpdate *updates.NotUpdatableError
		failed    *updates.CheckFailedError
		previous  *updates.PreviouslyFailedError
	)
	switch {
	case errors.As(err, &previous):
		return previouslyFailedProblem(previous)
	case errors.As(err, &moved):
		details := make([]*huma.ErrorDetail, 0, len(moved.Items))
		for _, it := range moved.Items {
			details = append(details, &huma.ErrorDetail{
				Location: "items", Message: it.Service,
				Value: map[string]string{"service": it.Service, "fromDigest": it.FromDigest, "toDigest": it.ToDigest},
			})
		}
		return &huma.ErrorModel{
			Type: problemUpdateMoved, Title: http.StatusText(http.StatusConflict), Status: http.StatusConflict,
			Detail: "A newer version appeared since you confirmed. Review it and confirm again.", Errors: details,
		}
	case errors.As(err, &locked):
		return operationLocked(env.Name, locked.Holder)
	case errors.Is(err, updates.ErrNothingToUpdate):
		return httpx.Problem(http.StatusConflict, problemNothingToUpdate, "It already runs the newest version.")
	case errors.As(err, &notUpdate):
		detail := "This can't be updated here."
		switch notUpdate.Code {
		case updates.NotUpdatableAmbiguousName:
			detail = ambiguousNameDetail(notUpdate.Name)
		case updates.NotUpdatableOwn:
			detail = ownUpdateDetail
		}
		return &huma.ErrorModel{
			Type: problemNotUpdatable, Title: http.StatusText(http.StatusConflict), Status: http.StatusConflict,
			Detail: detail, Errors: []*huma.ErrorDetail{{Location: "code", Message: notUpdate.Code}},
		}
	case errors.As(err, &failed):
		return &huma.ErrorModel{
			Type: problemUpdateCheckFailed, Title: http.StatusText(http.StatusConflict), Status: http.StatusConflict,
			Detail: "The registry could not be asked for the newest version, so nothing was changed.",
			Errors: []*huma.ErrorDetail{{Location: "reason", Message: string(failed.Reason)}},
		}
	case errors.Is(err, updates.ErrWorkloadGone):
		return workloadGone("service")
	case errors.Is(err, updates.ErrUnsupportedKind):
		return httpx.Problem(http.StatusUnprocessableEntity, "", "That kind of workload can't be updated yet.")
	case errors.Is(err, jobs.ErrTooMany):
		return httpx.TooManyJobs(problemTooManyDeploys, "You already have 5 jobs running. Wait for one to finish.")
	case errors.Is(err, jobs.ErrNotRecorded):
		// Not the environment's fault, so it is not logged as one. The start helper words the answer (D-08).
		return httpx.Problem(http.StatusServiceUnavailable, problemJobsUnavail, "Updates are not available right now.")
	}
	return snapshotProblem(d.log(), env.ID, err)
}

// ownUpdateDetail is the sentence for the service TierPlan runs in and the stack that holds it (D-55).
const ownUpdateDetail = "TierPlan runs in this service or in its stack, so it isn't updated from here. To update TierPlan, open Settings > About. Nothing was changed."

// ambiguousNameDetail is the sentence for a container name that more than one node has.
func ambiguousNameDetail(name string) string {
	return name + " is the name of a container on more than one node, so TierPlan can't tell which one to update. Nothing was changed. Rename one of them and try again."
}

// previouslyFailedProblem is the 409 for an update to a version that failed before, when the request did not ask for it again. The
// reason of the failure is in errors[0]. A pull that failed changed nothing and rolled nothing back, and the sentence says so.
func previouslyFailedProblem(e *updates.PreviouslyFailedError) error {
	detail := "An update to this version failed before and was not tried again. Use Update anyway to try it again."
	var details []*huma.ErrorDetail
	if e.Failure != nil {
		details = []*huma.ErrorDetail{{Location: "reason", Message: e.Failure.Reason}}
		if e.Failure.Reason == updates.ReasonPullFailed {
			detail = "The image could not be pulled last time, so nothing was changed. Use Update anyway to try it again."
		}
	}
	return &huma.ErrorModel{
		Type: problemPreviouslyFailed, Title: http.StatusText(http.StatusConflict), Status: http.StatusConflict, Detail: detail, Errors: details,
	}
}

// withRun adds how the job's run stands, read from the run's record. A run that cannot be read leaves the body as it is, and the
// console goes by the steps.
func (d UpdatesDeps) withRun(ctx context.Context, b UpdateJobBody) UpdateJobBody {
	if b.RunID == "" || d.Applier == nil || d.Applier.Runs == nil {
		return b
	}
	run, err := d.Applier.Runs.Get(ctx, b.RunID)
	if err != nil {
		if ctx.Err() == nil && !errors.Is(err, sql.ErrNoRows) {
			d.log().Error("reading the run of an update job failed", "job", b.ID, "run", b.RunID, "error", err)
		}
		return b
	}
	b.RunState, b.RunReason = string(run.State), run.Reason
	return b
}

// updateJobBody turns a job of the hub into its body.
func updateJobBody(j jobs.Job, output []jobs.Output) UpdateJobBody {
	b := UpdateJobBody{
		ID: j.ID, RunID: j.Meta[updates.MetaRunID], Kind: j.Meta[updates.MetaKind], Workload: j.Meta[updates.MetaWorkload],
		FromDigest: j.Meta[updates.MetaFrom], ToDigest: j.Meta[updates.MetaTo], StartedBy: j.Meta[updates.MetaBy],
		Bulk: j.Meta[updates.MetaBulk], State: j.State, CreatedAt: rfc3339(j.CreatedAt), FinishedAt: rfc3339(j.FinishedAt),
		Items: make([]StackJobItemBody, 0, len(j.Items)), Output: make([]StackJobOutputLine, 0, len(output)),
	}
	b.Request = decodeUpdateRequest(j.ID, j.Meta[updates.MetaRequest])
	for _, it := range j.Items {
		b.Items = append(b.Items, stackJobItemBody(it))
	}
	for _, o := range output {
		b.Output = append(b.Output, stackJobOutputLine(o))
	}
	return b
}

// updateEcho is the request a job keeps so that a person can send it again: the body as it was sent, without the override
// (an override is request scoped and is stored with no job, run or memory of a failed version). A request that does not encode is
// left out.
func updateEcho(body UpdateRunRequest) string {
	body.VulnOverride = nil
	b, err := json.Marshal(body)
	if err != nil {
		return ""
	}
	return string(b)
}

// decodeUpdateRequest reads a job's kept request back. An empty value, and one that does not decode, answer nil (the latter is
// logged at debug); an override that somehow is there is not answered either.
func decodeUpdateRequest(jobID, raw string) *UpdateRunRequest {
	if raw == "" {
		return nil
	}
	var req UpdateRunRequest
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		slog.Debug("an update job's request does not decode and is left out", "job", jobID, "error", err)
		return nil
	}
	req.VulnOverride = nil
	return &req
}

// serveUpdateJobStream follows one update through the shared job stream: the job as it stands, a frame for each change and a
// done frame at the end, resumed from Last-Event-ID. Only an update job of this environment can be followed; any other is the
// same 404 as one that is gone. The update does not depend on the stream: closing it stops nothing.
func serveUpdateJobStream(w http.ResponseWriter, req *http.Request, d UpdatesDeps, lim *streamLimiter) {
	ctx := req.Context()
	p, env := httpx.PrincipalFrom(ctx), httpx.EnvFrom(ctx)
	if p == nil || env == nil {
		writeJSONProblem(w, http.StatusInternalServerError, "", "internal error")
		return
	}
	hub := d.hub()
	if hub == nil {
		writeJSONProblem(w, http.StatusServiceUnavailable, problemJobsUnavail, "Updates are not available right now.")
		return
	}
	jobID := chi.URLParam(req, "jobId")
	if job, ok := hub.Get(jobID); !ok || job.Kind != updates.JobKind || job.EnvID != env.ID {
		writeJSONProblem(w, http.StatusNotFound, problemUpdateJobNotFound, updateJobGone)
		return
	}
	serveJobStream(w, req, jobStream{
		Hub: hub, JobID: jobID, Key: string(p.Type) + ":" + p.ID, Limiter: lim, What: "update",
		GoneType: problemUpdateJobNotFound, GoneDetail: updateJobGone, TooManyType: problemTooManyStreams,
		Heartbeat: d.Heartbeat, MaxLifetime: d.MaxLifetime, Log: d.log(),
		Snapshot: func(j jobs.Job) any { return d.withRun(ctx, updateJobBody(j, outputOf(hub, j.ID))) },
		Encode: func(ev jobs.Event) (any, bool) {
			switch {
			case ev.Type == jobs.EventItem && ev.Item != nil:
				return stackJobItemBody(*ev.Item), true
			case ev.Type == jobs.EventOutput && ev.Output != nil:
				return stackJobOutputLine(*ev.Output), true
			case ev.Type == jobs.EventDone && ev.Job != nil:
				return d.withRun(ctx, updateJobBody(*ev.Job, outputOf(hub, ev.Job.ID))), true
			}
			return nil, false
		},
	})
}
