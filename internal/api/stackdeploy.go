// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/ingress"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stacks"
	"github.com/ianglennon/tierplan/internal/stacks/convert"
)

const (
	// stackDeployJobKind is the Kind of a stack deploy in the jobs hub; a stop and a start are stack_stop and
	// stack_start (stacklifecycle.go).
	stackDeployJobKind = "stack_deploy"

	metaStackID   = "stackId"
	metaStackName = "stackName"
	metaMode      = "mode"
	metaStartedBy = "startedBy"
	// metaRevision is the revision a roll back restores and metaRecorded the revision the operation was recorded
	// as. A deploy has no metaRevision.
	metaRevision = "revision"
	metaRecorded = "recorded"
	// metaTrigger, metaOnBehalfOf and metaCommit are what an automatic deploy adds: what started it (poll or webhook),
	// the name of the user it ran for and the short commit it deploys. A deploy a person started has no metaTrigger or
	// metaOnBehalfOf.
	metaTrigger    = "trigger"
	metaOnBehalfOf = "onBehalfOf"
	metaCommit     = "commit"
	// metaRequest is the JSON of the request a person started a deploy with, without its override, so the console can send
	// it again with one (D-16 b). An automatic deploy and every operation but a deploy through the route have none.
	metaRequest = "request"
	// metaUpdateRequest is the same for an update the image update route started: the JSON of the person's UpdateRunRequest, without
	// its override (D-16 b).
	metaUpdateRequest = "updateRequest"

	deployModeDeploy   = "deploy"
	deployModeUpdate   = "update"
	deployModeRollback = "rollback"
	// deployModeRestore is a roll back to the deployed revision itself, made to put back what changed outside the
	// stack (D-23). It is the job's mode and the audit row's; the revision and its deploy row are a roll back's.
	deployModeRestore = "restore"

	problemDraftChanged             = "draft_changed"
	problemPinsInvalid              = "pins_invalid"
	problemServicesInvalid          = "services_invalid"
	problemConcurrentUnacknowledged = "concurrent_unacknowledged"
	problemNoPreviousVersion        = "no_previous_version"
	problemRevisionNotGood          = "revision_not_good"
	problemDeployedChanged          = "deployed_changed"
)

// StackDeployRequest is the body of POST .../deploys.
type StackDeployRequest struct {
	DraftVersion int64             `json:"draftVersion" minimum:"1" doc:"The version of the draft you reviewed and mean to deploy. If the draft moved since, the answer is 409 draft_changed and nothing is deployed"`
	Pins         map[string]string `json:"pins,omitempty" doc:"The images the review chose, by swarm service name (the review's pins). The deploy uses exactly these digests and asks no registry to choose or change one. The platforms of a looked-up image are the ones its review found, which the server remembers by repository and digest (an answer of none too) and asks the registry for, once, only when it no longer holds them (after a restart, say), so a registry that cannot answer then stops the deploy; a request never says a platform. Each is checked against what the server decides itself: a service that keeps its running digest must be sent that digest, and a looked-up one a sha256 digest of the repository its reference names; anything else is 422 pins_invalid. Left out, the deploy looks the images up itself"`
	Mode         string            `json:"mode,omitempty" enum:"deploy,update" doc:"deploy (the default), or update to move the services named in services to a newly looked-up digest"`
	Services     []string          `json:"services,omitempty" maxItems:"200" doc:"For mode update: the services to move, by the name in the compose file or by the swarm name"`
	// AcknowledgeConcurrent says the person saw what changed since the draft was started.
	AcknowledgeConcurrent bool `json:"acknowledgeConcurrent,omitempty" doc:"Set when the review answered concurrent and the person has seen what changed and wants to deploy the draft over it. Without it, a draft that started from an older revision than the newest good one is 409 concurrent_unacknowledged and nothing is deployed"`
	// VulnOverride is the person's reason to deploy images the vulnerability gate refuses.
	VulnOverride *VulnOverrideBody `json:"vulnOverride,omitempty" doc:"A reasoned override of a vulnerability refusal, for this deploy only: the reason and the content keys it covers. Refused before anything starts with 403 vuln_override_forbidden without vulns.override on the environment, 409 vuln_override_not_allowed where the environment turns overrides off, 422 vuln_override_reason for a reason that is blank or over 500 characters once trimmed and 422 vuln_override_keys for a key that does not parse or none. The gate decides again when the deploy holds the lock. Never carried by an automatic deploy and never stored"`
}

// StackDeployInput is the path and body of the deploy route.
type StackDeployInput struct {
	StackPathInput
	JobStartParams
	IdempotencyParams
	UserAgent string `header:"User-Agent" hidden:"true"`
	Body      StackDeployRequest
}

// StackRollbackRequest is the optional body of POST .../rollback. Without it (or with no revision) the roll back
// restores the version that ran well before, as it always has.
type StackRollbackRequest struct {
	Mode             string `json:"mode,omitempty" enum:"rollback,restore" doc:"rollback (the default), or restore to put back what changed outside the stack by deploying the deployed revision again (D-23). A restore needs revision to be the deployed one (409 deployed_changed otherwise, 409 no_deployed_revision for a stack with none) and is recorded as a roll back of it, audited with the mode restore"`
	Revision         int64  `json:"revision,omitempty" minimum:"1" doc:"The revision to restore: any revision of the stack whose deploy ended good, the deployed one included. A revision that failed or is still deploying is 409 revision_not_good; one the stack does not hold is 404 revision_not_found. Left out, the roll back restores the version that ran well before the deployed one"`
	ExpectedDeployed int64  `json:"expectedDeployed,omitempty" minimum:"1" doc:"The number of the deployed revision (the newest good one) the review was made against. If the stack was deployed again since, the answer is 409 deployed_changed and nothing is stored. Left out, the roll back is not checked against it"`
}

// StackRollbackInput is the path and the optional body of the roll back route.
type StackRollbackInput struct {
	StackPathInput
	JobStartParams
	IdempotencyParams
	UserAgent string `header:"User-Agent" hidden:"true"`
	// Body is a pointer so that it is optional: a roll back with no body restores the previous version.
	Body *StackRollbackRequest
}

// noPreviousVersion is the sentence for a stack with no earlier version that ran well.
const noPreviousVersion = "There's no earlier deployed version to roll back to."

// StackDeployBody is a deploy that has started.
type StackDeployBody struct {
	httpx.JobLink
	JobID    string `json:"jobId" doc:"The deploy job: read it at GET .../deploys/{jobId}"`
	Revision int64  `json:"revision" doc:"The number of the revision the deploy took from the draft"`
	JobOutcome
}

// StackDeployOutput wraps StackDeployBody for huma.
type StackDeployOutput struct {
	httpx.JobLocation
	JobReplay
	Status       int
	CacheControl string `header:"Cache-Control"`
	Body         StackDeployBody
}

// StackJobPathInput is the path of a deploy job.
type StackJobPathInput struct {
	StackPathInput
	JobID string `path:"jobId" doc:"The job ID the deploy answered with"`
}

// StackJobItemBody is one step or service of a deploy.
type StackJobItemBody struct {
	ID      string            `json:"id" doc:"The item: check, lookup, networks, objects (volumes on a standalone host), services or cleanup, or one made for an object, service, task or container of the deploy, like service:web, task:<task id> or container:<name>, or on a standalone host pull:<image> under lookup for an image it pulls, and clean-container:<name> or clean-network:<name> under cleanup for what a deploy that stopped removed again"`
	Label   string            `json:"label" doc:"The item's name: a step's words, or a service's name"`
	Parent  string            `json:"parent" doc:"The ID of the item this one belongs to, empty for a top-level step. A service is under services; a network is under networks, a volume under volumes, a secret or config under objects, an old secret or config or a container the file no longer declares under cleanup, a task or a container under its service"`
	Kind    string            `json:"kind" doc:"step for a line of the step list, service for a service row, task for a swarm task listed under its service while the deploy waits for the service to settle, group for an item that only holds steps and is not shown itself"`
	State   string            `json:"state" enum:"waiting,running,done,failed,skipped,cancelled" doc:"Where the item is. skipped is an item that was not run because an earlier one failed"`
	Code    string            `json:"code" doc:"A stable word for how an item failed or was not run, empty otherwise"`
	Message string            `json:"message" doc:"A sentence for the code. The SPA words the code itself"`
	Detail  string            `json:"detail" doc:"The engine's own words about a failed item, cleaned of control characters, clipped to 2,048 characters and with the stack's secret values hidden. Empty when there are none"`
	Current int64             `json:"current" doc:"How many of total were done. On a service row, how many tasks run on its current spec"`
	Total   int64             `json:"total" doc:"How many there are to do, 0 until known. On a service row, how many tasks must run for it to settle"`
	Unit    string            `json:"unit" doc:"What current and total count, or empty: services for the services step, tasks for a service row of a swarm, containers for one of a standalone host"`
	Result  map[string]string `json:"result" doc:"What a step, service or task produced or shows. A service row: action (created or updated), settled (true once its tasks run, false when the deploy did not wait for it), running and desired at the end, phase pulling while a task prepares its image, minutes on a timeout. A task: state (the swarm's) and node (the host name). On a standalone host, a service row: action (created, updated or unchanged), phase (pulling, creating, starting, running or healthy, or failed) and, once done, running and desired; a container row: state, the last word the Compose SDK gave it (creating, starting, running, healthy ...). A pull step: image, ref (the registry written out, without the digest), the credential it used (credential, credentialId, credentialLayer) and, once pulled, digest and upToDate. A cleanup step of a deploy that stopped: cleaned (true when removed), kind (container or network), name and left (in_use or failed) when it stays. The steps: the counts of services created and updated"`
}

// StackJobOutputLine is one line of a deploy's output log.
type StackJobOutputLine struct {
	Seq  uint64 `json:"seq" doc:"The event ID that carried the line; it strictly increases"`
	At   string `json:"at" doc:"When the line was written, RFC 3339 UTC"`
	Text string `json:"text" doc:"What the deploy did, or what the engine said, cleaned of control characters and clipped, with the stack's secret values hidden"`
}

// StackJobBody is a deploy job.
type StackJobBody struct {
	ID            string               `json:"id" doc:"The job ID"`
	StackID       string               `json:"stackId" doc:"The stack being deployed"`
	Mode          string               `json:"mode" enum:"deploy,update,rollback,restore,stop,start,remove" doc:"What the operation is: a deploy of the draft, an update of images, a roll back to a revision that ran well, a restore of the deployed revision, a stop or a start of the stack, or its removal"`
	Revision      int64                `json:"revision,omitempty" doc:"Left out unless set: for a roll back or a restore, the number of the revision it restores"`
	Recorded      int64                `json:"recordedRevision,omitempty" doc:"Left out unless set: the number of the revision the operation was recorded as, the one a deploy took from the draft or a roll back's copy of the revision it restores. A stop, a start and a removal take none"`
	StartedBy     string               `json:"startedBy" doc:"Who started the deploy, as a name"`
	Trigger       string               `json:"trigger,omitempty" enum:"poll,webhook" doc:"Left out unless set: what started an automatic deploy of a git stack, a poll check or a webhook. A deploy a person started has none"`
	OnBehalfOf    string               `json:"onBehalfOf,omitempty" doc:"Left out unless set: for an automatic deploy, the name of the user it ran for (the one who turned auto-deploy on), at most 64 characters"`
	Commit        string               `json:"commit,omitempty" doc:"Left out unless set: for a deploy of a git stack, the first 7 characters of the commit it deploys"`
	UpdateRequest *UpdateRunRequest    `json:"updateRequest,omitempty" doc:"Left out unless set: the request a person started this update with through POST /api/env/{envId}/updates/run, without any override. Send it again there with vulnOverride to override a vulnerability refusal. Any other job, and a bulk update's, has none"`
	Request       *StackDeployRequest  `json:"request,omitempty" doc:"Left out unless set: the request a person started this deploy with, without any override. Send it again with vulnOverride to override a vulnerability refusal. An automatic deploy and any operation other than a deploy or an update through the deploy route have none"`
	State         string               `json:"state" enum:"running,done,partial,failed,cancelled" doc:"running until every step has ended, then done when every step is"`
	CreatedAt     string               `json:"createdAt" doc:"When the job started, RFC 3339 UTC"`
	FinishedAt    string               `json:"finishedAt" doc:"When the job ended, RFC 3339 UTC, empty while it runs"`
	Items         []StackJobItemBody   `json:"items" doc:"The steps and services, in the order they were added. Read the steps in run order by following parent: a top-level step, then its children"`
	Output        []StackJobOutputLine `json:"output" doc:"The output log, oldest first: the newest 2,000 lines"`
}

// StackJobOutput wraps StackJobBody for huma.
type StackJobOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         StackJobBody
}

// StackCancelBody is the answer to a cancel: the deploy is being stopped.
type StackCancelBody struct {
	JobID string `json:"jobId" doc:"The deploy that is being stopped: follow it at GET .../deploys/{jobId} or its stream until it reads cancelled"`
}

// StackCancelOutput wraps StackCancelBody for huma.
type StackCancelOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         StackCancelBody
}

// deployCancels remembers who cancelled a deploy, so the audit row written when the deploy ends can
// say it: the person who started a deploy is not always the person who stopped it.
type deployCancels struct {
	mu sync.Mutex
	by map[string]string
}

func (c *deployCancels) note(jobID, who string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.by[jobID] = who
}

func (c *deployCancels) forget(jobID string) { _ = c.take(jobID) }

// take returns who cancelled the job and forgets it, empty when nobody did.
func (c *deployCancels) take(jobID string) string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	who := c.by[jobID]
	delete(c.by, jobID)
	return who
}

// stackJobLimits is what the description of a route that starts a stack operation says of the two caps on running jobs.
const stackJobLimits = "At most 5 jobs of one user run at once, and at most 3 for one API token (429 too_many_deploys with Retry-After; the detail says when the limit is the token's). "

func registerStackDeploy(r *httpx.Router, d StacksDeps) {
	registerStart(r, d.Starts, huma.Operation{
		OperationID: "deployStack", Method: http.MethodPost, Path: "/api/env/{envId}/stacks/{stackId}/deploys",
		Summary: "Deploy a stack's draft",
		Description: "Takes a revision from the draft and deploys it as a job, answering, without wait, 202 with the job ID at once; the deploy goes on if the browser closes. " +
			"draftVersion must be the version of the draft you reviewed, or the answer is 409 draft_changed. A draft that started from an older revision than the newest good one (someone deployed since) is 409 concurrent_unacknowledged unless acknowledgeConcurrent is true; a deploy never overwrites a newer one unseen. pins, when sent, are the review's: the deploy uses exactly those digests and makes no registry lookup (422 pins_invalid for one the server would not have chosen). " +
			"On a standalone host the job checks the stack, pins each image the same way (a service that runs the text it is deployed with keeps its digest; a new or changed one is looked up on the host with the stored credential), pulls each image of a container it will create or recreate that the host does not have, with the stored credential and never the SDK's anonymous pull (a Pull step under the lookup with the bytes done of the total; a refused pull ends it with its pull_denied, pull_unauthorized, image_not_found, rate_limited or registry_tls code and nothing is created), and runs the Compose SDK's up over a guarded client: containers created, those whose configuration changed recreated, the others left alone, those of services the file no longer declares removed, and a wait until they run; they carry com.docker.compose.project and tierplan.stack.id, and tierplan.stack.image holds the image as written. A stack secret or config is written into the container, not mounted from a file. " +
			"On a swarm the job checks the stack, looks up each image and pins it to a digest (the one the service runs, or a fresh lookup through a manager), creates the stack's networks, then its secrets and configs under names that end in a short hash of their content, then its services, through one manager, each once and never retried; each carries com.docker.stack.namespace and tierplan.stack.id, and each service com.docker.stack.image with the image as written. " +
			"A service is done when it converges, not when the swarm took it: the job polls each service every 2 seconds, up to TIERPLAN_STACK_CONVERGE_TIMEOUT (10 minutes by default), until its tasks run on its current spec and its update completed. " +
			"A secret or config that content changes replaces is removed at the end, once every service uses the new one. " +
			"A compose file that does not load is 422 compose_invalid; one that uses a setting a swarm can't deploy at all is 422 compose_unsupported; one whose check finds an error is 422 stack_invalid, except that a stack whose only errors are hostnames another stack holds, a reserved one or one no registered domain covers is 409 ingress_refused, with the reason in detail, before anything is stored. " +
			"A caller below env Admin is refused 403 privileged_compose, with each setting and its line in errors, when the stack asks for host access (a bind of the Docker socket or a host path outside /srv, /mnt and /media, an added capability, privileged, the host network, a device), judged on the values of the stack's variables. " +
			"A name that something TierPlan does not manage holds (a swarm namespace or a Compose project) is 409 stack_name_clash. An environment that is no longer the kind of target the stack was created for is 409 target_changed. " + ownStackNotice + stackJobLimits +
			"503 jobs_unavailable with Retry-After when the job cannot be recorded: nothing is deployed, and no revision is kept. " +
			"Only one stack operation at a time runs on an environment: while one does, on any stack, a deploy is refused 409 operation_locked with errors naming the stack, the job and when it started, and nothing is stored. " +
			"Just before it writes anything the job judges the host access of the stack again for the caller, so a grant removed since the request still stops it (the check step fails needs_admin). " +
			"With mode update, only the services named in services take a newly looked-up digest (the ones the review chose, sent as pins) and every other service keeps the digest it runs; a request that names no service, or one the stack does not have, is 422 services_invalid and nothing is stored. " +
			"A deploy the vulnerability gate refuses (vuln_blocked, vuln_unverified) can be sent again with vulnOverride, a reason and the content keys the refusal named. Before anything starts the route refuses an override from a caller without vulns.override on the environment (403 vuln_override_forbidden), where the environment turns overrides off (409 vuln_override_not_allowed), with a reason that is blank or over 500 characters once trimmed (422 vuln_override_reason) and with no key, or one that does not parse (422 vuln_override_keys); the gate judges it again when the deploy holds the lock. An automatic deploy never carries one. " +
			"Writes one stack.deployed audit row, with the mode and the result, when the job ends. Needs stacks.deploy (Operator).",
		Tags: []string{"stacks"}, DefaultStatus: http.StatusAccepted,
	}, rbac.Requirement{Perm: rbac.PermStacksDeploy, Scope: rbac.ScopeEnvironment},
		func(ctx context.Context, in *StackDeployInput) (*StackDeployOutput, error) {
			return deployStack(ctx, d, in)
		})

	registerStart(r, d.Starts, huma.Operation{
		OperationID: "rollbackStack", Method: http.MethodPost, Path: "/api/env/{envId}/stacks/{stackId}/rollback",
		Summary: "Roll a stack back to a revision that ran well",
		Description: "Redeploys a revision of the stack that ran well, as a job, answering, without wait, 202 with the job ID at once. " +
			"With no body, that is the newest revision whose deploy succeeded, or, when the newest revision is itself the one that runs, the good one before it. " +
			"With revision, it is that one: any revision whose deploy ended good, the deployed one included (useful after a newer attempt failed). A revision that failed or is still deploying is 409 revision_not_good; one the stack does not hold is 404 revision_not_found. " +
			"expectedDeployed is the number of the deployed revision the review was made against; if the stack was deployed again since, the answer is 409 deployed_changed and nothing is stored. " +
			"It takes a revision of its own from it (the files, the variables and the images it ran, recorded as origin rollback with restored_from naming the revision it restored) and runs the same swarm deploy on it, so it is audited as stack.deployed with the mode rollback, the revision and restoredFrom. " +
			"It uses exactly the images that revision ran and looks nothing up: a tag that has moved since is not followed. The draft is not touched. " +
			"A stack with no earlier version that ran well is 409 no_previous_version. " + ownStackNotice +
			"Everything a deploy is judged on is judged again: a revision that uses host access is refused 403 privileged_compose below env Admin, a stack that no longer loads is 422, and while another stack operation runs on the environment the answer is 409 operation_locked and nothing is stored. " +
			"A stack of a standalone host rolls back the same way, through the Compose SDK: the containers whose configuration differs are recreated from the images the revision stored, networks and volumes a later revision added stay on the host, and the foreign-project check is made before anything is written. " +
			"With mode restore, the roll back puts the deployed revision back to undo what was changed outside the stack (drift): revision must be the deployed one (409 deployed_changed when it is not, 409 no_deployed_revision when the stack has none, 422 revision_required without it), it is audited as stack.deployed with the mode restore and the job's mode is restore. Everything else is a roll back's, and it is recorded as a revision of origin rollback restoring the deployed one. " +
			stackJobLimits +
			"503 jobs_unavailable with Retry-After when the job cannot be recorded: nothing is deployed, and no revision is kept. " +
			"A roll back is only ever sent by a person; nothing rolls a stack back by itself. Needs stacks.deploy (Operator).",
		Tags: []string{"stacks"}, DefaultStatus: http.StatusAccepted,
	}, rbac.Requirement{Perm: rbac.PermStacksDeploy, Scope: rbac.ScopeEnvironment},
		func(ctx context.Context, in *StackRollbackInput) (*StackDeployOutput, error) {
			return rollbackStack(ctx, d, in)
		})

	httpx.Register(r, huma.Operation{
		OperationID: "getStackDeploy", Method: http.MethodGet, Path: "/api/env/{envId}/stacks/{stackId}/deploys/{jobId}",
		Summary: "One deploy job and its steps",
		Description: "The deploy as it stands now. A job is kept for 10 minutes after it ends. A job of another stack, or one that is gone, is 404 stack_job_not_found. " +
			"Needs stacks.read (Viewer).",
		Tags: []string{"stacks"},
	}, rbac.Requirement{Perm: rbac.PermStacksRead, Scope: rbac.ScopeEnvironment},
		func(ctx context.Context, in *StackJobPathInput) (*StackJobOutput, error) {
			return getStackJob(ctx, d, in)
		})

	httpx.Register(r, huma.Operation{
		OperationID: "cancelStackDeploy", Method: http.MethodPost, Path: "/api/env/{envId}/stacks/{stackId}/deploys/{jobId}/cancel",
		Summary: "Cancel a deploy that is running",
		Description: "Asks the deploy to stop at the step it has reached and answers 202 at once; follow the job until it reads cancelled. " +
			"A service being written when the cancel arrives is finished and no other is started; services already updated stay updated and nothing is rolled back. " +
			"The networks, secrets and configs this deploy created that no service uses are removed again. " +
			"The deploy is recorded in the audit log as stack.deployed with the result cancelled, and who cancelled it. " +
			"A job that has ended answers 409 job_finished and nothing changes, so cancelling twice is safe; a job of another stack, or one that is gone, is 404 stack_job_not_found. A cancel is a change and is never retried. " +
			"Needs stacks.deploy (Operator), not necessarily the person who started the deploy.",
		Tags: []string{"stacks"}, DefaultStatus: http.StatusAccepted,
	}, rbac.Requirement{Perm: rbac.PermStacksDeploy, Scope: rbac.ScopeEnvironment},
		func(ctx context.Context, in *StackJobPathInput) (*StackCancelOutput, error) {
			return cancelStackJob(ctx, d, in)
		})

	lim := &streamLimiter{max: d.MaxStreamsPerUser, open: map[string]int{}}
	r.Guarded(http.MethodGet, "/api/env/{envId}/stacks/{stackId}/deploys/{jobId}/stream",
		rbac.Requirement{Perm: rbac.PermStacksRead, Scope: rbac.ScopeEnvironment},
		http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			serveStackJobStream(w, req, d, lim)
		}))
}

const (
	stackJobGone = "This deploy is no longer here. Deploys are kept for 10 minutes after they end."
)

// serveStackJobStream follows one deploy through the shared job stream: the job as it stands, an
// item frame for each change and a done frame at the end, resumed from Last-Event-ID. Only a job of
// this stack on this environment can be followed; any other is the same 404 as one that is gone.
// The deploy does not depend on the stream: closing it stops nothing.
func serveStackJobStream(w http.ResponseWriter, req *http.Request, d StacksDeps, lim *streamLimiter) {
	ctx := req.Context()
	p, env := httpx.PrincipalFrom(ctx), httpx.EnvFrom(ctx)
	if p == nil || env == nil {
		writeJSONProblem(w, http.StatusInternalServerError, "", "internal error")
		return
	}
	if d.Jobs == nil {
		writeJSONProblem(w, http.StatusServiceUnavailable, problemJobsUnavail, "Deploys are not available right now.")
		return
	}
	stackID, jobID := chi.URLParam(req, "stackId"), chi.URLParam(req, "jobId")
	// The stack's record may be gone (a removal deletes it): the job names the stack and the environment it ran on,
	// so a job of this stack can be followed to its end all the same.
	if job, ok := d.Jobs.Get(jobID); !ok || !stackJobOf(job, env.ID, stackID) {
		writeJSONProblem(w, http.StatusNotFound, problemStackJobNotFound, stackJobGone)
		return
	}
	serveJobStream(w, req, jobStream{
		Hub: d.Jobs, JobID: jobID, Key: string(p.Type) + ":" + p.ID, Limiter: lim, What: "deploy",
		GoneType: problemStackJobNotFound, GoneDetail: stackJobGone, TooManyType: problemTooManyStreams,
		Heartbeat: d.Heartbeat, MaxLifetime: d.MaxLifetime, Log: d.Log,
		Snapshot: func(j jobs.Job) any { return stackJobBody(j, outputOf(d.Jobs, j.ID)) },
		Encode: func(ev jobs.Event) (any, bool) {
			switch {
			case ev.Type == jobs.EventItem && ev.Item != nil:
				return stackJobItemBody(*ev.Item), true
			case ev.Type == jobs.EventOutput && ev.Output != nil:
				return stackJobOutputLine(*ev.Output), true
			case ev.Type == jobs.EventDone && ev.Job != nil:
				return stackJobBody(*ev.Job, outputOf(d.Jobs, ev.Job.ID)), true
			}
			return nil, false
		},
	})
}

// cancelStackJob asks a running deploy of this stack to stop. The job's context ends; the deploy
// finishes the write it is on, cleans up and ends the job (stackops.DeploySwarm).
func cancelStackJob(ctx context.Context, d StacksDeps, in *StackJobPathInput) (*StackCancelOutput, error) {
	p := httpx.PrincipalFrom(ctx)
	if p == nil {
		return nil, huma.Error500InternalServerError("internal error")
	}
	if d.Jobs == nil {
		return nil, httpx.Problem(http.StatusServiceUnavailable, problemJobsUnavail, "Deploys are not available right now.")
	}
	gone := httpx.Problem(http.StatusNotFound, problemStackJobNotFound, stackJobGone)
	job, ok := d.Jobs.Get(in.JobID)
	if !ok || !stackJobOf(job, in.EnvID, in.StackID) {
		// Which 404 it is depends on the stack; a job of this stack needs no stack record (a removal deletes it).
		if _, err := d.repo().Stack(ctx, in.EnvID, in.StackID); err != nil {
			return nil, stackLookupProblem(d, in.EnvID, err)
		}
		return nil, gone
	}
	// Who cancelled is noted first: the deploy can end, and be audited, the moment it is cancelled.
	d.cancels.note(in.JobID, p.Name)
	switch err := d.Jobs.Cancel(in.JobID); {
	case errors.Is(err, jobs.ErrFinished):
		d.cancels.forget(in.JobID)
		return nil, httpx.Problem(http.StatusConflict, problemJobFinished, "This deploy has already ended.")
	case errors.Is(err, jobs.ErrNotFound):
		d.cancels.forget(in.JobID)
		return nil, gone
	case err != nil:
		d.cancels.forget(in.JobID)
		d.Log.Error("could not cancel a stack deploy", "job", in.JobID, "error", err)
		return nil, huma.Error500InternalServerError("internal error")
	}
	return &StackCancelOutput{CacheControl: "no-store", Body: StackCancelBody{JobID: in.JobID}}, nil
}

// stackJobOf reports whether a job in the hub is a stack operation (a deploy, a roll back, a stop or a start) on
// that stack of that environment: they share one console and one stream.
func stackJobOf(j jobs.Job, envID, stackID string) bool {
	return strings.HasPrefix(j.Kind, stackJobKindPrefix) && j.EnvID == envID && j.Meta[metaStackID] == stackID
}

// stackJobOwner is who a stack job is attributed to in the hub, as an audit actor. A system principal acting
// for a user is attributed to that user's own share of it (system:gitsync:{ownerID}), so the automated deploys
// of one owner never take another owner's job slots.
func stackJobOwner(p *rbac.Principal) string {
	if p.OnBehalfOf != "" {
		return p.ID + ":" + p.OnBehalfOf
	}
	return string(p.Type) + ":" + p.ID
}

// deployOpts is what a deploy that no person pressed adds to the ones a person does.
type deployOpts struct {
	// Trigger is what started the deploy ("poll" or "webhook"); empty for one a person started.
	Trigger string
	// Escalating, when set, is set to whether the stack asks for host access that only an env Admin may deploy, once the
	// policy has passed for the caller. An automatic deploy uses it to record that its owner must stay an Admin.
	Escalating *bool
}

// override is the override a deploy of this body may carry to the gate: the person's own, and none for a deploy a poll or
// a webhook started (D-19), however the body came to hold one.
func (o deployOpts) override(body StackDeployRequest) *stackops.GateOverride {
	if o.Trigger != "" {
		return nil
	}
	return body.VulnOverride.gate()
}

// requestMeta is the request a job keeps so that a person can send it again: the body as it was sent, without the override
// (RESEARCH Pitfall 6: an override is request scoped and is stored with no job, revision or draft). A deploy a poll or a
// webhook started has none, and a request that does not encode is left out.
func (o deployOpts) requestMeta(body StackDeployRequest) string {
	if o.Trigger != "" {
		return ""
	}
	body.VulnOverride = nil
	b, err := json.Marshal(body)
	if err != nil {
		return ""
	}
	return string(b)
}

// noteHostAccess tells o.Escalating whether the stack asks for host access, judged without a role (stackops.HostAccess),
// so an Admin's deploy of it is known for what it is. A stack that can't be read for it counts as escalating: the owner
// is then held to the stricter rule.
func (o deployOpts) noteHostAccess(d StacksDeps, copy stacks.WorkingCopy, plan convert.Plan) {
	if o.Escalating == nil {
		return
	}
	res, err := d.ops().HostAccess(copy, plan)
	*o.Escalating = err != nil || len(res.Entries) > 0 || len(res.Kinds) > 0
}

// recordTrigger stores on a new revision what started its deploy when no person did, and on the in-memory copy, which
// the end of the deploy reads. A failure marks the revision failed: nothing has started that could finish it.
func (o deployOpts) recordTrigger(ctx context.Context, d StacksDeps, envID string, repo stackops.Repo, rev *stackops.Snapshot) error {
	if o.Trigger == "" {
		return nil
	}
	if err := repo.SetSyncTrigger(ctx, rev.ID, o.Trigger); err != nil {
		dropRevision(ctx, d, rev.StackID, *rev)
		return stackInternal(d, "record the trigger", envID, err)
	}
	rev.SyncTrigger = o.Trigger
	return nil
}

// auditExtras are the audit details that say who an automated deploy acted for and what started it.
func (o deployOpts) auditExtras(p *rbac.Principal) map[string]string {
	extra := map[string]string{}
	if o.Trigger != "" {
		extra["trigger"] = o.Trigger
	}
	if p.OnBehalfOf != "" {
		extra["onBehalfOf"] = p.OnBehalfOf
	}
	return extra
}

func deployStack(ctx context.Context, d StacksDeps, in *StackDeployInput) (*StackDeployOutput, error) {
	p, env := httpx.PrincipalFrom(ctx), httpx.EnvFrom(ctx)
	if p == nil || env == nil {
		return nil, huma.Error500InternalServerError("internal error")
	}
	// The first check of an override (D-15): before the job starts, so one that could never be honoured stores nothing.
	if err := checkVulnOverride(ctx, d.Checker, d.Scan, p, env.ID, in.Body.VulnOverride); err != nil {
		return nil, err
	}
	out, err := deployDraft(ctx, d, p, env, in.StackID, in.Body, in.UserAgent, deployOpts{})
	return out, plainProblem(err)
}

// deployDraft judges, locks, records and starts the deploy of a stack's draft for the principal p on the
// environment env. It is the whole of a deploy once the caller is known: the route reads p and env from the
// request, StackDeployer from the arguments of a background service, and both get the same checks, the same
// operation lock, the same revision, job and audit (RESEARCH Pitfall 9, D-20).
func deployDraft(ctx context.Context, d StacksDeps, p *rbac.Principal, env *httpx.Env, stackID string, body StackDeployRequest, userAgent string, o deployOpts) (*StackDeployOutput, error) {
	if d.Jobs == nil {
		return nil, httpx.Problem(http.StatusServiceUnavailable, problemJobsUnavail, "Deploys are not available right now.")
	}
	repo := d.repo()
	st, err := repo.Stack(ctx, env.ID, stackID)
	if err != nil {
		return nil, stackLookupProblem(d, env.ID, err)
	}
	if err := d.ops().CheckTarget(ctx, env.ID, st); err != nil {
		return nil, targetProblem(d, env.ID, err)
	}
	// Before the draft is judged and before anything is stored: a standalone stack is asked about here too.
	if err := refuseOwnStack(ctx, d, env, st); err != nil {
		return nil, err
	}
	draft, err := repo.Draft(ctx, st.ID)
	if err != nil {
		return nil, stackLookupProblem(d, env.ID, err)
	}
	if draft.Version != body.DraftVersion {
		return nil, draftChanged(&stackops.DraftConflictError{SavedBy: draft.CreatedBy, SavedAt: draft.CreatedAt, Version: draft.Version})
	}
	if err := concurrentGate(ctx, d, repo, st.ID, env.ID, draft.BaseSeq, body.AcknowledgeConcurrent); err != nil {
		return nil, err
	}
	mode, update := deployModeOf(body)
	// The stack's masker is built once for the request: the refusals below and the stored rendering use it.
	masker := stacks.NewMasker(draft.Copy.Vars, draft.Copy.Files)
	// A hostname the environment's ingress world refuses (outside every domain, reserved, held) is refused here as
	// every other problem of the check is, before anything is stored (D-18). The world is read once for every draft
	// (ingressGatePolicy). An automatic deploy names no person, so its refusal, which is recorded
	// where every viewer of the environment reads it, names a holder only in the stack's own environment (D-20).
	// The read changes nothing: no claim is written (D-21), and a read that fails refuses the deploy.
	viewer := p
	if o.Trigger != "" {
		viewer = nil
	}
	pol, err := ingressGatePolicy(ctx, d, viewer, draft.Copy, env.ID, st.ID)
	if err != nil {
		return nil, stackInternal(d, "read the ingress names", env.ID, err)
	}
	if st.Target == stacks.TargetStandalone {
		return deployStandaloneStack(ctx, d, p, viewer, env, st, draft, body, userAgent, o, mode, update, masker, pol)
	}

	// The draft is judged once, by the check pipeline the review ran, before anything is stored or
	// started: a compose file that cannot be deployed is refused here, with the problems the review
	// lists, and leaves no revision behind. The project it returns is the one that is converted,
	// rendered and deployed.
	// A routed service joins the shared ingress network exactly when ingress is on for this swarm environment (D-18,
	// D-19). A read that fails refuses a copy that names an ingress label: converting it without the attachment would
	// take a routed service off the network. A copy that names none has no routed service, so, as with the policy
	// above, an unreadable ingress store never refuses it.
	attach, err := ingressAttachFor(ctx, d, env.ID, st.Target)
	if err != nil {
		if declaresIngress(draft.Copy) {
			return nil, deployableProblem(d, env.ID, err)
		}
		lg := d.Log
		if lg == nil {
			lg = slog.Default()
		}
		lg.WarnContext(ctx, "whether ingress is on could not be read; a stack that names no ingress label is deployed without an attachment",
			"env", env.ID, "stack", st.ID, "error", err)
		attach = nil
	}
	loaded, err := stacks.Deployable(ctx, stacks.CheckInput{Name: st.Name, Target: st.Target, Copy: draft.Copy, Deadline: d.CheckDeadline, IngressPolicy: pol, Ingress: attach})
	if err != nil {
		return nil, deployableProblem(d, env.ID, err)
	}
	if mode == deployModeUpdate {
		if err := stackops.ValidateUpdateServices(loaded.Project, st.Target, st.Name, body.Services); err != nil {
			return nil, targetProblem(d, env.ID, err)
		}
	}
	files, vars := stacks.NewFileSet(draft.Copy.Files), stacks.ObjectVars(draft.Copy)
	objs, err := stacks.ResolveObjects(loaded.Project, files, vars)
	if err != nil {
		return nil, refuse(refusalObjects, objectProblem(err, masker))
	}
	plan, err := convert.Convert(loaded.Project, convert.Options{StackName: st.Name, StackID: st.ID, Objects: stackops.PlannedObjects(st.Name, objs)})
	if err != nil {
		// A refusal about a field that uses a secret variable arrives as the fixed sentence; the SecretUse is
		// built only on this path.
		return nil, refuse(refusalConvert, convertProblem(convert.GuardSecrets(err, stacks.NewSecretUse(draft.Copy)), masker))
	}
	// The images the review chose are checked now, before anything is stored, against what the
	// server decides itself: a pin it would not have chosen is refused and nothing starts.
	if body.Pins != nil {
		if err := d.ops().ValidatePins(ctx, env.ID, st, plan.Services, repo, update, body.Pins); err != nil {
			return nil, pinsProblem(d, env.ID, err)
		}
	}

	// What the caller may not deploy and a name that something TierPlan does not manage holds are
	// judged next (07-18 judges them once more under the lock). Nothing is stored or sent until they pass.
	caller := stackops.Caller{Principal: p, Actor: p.Name}
	hostPol, err := d.ops().Policy(ctx, caller, env.ID, draft.Copy, plan)
	if err != nil {
		return nil, stackInternal(d, "policy", env.ID, err)
	}
	if hostPol.Refused {
		return nil, refuse(refusalPolicy, policyProblem(hostPol))
	}
	o.noteHostAccess(d, draft.Copy, plan)
	foreign, err := d.ops().ForeignStackOf(ctx, env.ID, st)
	if err != nil {
		return nil, snapshotProblem(d.Log, env.ID, err)
	}
	if foreign {
		return nil, nameClashProblem(st.Name)
	}

	// One stack operation at a time runs on an environment. The lock is taken once the deploy has been
	// judged and before anything is stored, so a refused operation leaves no revision behind; it is
	// held for the life of the job, which frees it however it ends (STK-09, T-07-87).
	release, held, ok := d.Locks.TryAcquire(env.ID, stackops.Holder{
		StackID: st.ID, StackName: st.Name, Kind: mode, By: p.Name, Started: time.Now().UTC(),
	})
	if !ok {
		return nil, operationLocked(env.Name, held)
	}
	jobOwnsLock := false
	defer func() {
		if !jobOwnsLock {
			release()
		}
	}()

	// Whether ingress is on was read before the lock, and a switch-on or switch-off can land in between. It is read
	// again now that no other operation can run: a changed answer converts the stack again, so the claims written
	// below and the services the job makes agree with the environment as it is now.
	if loaded, err = reloadForAttach(ctx, d, st, draft.Copy, pol, attach, loaded); err != nil {
		return nil, err
	}

	// The stack's hostname claims are written by the job, under this lock, with the routes this revision declares and the
	// last good revision's to put back if it fails (D-15, D-16). They are read now, before the new revision exists.
	claims, err := claimWriteFor(ctx, d, p, viewer, st, loaded.Project)
	if err != nil {
		return nil, stackInternal(d, "read the ingress names", env.ID, err)
	}
	rev, err := repo.NewRevision(ctx, st.ID, revisionCreator(ctx, repo, p), originOf(mode))
	if err != nil {
		return nil, stackInternal(d, "revision", env.ID, err)
	}
	if err := o.recordTrigger(ctx, d, env.ID, repo, &rev); err != nil {
		return nil, err
	}
	// The masked rendering is what the next review compares its own with. It is stored before the
	// job starts, with the images this deploy was told to use, and again when the deploy ends good,
	// with the images it ran with.
	rendering := revisionRendering{repo: repo, loaded: loaded, masker: masker}
	var startPins map[string]stacks.LivePin
	if body.Pins != nil {
		startPins = stackops.LivePins(body.Pins)
	} else if startPins, err = repo.GoodPins(ctx, st.ID); err != nil {
		d.Log.Warn("could not read the pins of a stack for its rendering", "stack", st.ID, "error", err)
	}
	if err := rendering.store(ctx, rev.ID, startPins); err != nil {
		d.Log.Warn("could not store the rendering of a revision", "stack", st.ID, "revision", rev.Seq, "error", err)
	}

	swarmIn := stackops.SwarmDeployInput{
		EnvID: env.ID, Stack: st, Project: loaded.Project, Files: files, Vars: vars, Copy: draft.Copy,
		Caller: caller, Masker: rendering.masker,
		Pins: repo, Subnets: repo, RevisionID: rev.ID, Update: update, Reviewed: body.Pins,
		Ingress: claims,
		// Only a deploy a poll or a webhook started is automatic: no request field maps to it (D-19, T-35-30).
		Automatic: o.Trigger != "",
		// An automatic deploy carries no override, whatever the body says (D-19, T-35-37).
		VulnOverride: o.override(body),
	}
	out, err := launchStackDeploy(ctx, d, launch{
		p: p, env: env, st: st, rev: rev, mode: mode, kind: stackops.DeployKindDeploy, userAgent: userAgent, trigger: o.Trigger, request: o.requestMeta(body),
		items: stackops.DeployItemSpecs(),
		run: func(jctx context.Context, r *jobs.Reporter, onDone func(stackops.DeployResult)) {
			swarmIn.OnDone = onDone
			d.ops().DeploySwarm(jctx, swarmIn, r)
		},
		rendering: rendering, release: release, owned: &jobOwnsLock,
		accepted: rebaseDeployed(d, repo, st.ID, draft.ID, rev.Seq),
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// sameAttach says whether two attachments are the same: both none, or the same network.
func sameAttach(a, b *stacks.IngressAttach) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Network == b.Network
}

// reloadForAttach reads whether ingress is on again, holding the environment's lock, and loads the draft again when the
// answer is not the one it was loaded with (was). A read that fails keeps the load it has, as the read before the lock
// does for a copy that names no ingress label, and refuses a copy that does.
func reloadForAttach(ctx context.Context, d StacksDeps, st stackops.Stack, copy stacks.WorkingCopy, pol *stacks.IngressPolicy, was *stacks.IngressAttach, loaded *stacks.Loaded) (*stacks.Loaded, error) {
	now, err := ingressAttachFor(ctx, d, st.EnvID, st.Target)
	if err != nil {
		if declaresIngress(copy) {
			return nil, deployableProblem(d, st.EnvID, err)
		}
		return loaded, nil
	}
	if sameAttach(was, now) {
		return loaded, nil
	}
	again, err := stacks.Deployable(ctx, stacks.CheckInput{Name: st.Name, Target: st.Target, Copy: copy, Deadline: d.CheckDeadline, IngressPolicy: pol, Ingress: now})
	if err != nil {
		return nil, deployableProblem(d, st.EnvID, err)
	}
	return again, nil
}

// declaresIngress reports whether the working copy mentions an ingress label (ingress.LabelPrefix) in any file or
// variable value. A deploy gate reads the ingress world for every copy (ingressGatePolicy); this decides only whether a
// read that fails refuses the copy, so a stack with no ingress label is never refused because that read failed. The
// match is on the text, so a key assembled from separate variables does not match: such a copy is judged against the
// policy whenever the world can be read, and the claim write of a later phase judges the parsed labels again (D-21).
func declaresIngress(c stacks.WorkingCopy) bool {
	for _, f := range c.Files {
		if bytes.Contains(f.Content, []byte(ingress.LabelPrefix)) {
			return true
		}
	}
	for _, v := range c.Vars {
		if strings.Contains(v.Value, ingress.LabelPrefix) {
			return true
		}
	}
	return false
}

// deployStandaloneStack is deployStack for a stack of a standalone host (STK-02): the draft is judged the
// same way, and the job runs the Compose SDK instead of the swarm engine. Every step before the lock is a
// read or a check; nothing is stored or started until the draft, the objects, the pins, the host-access
// policy and the name have all passed.
func deployStandaloneStack(ctx context.Context, d StacksDeps, p, viewer *rbac.Principal, env *httpx.Env, st stackops.Stack, draft stackops.Snapshot, body StackDeployRequest, userAgent string, o deployOpts, mode string, update map[string]bool, masker stacks.Masker, pol *stacks.IngressPolicy) (*StackDeployOutput, error) {
	repo := d.repo()
	// A routed service joins the host's ingress bridge exactly when ingress is on for this environment (D-16), judged as
	// the swarm gate judges it: a read that fails refuses a copy that names an ingress label, and a copy that names none
	// has no routed service. The job reads the switch again under the lock and decides the attachment itself, so a
	// switch flipped after this check changes what is deployed, never whether the deploy was judged.
	attach, err := ingressAttachFor(ctx, d, env.ID, st.Target)
	if err != nil {
		if declaresIngress(draft.Copy) {
			return nil, deployableProblem(d, env.ID, err)
		}
		lg := d.Log
		if lg == nil {
			lg = slog.Default()
		}
		lg.WarnContext(ctx, "whether ingress is on could not be read; a stack that names no ingress label is checked without an attachment",
			"env", env.ID, "stack", st.ID, "error", err)
		attach = nil
	}
	checked := stacks.Check(ctx, stacks.CheckInput{Name: st.Name, Target: st.Target, Copy: draft.Copy, Deadline: d.CheckDeadline, IngressPolicy: pol, Ingress: attach})
	if checked.Loaded == nil {
		return nil, stackInvalidOrRefused(checked.Problems, "The stack has errors, so it can't be deployed. Review it and fix the problems it lists.")
	}
	if mode == deployModeUpdate {
		if err := stackops.ValidateUpdateServices(checked.Loaded.Project, st.Target, st.Name, body.Services); err != nil {
			return nil, targetProblem(d, env.ID, err)
		}
	}
	if _, err := stacks.ResolveObjectsFor(stacks.TargetStandalone, checked.Loaded.Project, stacks.NewFileSet(draft.Copy.Files), stacks.ObjectVars(draft.Copy)); err != nil {
		return nil, refuse(refusalObjects, objectProblem(err, masker))
	}
	if checked.Problems.Errors() > 0 {
		return nil, stackInvalidOrRefused(checked.Problems, "The stack has errors, so it can't be deployed. Review it and fix the problems it lists.")
	}
	node, err := d.ops().StandaloneNode(ctx, env.ID)
	if err != nil {
		return nil, snapshotProblem(d.Log, env.ID, err)
	}
	// The images the review chose are checked now, before anything is stored, against what the server decides
	// itself: a pin it would not have chosen is refused and nothing starts.
	if body.Pins != nil {
		if err := d.ops().ValidateStandalonePins(ctx, env.ID, node, st, checked.Loaded.Project, repo, update, body.Pins); err != nil {
			return nil, pinsProblem(d, env.ID, err)
		}
	}
	caller := stackops.Caller{Principal: p, Actor: p.Name}
	hostPol, err := d.ops().Policy(ctx, caller, env.ID, draft.Copy, convert.Plan{})
	if err != nil {
		return nil, stackInternal(d, "policy", env.ID, err)
	}
	if hostPol.Refused {
		return nil, refuse(refusalPolicy, policyProblem(hostPol))
	}
	o.noteHostAccess(d, draft.Copy, convert.Plan{})
	foreign, err := d.ops().ForeignStackOf(ctx, env.ID, st)
	if err != nil {
		return nil, snapshotProblem(d.Log, env.ID, err)
	}
	if foreign {
		return nil, nameClashProblem(st.Name)
	}

	release, held, ok := d.Locks.TryAcquire(env.ID, stackops.Holder{
		StackID: st.ID, StackName: st.Name, Kind: mode, By: p.Name, Started: time.Now().UTC(),
	})
	if !ok {
		return nil, operationLocked(env.Name, held)
	}
	jobOwnsLock := false
	defer func() {
		if !jobOwnsLock {
			release()
		}
	}()

	// Hostname ownership is install-wide, so a standalone stack claims its names as a swarm stack does (D-15, D-17).
	claims, err := claimWriteFor(ctx, d, p, viewer, st, checked.Loaded.Project)
	if err != nil {
		return nil, stackInternal(d, "read the ingress names", env.ID, err)
	}
	rev, err := repo.NewRevision(ctx, st.ID, revisionCreator(ctx, repo, p), originOf(mode))
	if err != nil {
		return nil, stackInternal(d, "revision", env.ID, err)
	}
	if err := o.recordTrigger(ctx, d, env.ID, repo, &rev); err != nil {
		return nil, err
	}
	rendering := revisionRendering{repo: repo, loaded: checked.Loaded, masker: masker}
	var startPins map[string]stacks.LivePin
	if body.Pins != nil {
		startPins = stackops.LivePins(body.Pins)
	} else if startPins, err = repo.GoodPins(ctx, st.ID); err != nil {
		d.Log.Warn("could not read the pins of a stack for its rendering", "stack", st.ID, "error", err)
	}
	if err := rendering.store(ctx, rev.ID, startPins); err != nil {
		d.Log.Warn("could not store the rendering of a revision", "stack", st.ID, "revision", rev.Seq, "error", err)
	}

	standaloneIn := stackops.StandaloneDeployInput{
		EnvID: env.ID, NodeID: node, Stack: st, Copy: draft.Copy, Reviewed: body.Pins, Update: update,
		Pins: repo, RevisionID: rev.ID, Caller: caller, Masker: rendering.masker,
		// The subnets small stack subnets gave its networks, read from the last good revision and stored on this one.
		Subnets: repo,
		// The job's own check refuses what this request refused (D-18).
		IngressPolicy: pol,
		Ingress:       claims,
		// Only a deploy a poll or a webhook started is automatic: no request field maps to it (D-19, T-35-30).
		Automatic: o.Trigger != "",
		// An automatic deploy carries no override, whatever the body says (D-19, T-35-37).
		VulnOverride: o.override(body),
	}
	return launchStackDeploy(ctx, d, launch{
		p: p, env: env, st: st, rev: rev, mode: mode, kind: stackops.DeployKindDeploy, userAgent: userAgent, trigger: o.Trigger, request: o.requestMeta(body),
		items: stackops.StandaloneItemSpecs(),
		run: func(jctx context.Context, r *jobs.Reporter, onDone func(stackops.DeployResult)) {
			standaloneIn.OnDone = onDone
			d.ops().DeployStandalone(jctx, standaloneIn, r)
		},
		rendering: rendering, release: release, owned: &jobOwnsLock,
		accepted: rebaseDeployed(d, repo, st.ID, draft.ID, rev.Seq),
	})
}

// rebaseDeployed is what an accepted deploy of the draft does to it: the draft is now the content of revision seq, so it
// starts from it and the next review does not take this deploy for one made by someone else. A deploy that is refused
// never gets here, and leaves the draft's base as it was. A failure is logged: the draft keeps its older base, and its
// next deploy asks the person to confirm.
func rebaseDeployed(d StacksDeps, repo stackops.Repo, stackID, draftID string, seq int64) func(context.Context) {
	return func(ctx context.Context) {
		if err := repo.RebaseDeployedDraft(ctx, draftID, seq); err != nil {
			d.Log.Warn("could not rebase the draft of a deployed stack", "stack", stackID, "revision", seq, "error", err)
		}
	}
}

// dropRevision removes the revision of an operation that was refused before it could start (DeletePendingRevision). A
// stop, a start and a removal take none. A failure is logged: the revision then stays pending in the history.
func dropRevision(ctx context.Context, d StacksDeps, stackID string, rev stackops.Snapshot) {
	if rev.ID == "" {
		return
	}
	repo := d.repo()
	if err := repo.DeletePendingRevision(context.WithoutCancel(ctx), rev.ID); err != nil {
		d.Log.Error("could not remove the revision of a refused operation", "stack", stackID, "revision", rev.Seq, "error", err)
	}
}

// rollbackStack redeploys the last version of a stack that ran well. It is judged like a deploy and runs
// the same engine, on a revision copied from the one it restores, with that revision's own images: it
// asks no registry (STK-07, D-14).
func rollbackStack(ctx context.Context, d StacksDeps, in *StackRollbackInput) (*StackDeployOutput, error) {
	p, env := httpx.PrincipalFrom(ctx), httpx.EnvFrom(ctx)
	if p == nil || env == nil {
		return nil, huma.Error500InternalServerError("internal error")
	}
	if d.Jobs == nil {
		return nil, httpx.Problem(http.StatusServiceUnavailable, problemJobsUnavail, "Deploys are not available right now.")
	}
	repo := d.repo()
	st, err := repo.Stack(ctx, env.ID, in.StackID)
	if err != nil {
		return nil, stackLookupProblem(d, env.ID, err)
	}
	if err := d.ops().CheckTarget(ctx, env.ID, st); err != nil {
		return nil, targetProblem(d, env.ID, err)
	}
	if err := refuseOwnStack(ctx, d, env, st); err != nil {
		return nil, err
	}
	standalone := st.Target == stacks.TargetStandalone
	var req StackRollbackRequest
	if in.Body != nil {
		req = *in.Body
	}
	var target stackops.Snapshot
	mode := deployModeRollback
	switch {
	case req.Mode == deployModeRestore:
		// A restore puts the deployed revision back and no other (D-23): the revision is the one the review was
		// made of, and it is checked again under the lock like any roll back's expectedDeployed.
		mode = deployModeRestore
		if req.Revision == 0 {
			return nil, httpx.Problem(http.StatusUnprocessableEntity, problemRevisionRequired, "Say which revision to restore.")
		}
		good, found, gerr := repo.GoodRevisionInfo(ctx, st.ID)
		if gerr != nil {
			return nil, stackInternal(d, "read the running revision", env.ID, gerr)
		}
		if !found {
			return nil, httpx.Problem(http.StatusConflict, problemNoDeployedRevision, noDeployedRevision)
		}
		if good.Seq != req.Revision {
			return nil, deployedChanged(st.Name, good.Seq)
		}
		req.ExpectedDeployed = req.Revision
		if target, err = restorableRevision(ctx, d, repo, env.ID, st.ID, req.Revision); err != nil {
			return nil, err
		}
	case req.Revision > 0:
		// The person chose the revision (D-02): any good one, the deployed one included (D-51).
		if target, err = restorableRevision(ctx, d, repo, env.ID, st.ID, req.Revision); err != nil {
			return nil, err
		}
	default:
		var ok bool
		target, ok, err = repo.RollbackTarget(ctx, st.ID)
		if err != nil {
			return nil, stackInternal(d, "roll back target", env.ID, err)
		}
		if !ok {
			return nil, httpx.Problem(http.StatusConflict, problemNoPreviousVersion, noPreviousVersion)
		}
	}
	pins, err := repo.RevisionPins(ctx, target.ID)
	if err != nil {
		return nil, stackInternal(d, "roll back pins", env.ID, err)
	}

	// The revision is judged once, by the check pipeline, and converted before anything is stored: one that
	// cannot be redeployed as it stands is refused here, with the reason, and leaves no revision behind. The
	// project it returns is the one that is rendered and deployed.
	masker := stacks.NewMasker(target.Copy.Vars, target.Copy.Files)
	// The revision's hostnames are judged against the environment's ingress world as a deploy's are (D-18): one that was
	// reserved, or taken by another stack, since the revision ran is refused here, with nothing stored. A roll back is a
	// person's request, so a holder may be named in an environment the person can view (D-20). The world is read once for every revision
	// (ingressGatePolicy), and a read that fails refuses a revision that names an ingress label. Nothing is claimed (D-21).
	pol, err := ingressGatePolicy(ctx, d, p, target.Copy, env.ID, st.ID)
	if err != nil {
		return nil, stackInternal(d, "read the ingress names", env.ID, err)
	}
	var prep stackops.RollbackPlan
	node := ""
	if standalone {
		// A standalone host runs the Compose SDK: the revision is prepared with its stored images and no swarm
		// conversion, and the node it runs on is the environment's one engine.
		if prep, err = d.ops().PrepareRollbackStandaloneWith(ctx, st, target, pins, pol); err != nil {
			return nil, rollbackPrepareProblem(err, masker)
		}
		if node, err = d.ops().StandaloneNode(ctx, env.ID); err != nil {
			return nil, snapshotProblem(d.Log, env.ID, err)
		}
	} else if prep, err = d.ops().PrepareRollbackWith(ctx, st, target, pins, pol); err != nil {
		return nil, rollbackPrepareProblem(err, masker)
	}
	// What a deploy of this revision would need is judged for the caller, as a deploy is: an Operator
	// cannot roll back to a version only an Admin may deploy (T-07-91). The job judges it again. A standalone
	// stack has no converted plan, so its compose file alone is judged, as a standalone deploy's is.
	caller := stackops.Caller{Principal: p, Actor: p.Name}
	hostPol, err := d.ops().Policy(ctx, caller, env.ID, target.Copy, prep.Plan)
	if err != nil {
		return nil, stackInternal(d, "policy", env.ID, err)
	}
	if hostPol.Refused {
		return nil, policyProblem(hostPol)
	}
	foreign, err := d.ops().ForeignStackOf(ctx, env.ID, st)
	if err != nil {
		return nil, snapshotProblem(d.Log, env.ID, err)
	}
	if foreign {
		return nil, nameClashProblem(st.Name)
	}

	release, held, ok := d.Locks.TryAcquire(env.ID, stackops.Holder{
		StackID: st.ID, StackName: st.Name, Kind: deployModeRollback, By: p.Name, Started: time.Now().UTC(),
	})
	if !ok {
		return nil, operationLocked(env.Name, held)
	}
	jobOwnsLock := false
	defer func() {
		if !jobOwnsLock {
			release()
		}
	}()

	// The revision was converted with the answer to whether ingress is on that was read before the lock. It is read
	// again now that no other operation can run, and the revision is prepared again when it changed. A standalone
	// deploy job reads it itself under this lock (D-16), so a standalone revision needs no second preparation.
	if !standalone {
		attach, aerr := ingressAttachFor(ctx, d, st.EnvID, st.Target)
		if aerr != nil {
			return nil, rollbackPrepareProblem(&stackops.PrepareError{Stage: stackops.PrepareIngress, Err: aerr, Masker: masker}, masker)
		}
		if !sameAttach(prep.Attach, attach) {
			if prep, err = d.ops().PrepareRollbackWith(ctx, st, target, pins, pol); err != nil {
				return nil, rollbackPrepareProblem(err, masker)
			}
		}
	}

	// The review was made against a deployed revision. A deploy that ended after it took the lock off before
	// the job read as finished, so reading the newest good revision now, holding the lock, is the answer no
	// other operation can change (T-08-11).
	if req.ExpectedDeployed > 0 {
		good, found, gerr := repo.GoodRevisionInfo(ctx, st.ID)
		if gerr != nil {
			return nil, stackInternal(d, "read the running revision", env.ID, gerr)
		}
		if !found || good.Seq != req.ExpectedDeployed {
			return nil, deployedChanged(st.Name, good.Seq)
		}
	}

	// The roll back claims the hostnames of the revision it restores, and a restore the ones it already holds; both put the last
	// good revision's back if they fail (D-17). A roll back is a person's request, so a refusal may name a holder they can view.
	claims, err := claimWriteFor(ctx, d, p, p, st, prep.Loaded.Project)
	if err != nil {
		return nil, stackInternal(d, "read the ingress names", env.ID, err)
	}

	// The roll back is a revision of its own: a copy of the one it restores, with its images and its
	// rendering. The draft is not rebased: it still starts from the revision it began at, so the next
	// review shows the roll back as a deploy made since.
	rev, err := repo.CopyRevision(ctx, target, p.Name, stackops.OriginRollback)
	if err != nil {
		return nil, stackInternal(d, "revision", env.ID, err)
	}
	rendering := revisionRendering{repo: repo, loaded: prep.Loaded, masker: masker}
	if err := rendering.store(ctx, rev.ID, stackops.LivePins(pins)); err != nil {
		d.Log.Warn("could not store the rendering of a revision", "stack", st.ID, "revision", rev.Seq, "error", err)
	}
	l := launch{
		p: p, env: env, st: st, rev: rev, mode: mode, kind: stackops.DeployKindRollback, userAgent: in.UserAgent,
		restores: target.Seq, rendering: rendering, release: release, owned: &jobOwnsLock,
	}
	// A roll back stops the repository head from being deployed over what it restores: the stack's automatic deploys
	// pause as it starts, in the same action (D-22). One that is refused restores nothing, so it pauses nothing, and
	// neither does a restore, which puts back the revision that already runs.
	if d.GitRolledBack != nil && mode == deployModeRollback {
		l.accepted = func(ctx context.Context) { d.GitRolledBack(ctx, st, rev, p.AuditActor()) }
	}
	if standalone {
		standaloneIn := stackops.StandaloneDeployInput{
			EnvID: env.ID, NodeID: node, Stack: st, Copy: target.Copy, Reviewed: pins, Rollback: true,
			Pins: repo, RevisionID: rev.ID, Caller: caller, Masker: rendering.masker,
			// The revision's own record of the subnets its networks were given, which a network the roll back
			// has to create again takes while it is free, and which a network that exists keeps.
			Subnets: repo, RestoredSubnets: target.Subnets,
			// The job's own check refuses what this request refused (D-18).
			IngressPolicy: pol,
			Ingress:       claims,
		}
		l.items = stackops.StandaloneItemSpecs()
		l.run = func(jctx context.Context, r *jobs.Reporter, onDone func(stackops.DeployResult)) {
			standaloneIn.OnDone = onDone
			d.ops().DeployStandalone(jctx, standaloneIn, r)
		}
		return launchStackDeploy(ctx, d, l)
	}
	swarmIn := stackops.SwarmDeployInput{
		EnvID: env.ID, Stack: st, Project: prep.Loaded.Project, Files: prep.Files, Vars: prep.Vars, Copy: target.Copy,
		Caller: caller, Masker: rendering.masker,
		Pins: repo, RevisionID: rev.ID, Reviewed: pins, Rollback: true,
		// The revision's own record of its platforms goes with its digests, so the roll back asks no registry for them.
		RestoredPlatforms: target.Platforms,
		// And the subnets it gave its networks, so a network the roll back has to create again can have the same block.
		Subnets: repo, RestoredSubnets: target.Subnets,
		Ingress: claims,
	}
	l.items = stackops.DeployItemSpecs()
	l.run = func(jctx context.Context, r *jobs.Reporter, onDone func(stackops.DeployResult)) {
		swarmIn.OnDone = onDone
		d.ops().DeploySwarm(jctx, swarmIn, r)
	}
	return launchStackDeploy(ctx, d, l)
}

// restorableRevision reads the revision a roll back or its review names. The stack was read by (environment, ID)
// already, so the revision is read by (stack, seq) and another stack's is not found (T-08-13). Only a revision
// whose deploy ended good qualifies (D-06, T-08-10); the deployed one does (D-51).
func restorableRevision(ctx context.Context, d StacksDeps, repo stackops.Repo, envID, stackID string, seq int64) (stackops.Snapshot, error) {
	rev, err := repo.Revision(ctx, stackID, seq)
	if errors.Is(err, stackops.ErrRevisionNotFound) {
		return stackops.Snapshot{}, httpx.Problem(http.StatusNotFound, problemRevisionNotFound, "That revision is gone.")
	}
	if err != nil {
		return stackops.Snapshot{}, stackInternal(d, "read the revision to restore", envID, err)
	}
	if rev.Outcome != stackops.OutcomeGood {
		return stackops.Snapshot{}, httpx.Problem(http.StatusConflict, problemRevisionNotGood, revisionNotGood)
	}
	return rev, nil
}

// revisionNotGood is the sentence for a revision that cannot be rolled back to.
const revisionNotGood = "That revision can't be rolled back to. Pick a revision that finished well."

// deployedChanged is the 409 for a roll back whose review was made against a revision that is not the deployed
// one any more.
func deployedChanged(name string, now int64) error {
	return &huma.ErrorModel{
		Type: problemDeployedChanged, Title: http.StatusText(http.StatusConflict), Status: http.StatusConflict,
		Detail: name + " was deployed again since you opened this review. Review it again.",
		Errors: []*huma.ErrorDetail{{Location: "expectedDeployed", Message: "revision " + itoa(now)}},
	}
}

// launch is a stack operation that has been judged, locked and given its revision, and now becomes a job.
type launch struct {
	p         *rbac.Principal
	env       *httpx.Env
	st        stackops.Stack
	rev       stackops.Snapshot
	mode      string
	kind      string // the kind of the row in stack_deploys
	userAgent string
	// trigger is what started an automated deploy ("poll" or "webhook"); empty for one a person started.
	trigger string
	// request is the JSON of the request a person started the deploy with, with no override; it is stored in the job's meta
	// (metaRequest). Empty for an automatic deploy and for an operation that is not the deploy route's.
	request string
	// updateRequest is the same for an update the image update route started (metaUpdateRequest); empty for any other operation.
	updateRequest string
	// jobKind is the Kind of the job in the hub; empty is a deploy's.
	jobKind string
	// restores is the revision a roll back restores, 0 for any other operation.
	restores int64
	// items are the items the job starts with and run is the engine: it does the operation on the job's
	// context, reporting on r, and calls onDone once with the result before the job's last item ends.
	items []jobs.ItemSpec
	run   func(jctx context.Context, r *jobs.Reporter, onDone func(stackops.DeployResult))
	// accepted, when set, is called once the job has started and its deploy row is written, before the operation does anything
	// and before the answer is sent, with a context a cancel does not reach. A launch that is refused never calls it.
	accepted func(ctx context.Context)
	// record, when set, stores how the operation ended in place of recordDeployEnd, which is a deploy's: a stop
	// and a start take no revision.
	record func(ctx context.Context, deploy stackops.DeployRow, res stackops.DeployResult)
	// stopped, when set, replaces record and onFailed for an operation the server's shutdown cut off (jobs.Closing): nobody
	// cancelled it, so it is not a person's call to keep the stack as it is. It records what the stack's own deploy knows and leaves
	// whatever else the operation tracks open for restart recovery to find, as it does after a crash.
	stopped func(ctx context.Context, deploy stackops.DeployRow, res stackops.DeployResult)
	// onFailed, when set, runs inside the job once the operation ended failed after it changed a service and not by a cancel
	// (DeployResult.NeedsRestore), after record and before the lock is freed, so nobody else can write to the environment between
	// the failure and what undoes it. It is given a context a cancel does not reach: a write that began is finished. An image
	// update uses it to put the stack back by itself (plan 12-23, IMG-07, D-12). code is the failure's code.
	onFailed  func(ctx context.Context, r *jobs.Reporter, rev stackops.Snapshot, code string) error
	rendering revisionRendering
	// release frees the environment's operation lock; owned is set once the job holds it.
	release func()
	owned   *bool
	// deploy is the operation's row in stack_deploys, which runStackDeploy reads when the operation runs: launchStackDeploy fills it
	// once the job has started, and a bulk update's item writes it itself.
	deploy *stackops.DeployRow
	// persist is the context the end of the operation is recorded with, which a cancel does not reach. Nil means the context the
	// operation runs on, without its cancel.
	persist context.Context
}

// errDeployNotRecorded is what runStackDeploy answers for an operation whose deploy row was not written: nothing was run.
var errDeployNotRecorded = errors.New("the deploy was not recorded")

// runStackDeploy is what the job of a stack operation does once its deploy row is written (l.deploy): it runs the operation on r and,
// when it ends, records how it ended, undoes a failed one that changed a service (l.onFailed) and frees the environment's lock
// (l.release), all before the job reads as finished. launchStackDeploy runs it in a job of its own; a bulk update runs it for a stack's
// item in its own job, with a release that frees nothing.
func runStackDeploy(ctx context.Context, d StacksDeps, l launch, r *jobs.Reporter) error {
	if l.deploy == nil || l.deploy.ID == "" {
		return errDeployNotRecorded
	}
	persist := l.persist
	if persist == nil {
		persist = context.WithoutCancel(ctx)
	}
	deploy := *l.deploy
	actor, userAgent := l.p.AuditActor(), l.userAgent
	extra := deployOpts{Trigger: l.trigger}.auditExtras(l.p)
	onDone := func(res stackops.DeployResult) {
		if l.stopped != nil && res.Code == stackops.CodeCancelled && jobs.Closing(ctx) {
			l.stopped(persist, deploy, res)
			l.release()
			return
		}
		if l.record != nil {
			l.record(persist, deploy, res)
		} else {
			recordDeployEnd(persist, d, actor, userAgent, l.st, l.rev, deploy, l.mode, res, l.rendering, extra)
		}
		// What undoes a failed operation runs before the lock is free, in the same job.
		if l.onFailed != nil && res.NeedsRestore() {
			if err := l.onFailed(persist, r, l.rev, res.Code); err != nil {
				d.Log.Error("a failed stack operation could not be undone", "stack", l.st.ID, "revision", l.rev.Seq, "error", err)
			}
		}
		// The lock is free before the job reads as finished, so whoever sees it end can start the next
		// operation at once. Freeing it again when the run returns changes nothing.
		l.release()
	}
	l.run(ctx, r, onDone)
	return nil
}

// launchStackDeploy starts the job of a deploy or a roll back and records it, answering 202 with the
// job. The job needs the deploy row's ID and the row needs the job's ID, so the run waits on ready until
// the row is written. The job frees the lock when the operation ends, before the job reads as finished.
//
// The run waits for ready alone, not for its context: once the row is written, only the run ends it, so a
// cancel or a server stop that arrives first is run with a cancelled context and recorded as one. The handler
// closes ready on every path, a panic included, and waits on nothing of the hub's before it does, so a hub
// that is closing and waiting for its jobs is never waiting on itself.
func launchStackDeploy(ctx context.Context, d StacksDeps, l launch) (*StackDeployOutput, error) {
	// The last stop (D-55). Every path asks before it stores anything, so this one refuses only for a path that forgot, or
	// when the engine first said what the server's own container is after the path had asked. The revision made for the
	// operation goes again, and the caller frees the lock as for any launch that is refused.
	if err := refuseOwnStack(ctx, d, l.env, l.st); err != nil {
		dropRevision(context.WithoutCancel(ctx), d, l.st.ID, l.rev)
		return nil, err
	}
	repo := d.repo()
	ready := make(chan struct{})
	goOn := sync.OnceFunc(func() { close(ready) })
	defer goOn()
	var deploy stackops.DeployRow
	reqCtx := context.WithoutCancel(ctx)
	l.deploy, l.persist = &deploy, reqCtx
	kind := l.jobKind
	if kind == "" {
		kind = stackDeployJobKind
	}
	meta := map[string]string{
		metaStackID: l.st.ID, metaStackName: l.st.Name, metaMode: l.mode, metaStartedBy: l.p.Name, metaEnvName: l.env.Name,
	}
	if l.restores > 0 {
		meta[metaRevision] = itoa(l.restores)
	}
	if l.rev.Seq > 0 {
		meta[metaRecorded] = itoa(l.rev.Seq)
	}
	if l.trigger != "" {
		meta[metaTrigger] = l.trigger
	}
	if l.request != "" {
		meta[metaRequest] = l.request
	}
	if l.updateRequest != "" {
		meta[metaUpdateRequest] = l.updateRequest
	}
	if l.p.OnBehalfOf != "" {
		meta[metaOnBehalfOf] = clipName(ownerName(ctx, &repo, l.p.OnBehalfOf))
	}
	if l.rev.Git.Commit != "" {
		meta[metaCommit] = shortCommit(l.rev.Git.Commit)
	}
	spec := jobs.Spec{Kind: kind, EnvID: l.env.ID, Owner: stackJobOwner(l.p), Meta: meta, Items: l.items}
	if d.BeforeJob != nil {
		d.BeforeJob(ctx)
	}
	job, err := d.Jobs.StartFor(ctx, spec, func(jctx context.Context, r *jobs.Reporter) {
		// Declared first, so it runs last: the environment's lock is free by then, which is when the background
		// drift check can look at the stack again (D-22). Whatever the operation was, and however it ended.
		defer d.driftRecheck(l.env.ID, l.st.ID)
		defer l.release()
		<-ready
		if deploy.ID == "" {
			return // the row could not be written: the handler cancelled the job
		}
		_ = runStackDeploy(jctx, d, l, r)
	})
	if errors.Is(err, jobs.ErrTooMany) {
		dropRevision(reqCtx, d, l.st.ID, l.rev)
		return nil, httpx.TooManyJobs(problemTooManyDeploys, "You already have 5 jobs running. Wait for one to finish.")
	}
	if err != nil {
		dropRevision(reqCtx, d, l.st.ID, l.rev)
		return nil, stackInternal(d, "start the deploy job", l.env.ID, err)
	}
	// The job owns the lock now, and the holder can name it.
	*l.owned = true
	d.Locks.Attach(l.env.ID, job.ID)
	row, err := repo.StartDeploy(reqCtx, l.st.ID, l.env.ID, l.kind, l.rev.Seq, job.ID, l.p.Name)
	if err != nil {
		// The job has started and stays on record, cancelled: it no longer names the revision that is removed, whose
		// number the next one takes. Both are done before the job may run and free the lock.
		d.Jobs.DropMeta(job.ID, metaRecorded)
		dropRevision(reqCtx, d, l.st.ID, l.rev)
		_ = d.Jobs.Cancel(job.ID)
		return nil, stackInternal(d, "record the deploy", l.env.ID, err)
	}
	deploy = row
	if l.accepted != nil {
		l.accepted(reqCtx)
	}
	goOn()
	return &StackDeployOutput{CacheControl: "no-store", Body: StackDeployBody{JobID: job.ID, Revision: l.rev.Seq}}, nil
}

// driftRecheck asks the background drift check to look at a stack again, when it is wired.
func (d StacksDeps) driftRecheck(envID, stackID string) {
	if d.DriftRecheck != nil {
		d.DriftRecheck(envID, stackID)
	}
}

// revisionRendering stores the masked rendering of a revision: the stack as the deploy sent it, with
// each image shown as the pin it ran with.
type revisionRendering struct {
	repo   stackops.Repo
	loaded *stacks.Loaded
	masker stacks.Masker
}

func (r revisionRendering) store(ctx context.Context, snapshotID string, pins map[string]stacks.LivePin) error {
	out, err := stacks.Render(stacks.RenderInput{Loaded: r.loaded, Pins: pins, Masker: r.masker})
	if err != nil {
		return err
	}
	return r.repo.SetRendered(ctx, snapshotID, out)
}

// concurrentGate refuses a deploy of a draft that started before the newest good revision was
// deployed, unless the person has said they saw what changed. The browser asks for the
// acknowledgement too, but a deploy is never an overwrite of a newer one unseen because of a
// checkbox alone (D-09).
func concurrentGate(ctx context.Context, d StacksDeps, repo stackops.Repo, stackID, envID string, baseSeq int64, acknowledged bool) error {
	good, ok, err := repo.GoodRevisionInfo(ctx, stackID)
	if err != nil {
		return stackInternal(d, "read the running revision", envID, err)
	}
	if !ok || good.Seq <= baseSeq || acknowledged {
		return nil
	}
	return &huma.ErrorModel{
		Type: problemConcurrentUnacknowledged, Title: http.StatusText(http.StatusConflict), Status: http.StatusConflict,
		Detail: good.By + " deployed this stack after you started editing. Review what changed and confirm that you want to deploy your draft over it.",
		Errors: []*huma.ErrorDetail{{Location: "acknowledgeConcurrent", Message: "revision " + itoa(good.Seq)}},
	}
}

// recordDeployEnd stores how a deploy ended: the revision's outcome, the deploy row and the
// audit row. It runs before the job's last step is finished, so a job that reads as finished has
// already been recorded.
func recordDeployEnd(ctx context.Context, d StacksDeps, actor audit.Actor, userAgent string, st stackops.Stack, rev stackops.Snapshot, deploy stackops.DeployRow, mode string, res stackops.DeployResult, rendering revisionRendering, extra map[string]string) {
	state, outcome, result := stackops.DeployDone, stackops.OutcomeGood, audit.ResultSuccess
	resultWord := "done"
	switch {
	case res.Code == stackops.CodeCancelled:
		state, outcome, result, resultWord = stackops.DeployCancelled, stackops.OutcomeFailed, audit.ResultFailure, "cancelled"
	case !res.OK():
		state, outcome, result, resultWord = stackops.DeployFailed, stackops.OutcomeFailed, audit.ResultFailure, "failed"
	}
	wctx, cancel := doneActionAuditContext(ctx)
	defer cancel()
	cancelledBy := d.cancels.take(deploy.JobID)
	repo := d.repo()
	if err := repo.SetOutcome(wctx, rev.ID, outcome, "", ""); err != nil {
		d.Log.Error("could not mark a revision", "stack", st.ID, "revision", rev.Seq, "error", err)
	} else if outcome == stackops.OutcomeGood {
		// A deploy brings every service up as the file says, so a stack a person stopped is running again.
		if err := repo.SetStopped(wctx, st.ID, false); err != nil {
			d.Log.Warn("could not record that a deployed stack is running", "stack", st.ID, "error", err)
		}
		// The first good deploy of an adopted stack has put TierPlan's labels on every service: the adoption is no
		// longer pending, and the workloads are owned by the stack's ID alone from now on (D-16).
		if st.Adoption.Pending {
			if err := repo.ClearAdoptionPending(wctx, st.ID); err != nil {
				d.Log.Warn("could not end the pending adoption of a deployed stack", "stack", st.ID, "error", err)
			}
		}
		// The revision is the newest good one now, so its pins are the images it ran with.
		pins, perr := repo.GoodPins(wctx, st.ID)
		if perr == nil {
			perr = rendering.store(wctx, rev.ID, pins)
		}
		if perr != nil {
			d.Log.Warn("could not store the rendering of a revision", "stack", st.ID, "revision", rev.Seq, "error", perr)
		}
		// A stack made from a repository now runs this revision's commit: its settings and sync state follow it (D-08).
		if d.GitDeployed != nil && rev.Git.Commit != "" {
			d.GitDeployed(wctx, st.ID, rev)
		}
	}
	if err := repo.FinishDeploy(wctx, deploy.ID, state, res.FailedService, res.Code); err != nil {
		d.Log.Error("could not finish a deploy row", "stack", st.ID, "deploy", deploy.ID, "error", err)
	}
	// A revision an automatic deploy made that failed puts the stack in error; a cancelled one does not, a person did it.
	if state == stackops.DeployFailed && d.GitDeployFailed != nil && rev.Git.Commit != "" && rev.SyncTrigger != "" {
		msg := res.RefusalMessage
		if msg == "" {
			msg = stackops.CodeMessage(res.Code)
		}
		d.GitDeployFailed(wctx, st, rev, stackops.DeployFailure{Service: res.FailedService, Code: res.Code, Message: msg})
	}
	// The outcome is stored, so this revision is no longer pending and the deployed one is the newest good: prune
	// the stack to the instance's limit (D-01). A failure is logged and never fails the record.
	if _, err := repo.Prune(wctx, st.ID, d.revisionsKept()); err != nil {
		d.Log.Warn("could not prune the revisions of a stack", "stack", st.ID, "error", err)
	}
	// The stack's state is read from the cluster cache, so read the swarm again: a stack that reads
	// finished must not show what it ran before. A failed read leaves the last one. A standalone host's
	// snapshot was dropped by the write itself.
	if st.Target == stacks.TargetSwarm && d.Clusters != nil {
		rctx, cancelRead := context.WithTimeout(wctx, writeTimeout)
		_ = d.Clusters.Refresh(rctx, st.EnvID)
		cancelRead()
	}
	details := map[string]string{
		"stack": st.Name, "mode": mode, "result": resultWord, "revision": itoa(rev.Seq), "job": deploy.JobID,
		"services": itoa(int64(res.Services + res.Updated)), "code": res.Code,
	}
	if resultWord == "cancelled" && cancelledBy != "" {
		details["cancelledBy"] = cancelledBy
	}
	// A failed deploy whose hostname claims could not be put back says so: the names stay held (WR-11).
	if res.ClaimsRevertFailed {
		details["claimsRevert"] = "failed"
	}
	if rev.RestoredFrom > 0 {
		details["restoredFrom"] = itoa(rev.RestoredFrom)
	}
	// A revision made from a repository says which commit it ran.
	if rev.Git.Commit != "" {
		details["commit"] = rev.Git.Commit
	}
	// An automated deploy says what started it and whom it acted for, next to the system actor.
	for k, v := range extra {
		details[k] = v
	}
	if err := d.Audit.Record(wctx, audit.Entry{
		Actor: actor, Action: audit.ActionStackDeployed, TargetType: stackTargetType, TargetID: st.ID, EnvID: st.EnvID,
		Result: result, Reason: res.Code, IP: httpx.ClientIP(ctx), UserAgent: userAgent,
		Details: details,
	}); err != nil {
		d.Log.Error("could not audit a stack deploy", "stack", st.ID, "error", err)
	}
}

// targetProblem is the answer to an environment that is no longer what the stack was made for, or
// that this version cannot deploy to; any other error is a failure to read the environment.
func targetProblem(d StacksDeps, envID string, err error) error {
	switch {
	case errors.Is(err, stackops.ErrTargetChanged):
		return httpx.Problem(http.StatusConflict, problemTargetChanged,
			"This environment is no longer the kind of target this stack was created for, so it can't be reviewed or deployed here. Create a new stack for it.")
	case errors.Is(err, stackops.ErrTargetEngineMissing):
		return httpx.Problem(http.StatusConflict, problemTargetEngineAbsent, "This version cannot deploy to a standalone Docker host yet.")
	case errors.Is(err, stackops.ErrNoPolicy):
		return stackInternal(d, "policy", envID, err)
	}
	var invalid *stackops.ServicesInvalidError
	if errors.As(err, &invalid) {
		return servicesProblem(invalid)
	}
	return snapshotProblem(d.Log, envID, err)
}

// servicesProblem is the 422 for an update of images that names no service or one the stack does not have.
func servicesProblem(e *stackops.ServicesInvalidError) error {
	detail := "Choose at least one service to update."
	var details []*huma.ErrorDetail
	if !e.Empty {
		detail = "These services are not in the stack: " + strings.Join(e.Unknown, ", ") + "."
		for _, name := range e.Unknown {
			details = append(details, &huma.ErrorDetail{Location: "services", Message: name})
		}
	}
	return &huma.ErrorModel{
		Type: problemServicesInvalid, Title: http.StatusText(http.StatusUnprocessableEntity), Status: http.StatusUnprocessableEntity,
		Detail: detail, Errors: details,
	}
}

// holderSentence says what holds an environment's operation lock, without a stop: a stack operation
// names its stack, the janitor's clean-up (which names none) says the janitor is cleaning the
// environment, an ingress job says TierPlan is changing ingress there, and a bulk delete of unused
// images says they are being deleted there.
func holderSentence(envName string, h stackops.Holder) string {
	if h.Kind == stackops.HolderKindJanitor {
		return "The janitor is cleaning " + envName
	}
	if h.Kind == stackops.HolderKindImageUpdate {
		return "An image update of " + h.Workload + " is running on " + envName
	}
	if h.Kind == stackops.HolderKindServiceWrite {
		return "Service " + h.Workload + " is being changed on " + envName
	}
	if h.Kind == stackops.HolderKindIngress {
		return "TierPlan is changing ingress on " + envName
	}
	if h.Kind == stackops.HolderKindImageDelete {
		return "Unused images are being deleted on " + envName
	}
	return "Another stack operation is running on " + envName + ": " + h.StackName
}

// operationLocked is the 409 for an operation asked for while another holds the environment: it names
// the stack, the job and when it started, so the page can say who to wait for and open it. The
// janitor's hold names no stack: it names its kind and the run, and says the janitor is cleaning the
// environment. An image update's hold, and a Services-page create or edit's, names its kind, the workload and the job. A bulk
// delete of unused images is a request and not a job: its hold names its kind only.
func operationLocked(envName string, h stackops.Holder) error {
	started := rfc3339(h.Started)
	details := []*huma.ErrorDetail{
		{Location: "stack", Message: h.StackName},
		{Location: "job", Message: h.JobID},
		{Location: "started", Message: started},
		{Location: "stackId", Message: h.StackID},
	}
	if h.Kind == stackops.HolderKindJanitor {
		details = []*huma.ErrorDetail{
			{Location: "kind", Message: h.Kind},
			{Location: "runId", Message: h.RunID},
			{Location: "job", Message: h.JobID},
			{Location: "started", Message: started},
		}
	}
	if h.Kind == stackops.HolderKindIngress {
		details = []*huma.ErrorDetail{
			{Location: "kind", Message: h.Kind},
			{Location: "job", Message: h.JobID},
			{Location: "started", Message: started},
		}
	}
	if h.Kind == stackops.HolderKindImageDelete {
		details = []*huma.ErrorDetail{
			{Location: "kind", Message: h.Kind},
			{Location: "started", Message: started},
		}
	}
	if h.Kind == stackops.HolderKindImageUpdate || h.Kind == stackops.HolderKindServiceWrite {
		details = []*huma.ErrorDetail{
			{Location: "kind", Message: h.Kind},
			{Location: "workload", Message: h.Workload},
			{Location: "job", Message: h.JobID},
			{Location: "started", Message: started},
		}
	}
	return &huma.ErrorModel{
		Type: problemOperationLocked, Title: http.StatusText(http.StatusConflict), Status: http.StatusConflict,
		Detail: holderSentence(envName, h) + ", started " + started + ". Try again when it finishes.",
		Errors: details,
	}
}

// deployableProblem is the answer to a draft the check pipeline refused: a 422 stack_invalid that lists
// the check's masked problems, the very ones the review shows. Any other failure is the server's.
func deployableProblem(d StacksDeps, envID string, err error) error {
	var nd *stacks.NotDeployableError
	if errors.As(err, &nd) {
		return stackInvalidOrRefused(nd.Problems, "The stack has errors, so it can't be deployed. Review it and fix the problems it lists.")
	}
	return stackInternal(d, "check", envID, err)
}

// rollbackPrepareProblem is the answer to a revision that cannot be redeployed as it stands. m is the
// masker of the revision being restored: what the objects and conversion stages say is masked with it.
func rollbackPrepareProblem(err error, m stacks.Masker) error {
	var pe *stackops.PrepareError
	if !errors.As(err, &pe) {
		return huma.Error500InternalServerError("internal error")
	}
	switch pe.Stage {
	case stackops.PrepareLoad:
		var nd *stacks.NotDeployableError
		if errors.As(pe.Err, &nd) {
			return stackInvalidOrRefused(nd.Problems, "That version has errors now, so it can't be deployed again.")
		}
		return httpx.Problem(http.StatusUnprocessableEntity, problemComposeInvalid, "That version can't be read, so it can't be deployed again.")
	case stackops.PrepareObjects:
		return objectProblem(pe.Err, m)
	case stackops.PrepareConvert:
		return convertProblem(pe.Err, m)
	case stackops.PrepareIngress:
		// The server could not read the ingress switch; the revision is not at fault.
		return huma.Error500InternalServerError("could not read whether ingress is on for this environment, so nothing was changed")
	}
	var invalid *stackops.PinsInvalidError
	service := ""
	if errors.As(pe.Err, &invalid) {
		service = invalid.Service
	}
	return &huma.ErrorModel{
		Type: problemPinsInvalid, Title: http.StatusText(http.StatusUnprocessableEntity), Status: http.StatusUnprocessableEntity,
		Detail: "That version has no recorded image for " + service + ", so it can't be rolled back to. Deploy the stack again instead.",
		Errors: []*huma.ErrorDetail{{Location: "pins", Message: service}},
	}
}

// nameClashProblem is the 409 for a name that something TierPlan does not manage holds.
func nameClashProblem(name string) error {
	return &huma.ErrorModel{
		Type: problemNameClash, Title: http.StatusText(http.StatusConflict), Status: http.StatusConflict,
		Detail: stackops.NameClashMessage(name),
		Errors: []*huma.ErrorDetail{{Location: "name", Message: name}},
	}
}

// policyProblem is the 403 for a stack that uses host access the caller may not deploy, with each
// setting and its place (UI-SPEC, "Host escalation in the rendered stack").
func policyProblem(pol stackops.PolicyResult) error {
	if len(pol.Entries) == 0 {
		return &huma.ErrorModel{
			Type: problemComposeInvalid, Title: http.StatusText(http.StatusUnprocessableEntity), Status: http.StatusUnprocessableEntity,
			Detail: "The compose file can't be checked for host access, so it can't be deployed.",
		}
	}
	lines := make([]string, 0, len(pol.Entries))
	details := make([]*huma.ErrorDetail, 0, len(pol.Entries))
	for _, e := range pol.Entries {
		at := e.File + ":" + itoa(int64(e.Line))
		lines = append(lines, e.Text+" at "+at)
		details = append(details, &huma.ErrorDetail{Location: at, Message: e.Text})
	}
	return &huma.ErrorModel{
		Type: rbac.ReasonPrivilegedCompose, Title: http.StatusText(http.StatusForbidden), Status: http.StatusForbidden,
		Detail: "This stack uses settings that need Admin: " + strings.Join(lines, "; ") + ". Ask an administrator to deploy it.",
		Errors: details,
	}
}

// originOf is the origin a revision takes from the mode of the deploy that made it: an Update images deploy is
// OriginUpdate, any other OriginDeploy.
func originOf(mode string) string {
	if mode == deployModeUpdate {
		return stackops.OriginUpdate
	}
	return stackops.OriginDeploy
}

// deployModeOf reads the mode of a deploy request and the services an update names.
func deployModeOf(b StackDeployRequest) (mode string, update map[string]bool) {
	if b.Mode != deployModeUpdate {
		return deployModeDeploy, nil
	}
	update = make(map[string]bool, len(b.Services))
	for _, s := range b.Services {
		update[s] = true
	}
	return deployModeUpdate, update
}

// draftChanged is the 409 for a deploy of a draft that moved since the review.
func draftChanged(c *stackops.DraftConflictError) error {
	e, _ := draftConflict(c).(*huma.ErrorModel)
	e.Type = problemDraftChanged
	e.Detail = "The draft changed after you reviewed it. Review it again before you deploy."
	return e
}

// pinsProblem is the answer to reviewed pins that did not check out: 422 pins_invalid for a pin
// the server would not have chosen, the engine's own class for a read that failed.
func pinsProblem(d StacksDeps, envID string, err error) error {
	var invalid *stackops.PinsInvalidError
	if errors.As(err, &invalid) {
		return &huma.ErrorModel{
			Type: problemPinsInvalid, Title: http.StatusText(http.StatusUnprocessableEntity), Status: http.StatusUnprocessableEntity,
			Detail: "The images in this request don't match what the deploy would use for " + invalid.Service + ". Review the stack again.",
			Errors: []*huma.ErrorDetail{{Location: "pins", Message: invalid.Service}},
		}
	}
	return snapshotProblem(d.Log, envID, err)
}

// objectProblem is the 422 for a secret or config that has no usable content. The sentence names the
// object, which the stack's author chose and which may be built from a variable, so it is masked with m.
// Nothing here is built from an error's raw text.
func objectProblem(err error, m stacks.Masker) error {
	return &huma.ErrorModel{
		Type: problemComposeInvalid, Title: http.StatusText(http.StatusUnprocessableEntity), Status: http.StatusUnprocessableEntity,
		Detail: m.Mask(stackops.ObjectErrorDetail(err)),
	}
}

// convertProblem is the 422 for a compose file the converter cannot turn into swarm objects. The
// converter quotes the values it refuses (a dns entry, an endpoint mode, a published port), and those may
// have been interpolated from a secret variable, so a refusal from one arrives guarded (convert.GuardSecrets: the
// fixed sentence, with its cause out of reach of errors.As), and every Detail, Message and Location is masked
// with m as the second layer. The wording is stackops.ConvertDetail's; nothing here is built from an error's raw
// text. The type follows errors.Is, which a guarded error still answers; the per-field list is built only from
// an unguarded NotConvertedError.
func convertProblem(err error, m stacks.Masker) error {
	typ := problemComposeInvalid
	if errors.Is(err, convert.ErrNotConverted) {
		typ = problemComposeUnsupported
	}
	out := &huma.ErrorModel{
		Type: typ, Title: http.StatusText(http.StatusUnprocessableEntity), Status: http.StatusUnprocessableEntity,
		Detail: m.Mask(stackops.ConvertDetail(err)),
	}
	var nc *convert.NotConvertedError
	if errors.As(err, &nc) {
		out.Errors = make([]*huma.ErrorDetail, 0, len(nc.Fields))
		for _, f := range nc.Fields {
			out.Errors = append(out.Errors, &huma.ErrorDetail{Location: m.Mask(nc.Service), Message: m.Mask(f)})
		}
	}
	return out
}

func getStackJob(ctx context.Context, d StacksDeps, in *StackJobPathInput) (*StackJobOutput, error) {
	if d.Jobs == nil {
		return nil, httpx.Problem(http.StatusServiceUnavailable, problemJobsUnavail, "Deploys are not available right now.")
	}
	job, ok := d.Jobs.Get(in.JobID)
	if !ok || !stackJobOf(job, in.EnvID, in.StackID) {
		// Which 404 it is depends on the stack; a job of this stack needs no stack record (a removal deletes it).
		if _, err := d.repo().Stack(ctx, in.EnvID, in.StackID); err != nil {
			return nil, stackLookupProblem(d, in.EnvID, err)
		}
		return nil, httpx.Problem(http.StatusNotFound, problemStackJobNotFound, "This deploy is no longer here. Deploys are kept for 10 minutes after they end.")
	}
	return &StackJobOutput{CacheControl: "no-store", Body: stackJobBody(job, outputOf(d.Jobs, job.ID))}, nil
}

func stackJobBody(j jobs.Job, output []jobs.Output) StackJobBody {
	b := StackJobBody{
		ID: j.ID, StackID: j.Meta[metaStackID], Mode: j.Meta[metaMode], StartedBy: j.Meta[metaStartedBy], State: stackJobState(j),
		Revision: metaInt(j.Meta, metaRevision), Recorded: metaInt(j.Meta, metaRecorded),
		Trigger: j.Meta[metaTrigger], OnBehalfOf: j.Meta[metaOnBehalfOf], Commit: j.Meta[metaCommit],
		CreatedAt: rfc3339(j.CreatedAt), FinishedAt: rfc3339(j.FinishedAt), Items: make([]StackJobItemBody, 0, len(j.Items)),
		Output: make([]StackJobOutputLine, 0, len(output)),
	}
	if raw := j.Meta[metaRequest]; raw != "" {
		var req StackDeployRequest
		if err := json.Unmarshal([]byte(raw), &req); err != nil {
			slog.Debug("a deploy job's request does not decode and is left out", "job", j.ID, "error", err)
		} else {
			// The override is never kept; one that somehow is there is not answered either.
			req.VulnOverride = nil
			b.Request = &req
		}
	}
	b.UpdateRequest = decodeUpdateRequest(j.ID, j.Meta[metaUpdateRequest])
	for _, it := range j.Items {
		b.Items = append(b.Items, stackJobItemBody(it))
	}
	for _, o := range output {
		b.Output = append(b.Output, stackJobOutputLine(o))
	}
	return b
}

// revisionCreator is who a revision is recorded as made for. A person is themselves; an automatic deploy acts as a system
// principal on behalf of the person whose authority it runs on, and History shows the revision as an Auto-deploy "for"
// that person, so the system principal's own name would say nothing.
func revisionCreator(ctx context.Context, repo stackops.Repo, p *rbac.Principal) string {
	if p.OnBehalfOf != "" {
		if name := clipName(ownerName(ctx, &repo, p.OnBehalfOf)); name != "" {
			return name
		}
	}
	return p.Name
}

// clipName cleans a user's name for a job's meta: no control characters, at most 64 characters.
func clipName(s string) string {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s))
	if r := []rune(s); len(r) > 64 {
		s = string(r[:64])
	}
	return s
}

// metaInt reads a number out of a job's meta, 0 for one that is not there.
func metaInt(meta map[string]string, key string) int64 {
	n, _ := strconv.ParseInt(meta[key], 10, 64)
	return n
}

// stackJobState is the state of a deploy job as the console reads it. The hub calls a job partial
// when some of its items are done, so a deploy that was cancelled after its first steps would read
// partial; it reads cancelled when it was stopped by a cancel and nothing failed. An object the
// cleanup could not remove is not a failure of the deploy: it is reported on its own.
func stackJobState(j jobs.Job) string {
	if j.State != jobs.JobPartial && j.State != jobs.JobFailed {
		return j.State
	}
	cancelled := false
	for _, it := range j.Items {
		switch {
		case it.State == jobs.ItemFailed && it.Code != stackops.CodeRemoveFailed:
			return j.State
		case it.State == jobs.ItemCancelled && it.Code == stackops.CodeCancelled:
			cancelled = true
		}
	}
	if cancelled {
		return jobs.JobCancelled
	}
	return j.State
}

func stackJobOutputLine(o jobs.Output) StackJobOutputLine {
	return StackJobOutputLine{Seq: o.Seq, At: rfc3339(o.At), Text: o.Text}
}

// outputOf is the output log of a job, empty when the hub no longer has it.
func outputOf(hub *jobs.Hub, id string) []jobs.Output {
	out, _ := hub.Output(id)
	return out
}

func stackJobItemBody(it jobs.Item) StackJobItemBody {
	res := it.Result
	if res == nil {
		res = map[string]string{}
	}
	return StackJobItemBody{
		ID: it.ID, Label: it.Label, Parent: it.Parent, Kind: it.Kind, State: it.State, Code: it.Code, Message: it.Message,
		Detail: it.Detail, Current: it.Current, Total: it.Total, Unit: it.Unit, Result: res,
	}
}
