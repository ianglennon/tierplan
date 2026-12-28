// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/envs"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/stackops"
	"github.com/ianglennon/tierplan/internal/stacks"
	"github.com/ianglennon/tierplan/internal/store"
	"github.com/ianglennon/tierplan/internal/updates"
)

const (
	// checkNowTimeout is the longest a Check now request runs (D-01, D-10). What the check had stored by
	// then stays stored.
	checkNowTimeout = 60 * time.Second

	problemCheckTimedOut = "check_timed_out"

	// envCheckEvery is how often one person may check one environment's images (T-12-86).
	envCheckEvery = 10 * time.Second
)

// UpdatesDeps are the dependencies of the image update routes.
type UpdatesDeps struct {
	// Updates asks the registries and judges what they answered. Nil means update checks are not wired
	// and Check now answers 503.
	Updates *updates.Service
	Checker *rbac.Checker
	// Store, Audit and Policies are what the schedule routes save through (plan 12-11): the policy store
	// writes on the transaction the audit row is recorded in. Nil means those routes answer 500.
	Store    *store.Store
	Audit    *audit.Writer
	Policies *updates.PolicyStore
	// Scheduler gives the time zone the schedules are read in. Nil means the server's local zone.
	Scheduler UpdateScheduler
	// Applier updates workloads to their newer image (plan 12-15). Nil means the update routes answer 503.
	Applier *updates.Applier
	// Stacks are what a stack's update is deployed with (plan 12-18): the update is a revision of the stack, deployed by the
	// stack's own engine, in its own job. Its Jobs must be the applier's hub and its Locks the applier's lock.
	Stacks StacksDeps
	// Starts is what the start routes share: the slots and the stop signal of their waits. Nil waits for no job.
	Starts *JobStarts
	// FleetRunTimeout is how long a fleet update run may take to judge and start its environments. Zero means
	// fleetRunTimeout.
	FleetRunTimeout time.Duration
	// Heartbeat is how often an idle update stream gets a ping, MaxStreamsPerUser how many one person may hold open
	// and MaxLifetime how long one may live. Zero takes the defaults.
	Heartbeat, MaxLifetime time.Duration
	MaxStreamsPerUser      int
	// Now is the clock; it defaults to time.Now.
	Now func() time.Time
	// Log receives server-side failures. Nil means slog.Default().
	Log *slog.Logger
}

// UpdateScheduler is what the routes ask of the update check scheduler. *updates.Scheduler is one.
type UpdateScheduler interface {
	// Location is the time zone the schedules are read in.
	Location() *time.Location
}

func (d UpdatesDeps) log() *slog.Logger {
	if d.Log != nil {
		return d.Log
	}
	return slog.Default()
}

func (d UpdatesDeps) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// location is the time zone schedules are read in: the scheduler's, else the server's local zone.
func (d UpdatesDeps) location() *time.Location {
	if d.Scheduler != nil {
		return d.Scheduler.Location()
	}
	return time.Local
}

// UpdateInfoBody is what the page says about the image of one workload (D-03). It carries TierPlan's
// words only: a state, a reason code and the digests, never the registry's own text.
type UpdateInfoBody struct {
	State            string             `json:"state" enum:"update_available,updating,busy,queued,up_to_date,check_stale,check_failed,rolled_back,rollback_failed,not_from_registry,pinned_in_file,not_checked,skipped,ignored" doc:"What is known about the image: update_available (the tag points at a digest the service does not run), up_to_date, check_stale (up to date when last checked, but that was too long ago), check_failed (see reason; never read as up to date), not_checked (no check yet), pinned_in_file (the file names a digest, not a tag), not_from_registry (the service names no digest to compare), and the states of an update in progress or finished: updating, busy, queued, rolled_back, rollback_failed, skipped, ignored"`
	Reason           string             `json:"reason" enum:",auth,rate_limited,unreachable,not_found,unsupported,other" doc:"Why the last check failed, in TierPlan's words; empty unless state is check_failed"`
	Registry         string             `json:"registry" doc:"The registry host the image is checked at; empty when the image cannot be checked"`
	Repository       string             `json:"repository" doc:"The repository below the registry host; empty when the image cannot be checked"`
	Tag              string             `json:"tag" doc:"The tag that is followed; empty for an image named by digest alone"`
	RunningDigest    string             `json:"runningDigest" doc:"The digest the service runs, from its spec; empty when its spec names none"`
	RemoteDigest     string             `json:"remoteDigest" doc:"The digest the tag pointed at when it was last checked successfully; empty before any check did"`
	ChangedPlatforms []string           `json:"changedPlatforms" doc:"For a multi-platform image, the platforms the service runs on whose image changed (linux/amd64). Empty when none is named"`
	CheckedAt        string             `json:"checkedAt" format:"date-time" doc:"When the tag was last checked, whatever came of it; empty when it never was"`
	SuccessAt        string             `json:"successAt" format:"date-time" doc:"When a check of the tag last succeeded; empty when none did"`
	Note             string             `json:"note" enum:",running_index_gone,may_be_stale" doc:"A plain-words addition: running_index_gone (the registry no longer serves the image index the service runs, so what changed cannot be told) or may_be_stale (the check may be out of date); empty for most states"`
	Ignore           *UpdateIgnoreBody  `json:"ignore,omitempty" doc:"Set when the state is skipped or ignored: which, how far it reaches, who chose it and when"`
	Task             bool               `json:"task" doc:"True for a task container of a swarm service: its update is the service's, so it cannot be updated on its own"`
	Holder           *UpdateHolderBody  `json:"holder,omitempty" doc:"Set when the state is busy: who holds the environment's operation lock, which an update cannot start under"`
	JobID            string             `json:"jobId,omitempty" doc:"Left out unless set: when the state is updating, the update's job, which GET /api/env/{envId}/update-jobs/{jobId} follows"`
	Failure          *UpdateFailureBody `json:"failure,omitempty" doc:"Left out unless set: when the state is rolled_back or rollback_failed, the update that failed with the version the tag still points at, which is not offered again until the tag points at another"`
	Refusal          string             `json:"refusal,omitempty" enum:"compose_unmanaged,task_container,own_service" doc:"Left out unless set: why it gets no one-click update whatever its state. compose_unmanaged (only on a container: it belongs to a Compose project TierPlan does not manage, so the action reads Adopt to update), task_container (only on a container: a task container of a swarm service is updated through its service) or own_service (TierPlan runs in this service or in the stack or Compose project it is updated with, so TierPlan is updated in Settings > About)"`
}

// UpdateFailureBody is the update of a workload that failed and was put back (IMG-07, D-14).
type UpdateFailureBody struct {
	Digest         string `json:"digest" doc:"The digest the update failed with: the version that is not offered again"`
	Reason         string `json:"reason" doc:"Why it failed, as a stable code: pull_failed, didnt_start, timeout, unhealthy, engine_error, service_rejected and so on"`
	At             string `json:"at" format:"date-time" doc:"When it failed"`
	RollbackFailed bool   `json:"rollbackFailed" doc:"True when putting the previous version back failed too, so the workload may still be running the version that failed"`
	JobID          string `json:"jobId,omitempty" doc:"Left out unless known: the update's job, which GET /api/env/{envId}/update-jobs/{jobId} follows while TierPlan still keeps it"`
}

// UpdateHolderBody is who holds an environment's operation lock, as the Busy badge and the confirm name them.
type UpdateHolderBody struct {
	Kind     string `json:"kind" enum:"git_deploy,deploy,rollback,janitor,update,ingress,service,image_delete" doc:"What holds the lock: git_deploy (a stack's automatic deploy from git), deploy (any other stack operation that deploys, stops, starts or removes), rollback, janitor, update (an image update, or a stack's Update images), ingress (TierPlan is switching an environment's ingress on or changing it), service (a create or an edit on the Services page that the scan gate checks; workload names the service), or image_delete (unused images are being deleted in bulk)"`
	By       string `json:"by" doc:"Who started it, as a name; for an automatic deploy a system name"`
	Started  string `json:"started" format:"date-time" doc:"When it started"`
	Workload string `json:"workload,omitempty" doc:"Left out unless set: for an image update, the service, container or stack being updated"`
	Stack    string `json:"stack,omitempty" doc:"Left out unless set: the stack a stack operation is on"`
}

// holderBodyOf turns the holder of an operation lock into its kind (updates.HolderKind) and who.
func holderBodyOf(h stackops.Holder) UpdateHolderBody {
	return UpdateHolderBody{Kind: updates.HolderKind(h), By: h.By, Started: rfc3339(h.Started), Workload: h.Workload, Stack: h.StackName}
}

// updateInfoOf turns a verdict into its answer. w is the workload the verdict is for, which names the
// image that is followed.
func updateInfoOf(v updates.Verdict, w updates.Workload) *UpdateInfoBody {
	b := &UpdateInfoBody{
		State: string(v.State), Reason: string(v.Reason),
		RunningDigest: v.RunningDigest, RemoteDigest: v.RemoteDigest,
		ChangedPlatforms: append([]string{}, v.ChangedPlatforms...),
		CheckedAt:        rfc3339(v.CheckedAt), SuccessAt: rfc3339(v.SuccessAt),
		Note: v.Note, Task: w.Task, Ignore: updateIgnoreOf(v.Ignore), JobID: v.JobID,
	}
	// A swarm service is written alone or as part of its stack, and the own one neither way (D-55). The own container keeps what
	// it has (containerRefusal).
	if w.Kind == fleetKindService && w.Own {
		b.Refusal = updates.NotUpdatableOwn
	}
	if v.Holder != nil {
		h := holderBodyOf(*v.Holder)
		b.Holder = &h
	}
	if f := v.Failure; f != nil {
		b.Failure = &UpdateFailureBody{
			Digest: f.Digest, Reason: f.Reason, At: rfc3339(f.FailedAt), RollbackFailed: f.RollbackFailed, JobID: v.FailureJob,
		}
	}
	if w.Checkable() {
		b.Registry, b.Repository, b.Tag = w.Ref.Domain, w.Ref.Path, w.Ref.Tag
	}
	return b
}

// StackUpdateBody is what the page says about the images of a whole stack: its workloads' states rolled up
// (UI-SPEC "Stack aggregate"). Only the workloads that can be checked count.
type StackUpdateBody struct {
	State        string   `json:"state" enum:"update_available,updating,busy,queued,up_to_date,check_stale,check_failed,rolled_back,rollback_failed,not_checked,skipped,ignored,none" doc:"The first that applies of: updating, busy, queued, update_available, rollback_failed, rolled_back, check_failed, not_checked, ignored or skipped (when every other checkable workload is one), check_stale, up_to_date. up_to_date only when every checkable workload is up to date. none when no workload of the stack can be checked (see notCheckable): never read as up to date"`
	Count        int      `json:"count" minimum:"0" doc:"How many workloads have an update available; set when state is update_available, 0 otherwise"`
	NotCheckable []string `json:"notCheckable" enum:"pinned_in_file,not_from_registry" doc:"Why some workloads of the stack are not part of the state: pinned_in_file (the file names a digest, not a tag) or not_from_registry (the image has no registry to ask). With state none these are the reasons nothing can be checked"`
	PullFailed   bool     `json:"pullFailed,omitempty" doc:"Left out unless true: with state rolled_back, every workload that reads rolled back failed at the pull of its image, so the update changed nothing and nothing was rolled back. False for a stack where a workload really was put back"`
}

// stackUpdateOf turns a stack's roll-up into its answer.
func stackUpdateOf(v updates.StackVerdict) *StackUpdateBody {
	b := &StackUpdateBody{State: string(v.State), Count: v.Count, PullFailed: v.PullFailed, NotCheckable: make([]string, 0, len(v.NotCheckable))}
	for _, s := range v.NotCheckable {
		b.NotCheckable = append(b.NotCheckable, string(s))
	}
	return b
}

// CheckUpdatesBody is the answer of Check now.
type CheckUpdatesBody struct {
	Checked int `json:"checked" doc:"How many distinct images (registry, repository and tag) were asked about"`
	Updates int `json:"updates" doc:"How many of the environment's services have an update available now, judged platform by platform"`
	Failed  int `json:"failed" doc:"How many images could not be checked; each service's update object says why"`
}

// CheckUpdatesOutput wraps CheckUpdatesBody for huma.
type CheckUpdatesOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         CheckUpdatesBody
}

// RegisterUpdates registers the image update routes.
func RegisterUpdates(r *httpx.Router, d UpdatesDeps) {
	// One check of an environment per person every ten seconds: a button pressed twice is one check, and a script cannot
	// turn the route into a stream of registry requests.
	limiter := &intervalLimiter{every: envCheckEvery}
	httpx.Register(r, huma.Operation{
		OperationID: "checkEnvironmentUpdates", Method: http.MethodPost, Path: "/api/env/{envId}/updates/check",
		Summary: "Check the environment's images for updates now",
		Description: "Asks the registries what each image tag of the environment's swarm services points at now, with one manifest request for each distinct image and no more, and stores the answers. " +
			"Answers within 60 seconds with how many images were asked about, how many of the environment's services and containers have an update available (judged for the platforms each runs on; a swarm service's task containers count once, as the service) and how many images could not be checked; " +
			"a check that takes longer is 504 check_timed_out, and what it had learned stays stored. " +
			"The services and containers lists carry the outcome for each. One request per 10 seconds per caller and environment: another is 429 " + problemTooManyRequests + ". " +
			"Needs updates.check (Operator) on the environment.",
		Tags: []string{"environments"},
	}, rbac.Requirement{Perm: rbac.PermUpdatesCheck, Scope: rbac.ScopeEnvironment},
		func(ctx context.Context, in *EnvironmentPathInput) (*CheckUpdatesOutput, error) {
			env := httpx.EnvFrom(ctx)
			if env == nil {
				return nil, huma.Error500InternalServerError("internal error")
			}
			if p := httpx.PrincipalFrom(ctx); p != nil && !limiter.allow(p.ID+"\x00"+env.ID, d.now()) {
				return nil, httpx.Problem(http.StatusTooManyRequests, problemTooManyRequests, "Too many checks. Wait 10 seconds and try again.")
			}
			body, err := checkEnvironmentUpdates(ctx, d, env.ID)
			if err != nil {
				return nil, err
			}
			return &CheckUpdatesOutput{CacheControl: "no-store", Body: body}, nil
		})
	registerUpdatePolicy(r, d)
	registerUpdateIgnores(r, d)
	registerUpdateRun(r, d)
	registerFleetBulk(r, d)
	registerImageUpdatePreview(r, d)
	registerUpdateJobs(r, d)
}

// checkEnvironmentUpdates checks the images of an environment's services now and counts what it found.
func checkEnvironmentUpdates(ctx context.Context, d UpdatesDeps, envID string) (CheckUpdatesBody, error) {
	u := d.Updates
	if u == nil || u.Clusters == nil || u.Checker == nil {
		return CheckUpdatesBody{}, httpx.Problem(http.StatusServiceUnavailable, "", "Update checks are not available on this server.")
	}
	cctx, cancel := context.WithTimeout(ctx, checkNowTimeout)
	defer cancel()
	res, err := u.CheckNow(cctx, envID)
	switch {
	case err == nil:
	case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
		return CheckUpdatesBody{}, httpx.Problem(http.StatusGatewayTimeout, problemCheckTimedOut, "The check took longer than 60 seconds. What it learned is kept; check again.")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return CheckUpdatesBody{}, httpx.Problem(http.StatusServiceUnavailable, "", "The check was cut short.")
	default:
		return CheckUpdatesBody{}, snapshotProblem(d.log(), envID, err)
	}
	// CheckResult.Updates counts workloads whose running digest differs from the tag's, which a rebuild of a
	// platform nobody runs also does. The count shown is the one the verdicts give.
	return CheckUpdatesBody{Checked: res.Checked, Updates: countUpdates(cctx, d, envID), Failed: res.Failed}, nil
}

// countUpdates counts the services and containers of an environment whose verdict is update_available. A
// verdict that cannot be read is logged and counts none: the lists say what each one is.
func countUpdates(ctx context.Context, d UpdatesDeps, envID string) int {
	n, err := d.Updates.Count(ctx, envID)
	if err != nil {
		d.log().Warn("could not judge the images to count their updates", "environment", envID, "error", err)
		return 0
	}
	return n
}

// problemUpdateChecksUnavail is the type of the 503 a list filtered by update answers when it cannot tell which workloads have one. It
// is not environment_offline: the environment answered, its verdicts could not be read.
const problemUpdateChecksUnavail = "update_checks_unavailable"

// errUpdatesUnread says the stored verdicts could not be read, or there is nothing to read them with.
var errUpdatesUnread = errors.New("the image update verdicts could not be read")

// updatesUnread is what a list answers when it was asked to keep only the updates available and the verdicts
// could not be read: an empty list would say nothing has an update, which nothing judged.
func updatesUnread() error {
	return httpx.Problem(http.StatusServiceUnavailable, problemUpdateChecksUnavail, "Update checks are not available right now.")
}

// containerUpdates judges the images of the containers of agg, keyed by container ID, with the workload each
// verdict is for. A failure to read the verdicts is logged and returned with none: a list shows no update
// objects for it, and the filter by update refuses.
func containerUpdates(ctx context.Context, u *updates.Service, log *slog.Logger, envID string, agg envs.Aggregate) (updates.ContainerJudgement, error) {
	if u == nil {
		return updates.ContainerJudgement{}, errUpdatesUnread
	}
	j, err := u.ContainerJudgements(ctx, envID, agg)
	if err != nil {
		log.Warn("could not judge the images of the containers", "environment", envID, "error", err)
		return updates.ContainerJudgement{}, err
	}
	return j, nil
}

// updateOfContainer is the update object of one container, nil when it has none. known are the stacks TierPlan manages in its
// environment, which decide whether a container of a Compose project is one TierPlan can update.
func updateOfContainer(j updates.ContainerJudgement, id string, known stackIDs) *UpdateInfoBody {
	if v, ok := j.Verdicts[id]; ok {
		b := updateInfoOf(v, j.Workloads[id])
		b.Refusal = containerRefusal(j.Workloads[id], known)
		return b
	}
	return nil
}

// refuseOwnStack marks the update object of a service of a stack that holds TierPlan, when TierPlan manages that stack: an
// update of one of its services is a deploy of the stack, which is refused as a whole (D-55). A service of a stack that was only
// found on the engine is written alone, so it keeps its update.
func refuseOwnStack(b *UpdateInfoBody, w updates.Workload, known stackIDs) {
	if w.OwnStack && known.confirmedFor(w.Stack, w.Labels) != "" {
		b.Refusal = updates.NotUpdatableOwn
	}
}

// containerRefusal is why a container gets no one-click update of its own, empty when it does or is updated through a stack
// TierPlan manages: a task container is updated through its service, a container of a Compose project TierPlan does not
// manage is adopted first (D-21), and a project TierPlan manages and runs in is not updated here (D-55). A container of a
// managed stack carries that stack's ID and the stack states it.
func containerRefusal(w updates.Workload, known stackIDs) string {
	_, stackID, _ := stackOwner(w.Labels)
	switch {
	case w.Task:
		return updates.NotUpdatableTaskContainer
	case w.Labels[stacks.LabelComposeProject] == "":
		return ""
	case stackID != "" && known.confirmedFor(containerStack(w.Labels), w.Labels) != "":
		if w.OwnStack {
			return updates.NotUpdatableOwn
		}
		return ""
	}
	return updates.NotUpdatableComposeUnmanaged
}
