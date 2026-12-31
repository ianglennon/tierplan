// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"errors"
	"net/http"
	"reflect"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/selfupdate/driver"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// UpdateStarter is what starts a one-click update of TierPlan (driver.Driver).
type UpdateStarter interface {
	Start(ctx context.Context, req driver.Request) (driver.Started, error)
	// Pending is the plan of an update that has begun in this process. Until the server has closed, no file says it.
	Pending() (selfupdatewire.Plan, bool)
}

// StartSelfUpdateBody is all a caller says to start an update. It names no version and no image: what runs is what is
// offered (D-03).
type StartSelfUpdateBody struct {
	// CurrentPassword has no length limit in the schema, so that a refused one is never part of the answer.
	CurrentPassword string `json:"currentPassword" doc:"The caller's own password, asked for again. At most 1024 bytes"`
	Confirmation    string `json:"confirmation" maxLength:"128" doc:"The confirmation value of GET /api/settings/update-readiness, read with the release that was shown"`
}

// StartSelfUpdateInput is the request of the start.
type StartSelfUpdateInput struct {
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	Body      StartSelfUpdateBody
}

// StartedSelfUpdateBody answers a start that began.
type StartedSelfUpdateBody struct {
	httpx.JobLink
	UpdateID           string `json:"updateId" doc:"The update's ID. GET /api/settings/self-update tells how this update ended under it"`
	JobID              string `json:"jobId" doc:"The job of the update. After TierPlan has started again it is read at statusUrl"`
	GiveUpAfterSeconds int    `json:"giveUpAfterSeconds" doc:"How long a page may wait for the update to end before it says that something is wrong"`
}

// StartSelfUpdateOutput wraps StartedSelfUpdateBody for huma.
type StartSelfUpdateOutput struct {
	httpx.JobLocation
	CacheControl string `header:"Cache-Control"`
	Body         StartedSelfUpdateBody
}

// StartSelfUpdateProblem is a start that was refused: a problem whose type says why, with the readiness checks for
// not_ready.
type StartSelfUpdateProblem struct {
	huma.ErrorModel
	Checks []ReadinessCheckBody `json:"checks,omitempty" nullable:"false" doc:"Every readiness check of the install as it was made while changes were held, in the form of GET /api/settings/update-readiness; only for not_ready"`
}

// startRefusals is the sentence of each refusal of the driver.
var startRefusals = map[driver.Code]string{
	driver.CodeShapeUnsupported:        "TierPlan as it is installed here cannot be updated in one click.",
	driver.CodeInstallUnreadable:       "Docker did not answer, so TierPlan cannot read how it is installed. Try again.",
	driver.CodeOfferChanged:            "The release on offer is not the one that was confirmed.",
	driver.CodeImageSettingsUnreadable: "The settings of the running image cannot be read, so they cannot be carried over to a new one.",
	driver.CodeDataVolumeUnsupported:   "The data volume cannot hold the files of an update.",
	driver.CodeReleaseNotVerified:      "The release on offer is not verified.",
	driver.CodeBusy:                    "Work in progress did not end in time.",
	driver.CodeNotReady:                "A readiness check did not pass.",
	driver.CodeUpdateInProgress:        "An update of TierPlan is under way already.",
	driver.CodeRolloutRunning:          "An update of the proxies and agents is still running.",
}

// RegisterSelfUpdateStart registers POST /api/settings/self-update/start, the one request that makes TierPlan replace
// itself (SELF-03). It needs a global permission that no token ever holds and asks for the password again (D-01, D-02).
// With no driver in the dependencies the route is there all the same and answers 409.
func RegisterSelfUpdateStart(r *httpx.Router, d SettingsDeps) {
	access := d.Access
	if access.Log == nil {
		access.Log = d.Log
	}
	schemas := r.API().OpenAPI().Components.Schemas
	problem := func(t reflect.Type, name string) map[string]*huma.MediaType {
		return map[string]*huma.MediaType{"application/problem+json": {Schema: schemas.Schema(t, true, name)}}
	}
	httpx.Register(r, huma.Operation{
		OperationID: "startSelfUpdate",
		Method:      http.MethodPost,
		Path:        "/api/settings/self-update/start",
		Summary:     "Update TierPlan itself",
		Description: "Starts the one-click update of this TierPlan to the release on offer. The body is the caller's password and the confirmation value of GET /api/settings/update-readiness, " +
			"and nothing else: no version, image or registry can be named, and nothing can be forced. " +
			"Changes are held, the work in progress is waited for and the readiness checks are made again; then TierPlan closes and a helper replaces it. " +
			"202 with the update's job; the server closes right after it. " +
			"422 validation_failed with current_password_incorrect on body.currentPassword, and 429 rate_limited after too many tries, counted with every other password question. " +
			"409 offer_changed, update_in_progress, rollout_running (an update of the proxies and agents is still running; one that has halted is closed by this start and does not refuse it), not_ready (with the checks), busy, release_not_verified, shape_unsupported, install_unreadable (Docker did not answer; try again), image_settings_unreadable, data_volume_unsupported or " +
			problemSelfUpdateUnavailable + "; a start that is refused changes nothing. 503 updating while changes are held for an update. " +
			"shape_unsupported means that this install cannot be updated in one click, as capability of GET /api/settings/install says, a swarm node demoted meanwhile included. " +
			"A swarm service on a manager is asked for the check swarm too. " +
			"Needs self_update.manage, an instance admin's permission. No API token can call it, so it takes no Idempotency-Key: there is no script that would send it again, " +
			"and a second start is refused while the first one runs. It takes no wait: the server that would answer is the one that is replaced.",
		Tags:          []string{"settings"},
		DefaultStatus: http.StatusAccepted,
		Responses: map[string]*huma.Response{
			"409": {
				Description: "The start was refused and nothing changed",
				Content:     problem(reflect.TypeFor[StartSelfUpdateProblem](), "StartSelfUpdateProblem"),
			},
			// A second answer makes huma leave out the default error answer it adds for one, so it is stated here.
			"default": {Description: "Error", Content: problem(reflect.TypeFor[huma.ErrorModel](), "ErrorModel")},
		},
	}, rbac.Requirement{Perm: rbac.PermSelfUpdateManage, Scope: rbac.ScopeGlobal}, func(ctx context.Context, in *StartSelfUpdateInput) (*StartSelfUpdateOutput, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		if d.UpdateDriver == nil {
			return nil, httpx.Problem(http.StatusConflict, problemSelfUpdateUnavailable, "This server cannot update itself.")
		}
		if len(in.Body.CurrentPassword) > maxTokenPassword {
			return nil, validationProblem("body.currentPassword", "too_long")
		}
		// Before anything is read about the offer or the install: a session alone starts nothing and learns nothing.
		if err := checkTokenPassword(ctx, access, p, in.Body.CurrentPassword, audit.ActionUpdateStarted, in.UserAgent, nil); err != nil {
			return nil, err
		}
		started, err := d.UpdateDriver.Start(ctx, driver.Request{
			Actor:        selfupdatewire.Actor{ID: p.ID, Name: p.Name},
			Confirmation: in.Body.Confirmation,
			IP:           httpx.ClientIP(ctx),
			UserAgent:    in.UserAgent,
			// This request is one of those that change something, so the start must not wait for it.
			Own: 1,
		})
		var refused *driver.Refusal
		switch {
		case errors.As(err, &refused):
			return nil, refusedStart(ctx, d, p, refused, in.UserAgent)
		case err != nil:
			d.Log.Error("settings request failed", "step", "start an update of TierPlan", "error", err)
			// A start that failed is an attempt all the same, and is recorded unless the driver has done it.
			if !errors.Is(err, driver.ErrRecorded) {
				if err := recordFailedStart(context.WithoutCancel(ctx), d, p, reasonInternalError, in.UserAgent); err != nil {
					d.Log.Error("settings request failed", "step", "audit a failed start of an update", "error", err)
				}
			}
			return nil, huma.Error500InternalServerError("internal error")
		}
		// The server is closing by now: nothing is read between here and the answer.
		return &StartSelfUpdateOutput{CacheControl: "no-store", Body: StartedSelfUpdateBody{
			UpdateID: started.UpdateID, JobID: started.JobID, GiveUpAfterSeconds: int(started.GiveUpAfter.Seconds()),
		}}, nil
	})
}

// reasonInternalError is the reason, in the audit log, of a start that failed for no reason the driver has a code for.
const reasonInternalError = "internal_error"

// recordFailedStart writes the row of a start that did not begin, with the release it was to when that can be told.
func recordFailedStart(ctx context.Context, d SettingsDeps, p *rbac.Principal, reason, userAgent string) error {
	entry := audit.Entry{
		Actor: p.AuditActor(), Action: audit.ActionUpdateStarted, TargetType: audit.TargetTypeTierPlan,
		Result: audit.ResultFailure, Reason: reason, IP: httpx.ClientIP(ctx), UserAgent: userAgent,
	}
	if d.Releases != nil {
		if target, err := d.Releases.Target(ctx); err != nil {
			d.Log.Warn("cannot tell which release a failed start of an update was to", "error", err)
		} else if target.Version != "" {
			entry.TargetID, entry.Details = target.Version, map[string]string{"to": target.Version}
		}
	}
	return d.Audit.Record(ctx, entry)
}

// refusedStart records a start that the driver refused, which the driver does not do itself, and returns the problem
// that tells it.
func refusedStart(ctx context.Context, d SettingsDeps, p *rbac.Principal, refused *driver.Refusal, userAgent string) error {
	// The row is written whatever becomes of the request.
	if err := recordFailedStart(context.WithoutCancel(ctx), d, p, string(refused.Code), userAgent); err != nil {
		d.Log.Error("settings request failed", "step", "audit a refused start of an update", "error", err)
		return huma.Error500InternalServerError("internal error")
	}
	problem := &StartSelfUpdateProblem{ErrorModel: huma.ErrorModel{
		Title: http.StatusText(http.StatusConflict), Status: http.StatusConflict,
		Type: string(refused.Code), Detail: startRefusals[refused.Code],
	}}
	if len(refused.Checks) > 0 {
		problem.Checks = readinessChecks(refused.Checks)
	}
	return problem
}
