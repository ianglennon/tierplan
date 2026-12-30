// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/jobs"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/selfupdate/driver"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// UpdateDownloader is what downloads the image of the release on offer (driver.Driver).
type UpdateDownloader interface {
	Download(ctx context.Context, req driver.DownloadRequest) (string, error)
	CancelDownload(ctx context.Context, jobID string) (jobs.Job, error)
	LastDownload(ctx context.Context) (driver.Downloaded, bool, error)
}

// problemDownloadFinished is the 409 of a cancel of a download that has ended.
const problemDownloadFinished = "download_finished"

// problemTooManyDownloads is the 429 for an admin who already has the most jobs running.
const problemTooManyDownloads = "too_many_jobs"

// DownloadSelfUpdateInput is the request that starts a download: it says nothing but who asks and how to answer.
type DownloadSelfUpdateInput struct {
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	JobStartParams
	IdempotencyParams
}

// DownloadSelfUpdateBody answers a download that runs.
type DownloadSelfUpdateBody struct {
	httpx.JobLink
	JobOutcome
	JobID string `json:"jobId" doc:"The download's job, the one that ran already when there is one. Follow it at statusUrl"`
}

// DownloadSelfUpdateOutput wraps DownloadSelfUpdateBody for huma.
type DownloadSelfUpdateOutput struct {
	httpx.JobLocation
	JobReplay
	Status       int
	CacheControl string `header:"Cache-Control"`
	Body         DownloadSelfUpdateBody
}

// CancelSelfUpdateDownloadInput names the download to cancel.
type CancelSelfUpdateDownloadInput struct {
	JobID string `path:"jobId" maxLength:"64" doc:"The download's job"`
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
}

// CancelSelfUpdateDownloadOutput is the job of a cancelled download.
type CancelSelfUpdateDownloadOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         JobBody
}

// downloadRefusals is the sentence of each refusal of a download.
var downloadRefusals = map[driver.Code]string{
	driver.CodeShapeUnsupported:  startRefusals[driver.CodeShapeUnsupported],
	driver.CodeInstallUnreadable: startRefusals[driver.CodeInstallUnreadable],
	driver.CodeOfferChanged:      "There is no release on offer to download.",
	driver.CodeUpdateInProgress:  startRefusals[driver.CodeUpdateInProgress],
}

// RegisterSelfUpdateDownload registers the two requests of the download of the release on offer (D-07): it starts a
// job, and it is cancelled. Both need the permission of the start of an update, which no token ever holds (D-03). With
// no downloader in the dependencies the routes are there all the same and answer 409.
func RegisterSelfUpdateDownload(r *httpx.Router, d SettingsDeps) {
	manage := rbac.Requirement{Perm: rbac.PermSelfUpdateManage, Scope: rbac.ScopeGlobal}
	unavailable := func() error {
		return httpx.Problem(http.StatusConflict, problemSelfUpdateUnavailable, "This server cannot update itself.")
	}

	registerStart(r, d.Starts, huma.Operation{
		OperationID: "downloadSelfUpdate",
		Method:      http.MethodPost,
		Path:        "/api/settings/self-update/download",
		Summary:     "Download the release on offer",
		Description: "Downloads the image of the release on offer onto the host, so that an update has nothing left to download. " +
			"The signature of the release is checked first, and the image is pulled by exactly the digest that was signed. No container is changed. " +
			"The request has no body: no version, image or registry can be named. " +
			"202 with the download's job; while one runs, a further request is given that one and nothing is pulled twice. " +
			"The job is read at GET /api/jobs/{jobId} by a signed-in instance admin only. Its one item says in result.phase whether the signature is checked or the image is downloaded, and counts the bytes. " +
			"A job that fails has a code on its item: not_verified, signature_unavailable, offer_changed, no_space, engine_unreachable or the code of a pull, such as image_not_found, rate_limited or registry_unreachable. " +
			"409 shape_unsupported, install_unreadable (Docker did not answer; try again), offer_changed (nothing is on offer), update_in_progress or " + problemSelfUpdateUnavailable + ". 422 validation_failed for a request with a body. " +
			"shape_unsupported means that this install cannot be updated in one click, as capability of GET /api/settings/install says, a swarm node demoted meanwhile included. " +
			"429 " + problemTooManyDownloads + " with a Retry-After header while you already have the most jobs running. 503 updating while changes are held for an update. " +
			"Needs self_update.manage, an instance admin's permission. No API token can call it.",
		Tags:          []string{"settings"},
		DefaultStatus: http.StatusAccepted,
		Middlewares:   huma.Middlewares{refuseBody},
	}, manage, func(ctx context.Context, in *DownloadSelfUpdateInput) (*DownloadSelfUpdateOutput, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		if d.UpdateDownloads == nil {
			return nil, unavailable()
		}
		id, err := d.UpdateDownloads.Download(ctx, driver.DownloadRequest{
			Actor: selfupdatewire.Actor{ID: p.ID, Name: p.Name}, IP: httpx.ClientIP(ctx), UserAgent: in.UserAgent,
		})
		var refused *driver.Refusal
		switch {
		case errors.As(err, &refused):
			return nil, refusedDownload(ctx, d, p, refused, in.UserAgent)
		case errors.Is(err, jobs.ErrTooMany):
			return nil, httpx.TooManyJobs(problemTooManyDownloads, "You already have the most jobs running. Wait for one to finish.")
		case err != nil:
			d.Log.Error("settings request failed", "step", "start a download of a release of TierPlan", "error", err)
			return nil, huma.Error500InternalServerError("internal error")
		}
		return &DownloadSelfUpdateOutput{CacheControl: "no-store", Body: DownloadSelfUpdateBody{JobID: id}}, nil
	})

	httpx.Register(r, huma.Operation{
		OperationID: "cancelSelfUpdateDownload",
		Method:      http.MethodPost,
		Path:        "/api/settings/self-update/download/{jobId}/cancel",
		Summary:     "Cancel a download of a release",
		Description: "Stops the download of a release of TierPlan, whoever started it, and answers with its job as it stands, normally already ended as cancelled. " +
			"A cancel by someone other than the admin who started the download writes an image.pull_cancelled row beside the download's image.pulled row. " +
			"404 " + problemJobNotFound + " for a job that is not a download or is not here: this route ends no other job. " +
			"409 " + problemDownloadFinished + " for a download that has ended, and " + problemSelfUpdateUnavailable + " when the server cannot update itself. " +
			"Needs self_update.manage, an instance admin's permission. No API token can call it.",
		Tags: []string{"settings"},
	}, manage, func(ctx context.Context, in *CancelSelfUpdateDownloadInput) (*CancelSelfUpdateDownloadOutput, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		if d.UpdateDownloads == nil {
			return nil, unavailable()
		}
		job, err := d.UpdateDownloads.CancelDownload(ctx, in.JobID)
		switch {
		case errors.Is(err, jobs.ErrNotFound):
			return nil, jobNotFound()
		case errors.Is(err, jobs.ErrFinished):
			return nil, httpx.Problem(http.StatusConflict, problemDownloadFinished, "This download has already ended.")
		case err != nil:
			d.Log.Error("settings request failed", "step", "cancel a download of a release of TierPlan", "error", err)
			return nil, huma.Error500InternalServerError("internal error")
		}
		auditCancelledDownload(ctx, d, p, job, in.UserAgent)
		answer := jobAnswer(job, job.Owner == stackJobOwner(p), http.StatusOK)
		return &CancelSelfUpdateDownloadOutput{CacheControl: "no-store", Body: answer.Body}, nil
	})
}

// refuseBody refuses a request that sends anything at all: the route takes nothing, and a caller who sends a version or
// an image is told so instead of being given something else.
func refuseBody(ctx huma.Context, next func(huma.Context)) {
	r, w := humachi.Unwrap(ctx)
	if r.Body != nil {
		// An error means the writer cannot set a deadline, as huma ignores.
		_ = ctx.SetReadDeadline(time.Now().Add(humaBodyReadTimeout))
		n, _ := io.ReadFull(r.Body, make([]byte, 1))
		if n > 0 {
			var problem *huma.ErrorModel
			if errors.As(validationProblem("body", "not_allowed"), &problem) {
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(problem.Status)
				_ = json.NewEncoder(w).Encode(problem)
			}
			return
		}
		_ = ctx.SetReadDeadline(time.Time{})
	}
	next(ctx)
}

// refusedDownload records a download that was refused and answers it, as refusedStart does for an update.
func refusedDownload(ctx context.Context, d SettingsDeps, p *rbac.Principal, refused *driver.Refusal, userAgent string) error {
	// The row is written whatever becomes of the request.
	ctx = context.WithoutCancel(ctx)
	entry := audit.Entry{
		Actor: p.AuditActor(), Action: audit.ActionImagePulled, TargetType: imageTargetTyp,
		Result: audit.ResultFailure, Reason: string(refused.Code), IP: httpx.ClientIP(ctx), UserAgent: userAgent,
		Details: map[string]string{"code": string(refused.Code)},
	}
	if d.Releases != nil {
		if target, err := d.Releases.Target(ctx); err != nil {
			d.Log.Warn("cannot tell which release a refused download was of", "error", err)
		} else if target.Version != "" {
			ref := driver.ImageRef(target)
			entry.TargetID, entry.Details["ref"], entry.Details["digest"] = ref, ref, target.Digest
		}
	}
	if err := d.Audit.Record(ctx, entry); err != nil {
		d.Log.Error("settings request failed", "step", "audit a refused download", "error", err)
		return huma.Error500InternalServerError("internal error")
	}
	return httpx.Problem(http.StatusConflict, string(refused.Code), downloadRefusals[refused.Code])
}

// auditCancelledDownload writes a row for a cancel by someone other than who started the download, whose own row names
// the starter (as for a pull, WR-B04).
func auditCancelledDownload(ctx context.Context, d SettingsDeps, p *rbac.Principal, job jobs.Job, userAgent string) {
	if job.Owner == stackJobOwner(p) || d.Audit == nil {
		return
	}
	if err := d.Audit.Record(context.WithoutCancel(ctx), audit.Entry{
		Actor: p.AuditActor(), Action: audit.ActionImagePullCancelled, TargetType: imageTargetTyp, TargetID: job.Meta["ref"],
		Result: audit.ResultSuccess, IP: httpx.ClientIP(ctx), UserAgent: userAgent,
		Details: map[string]string{"ref": job.Meta["ref"], "bulk": job.ID, "started_by": job.Owner},
	}); err != nil {
		// The download is already stopped: the answer says so, and the gap is in the server log.
		d.Log.Error("could not audit a cancelled download", "job", job.ID, "error", err)
	}
}
