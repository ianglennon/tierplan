// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
)

// problemReleaseCheckUnavailable is the 409 of a server that does not check for TierPlan releases
// (D-01).
const problemReleaseCheckUnavailable = "release_check_unavailable"

// ReleaseOfferBody is a release that can be installed.
type ReleaseOfferBody struct {
	Version string `json:"version" doc:"The release, with its v, such as v0.5.0"`
}

// ReleaseStateBody is what the server knows of newer TierPlan releases.
type ReleaseStateBody struct {
	Running           string                     `json:"running" doc:"The running version"`
	UnavailableReason string                     `json:"unavailableReason" doc:"Why this build never checks: not_release for a development, snapshot or edge build and other_source for a build of another source repository; empty when it does check"`
	Offer             Nullable[ReleaseOfferBody] `json:"offer" doc:"The newest release above the running version whose images all exist and verify; null when there is none or nothing was checked yet"`
	LastCheckAt       string                     `json:"lastCheckAt,omitempty" format:"date-time" doc:"When the last check ended; absent when there has been none"`
	LastOkAt          string                     `json:"lastOkAt,omitempty" format:"date-time" doc:"When the last check that did not fail ended; absent when there has been none"`
	LastErrorCode     string                     `json:"lastErrorCode" doc:"Why the last check failed: unexpected_answer; empty when it did not fail"`
	Checking          bool                       `json:"checking" doc:"True while a check is running"`
}

// ReleaseStateOutput wraps ReleaseStateBody for huma.
type ReleaseStateOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         ReleaseStateBody
}

// RegisterReleaseSettings registers GET /api/settings/releases and POST
// /api/settings/releases/check: whether there is a newer TierPlan, and asking again (REL-01,
// REL-03). Both need a global settings permission, which no token ever holds (D-25). With no
// release check in the dependencies the routes are there all the same, so that the document is
// complete, and answer 409.
func RegisterReleaseSettings(r *httpx.Router, d SettingsDeps) {
	unavailable := func() error {
		return httpx.Problem(http.StatusConflict, problemReleaseCheckUnavailable, "This server does not check for TierPlan releases.")
	}
	current := func(ctx context.Context) (*ReleaseStateOutput, error) {
		s, err := d.Releases.State(ctx)
		if err != nil {
			d.Log.Error("release check settings request failed", "step", "read the state", "error", err)
			return nil, huma.Error500InternalServerError("internal error")
		}
		b := ReleaseStateBody{
			Running: s.Running, UnavailableReason: s.Unavailable,
			LastErrorCode: s.LastErrorCode, Checking: s.Checking,
		}
		if s.Offer != "" {
			b.Offer = Some(ReleaseOfferBody{Version: s.Offer})
		}
		if !s.LastCheckAt.IsZero() {
			b.LastCheckAt = s.LastCheckAt.UTC().Format(time.RFC3339Nano)
		}
		if !s.LastOKAt.IsZero() {
			b.LastOkAt = s.LastOKAt.UTC().Format(time.RFC3339Nano)
		}
		return &ReleaseStateOutput{CacheControl: "no-store", Body: b}, nil
	}

	httpx.Register(r, huma.Operation{
		OperationID: "getReleaseState",
		Method:      http.MethodGet,
		Path:        "/api/settings/releases",
		Summary:     "Get what is known of newer TierPlan releases",
		Description: "The release on offer and when the server last looked. " +
			"409 " + problemReleaseCheckUnavailable + " when the server has no release check. Needs settings.read; no API token holds it.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermSettingsRead, Scope: rbac.ScopeGlobal}, func(ctx context.Context, _ *struct{}) (*ReleaseStateOutput, error) {
		if d.Releases == nil {
			return nil, unavailable()
		}
		return current(ctx)
	})

	httpx.Register(r, huma.Operation{
		OperationID:   "checkReleases",
		Method:        http.MethodPost,
		Path:          "/api/settings/releases/check",
		Summary:       "Check for a newer TierPlan release now",
		DefaultStatus: http.StatusAccepted,
		Description: "Starts a check, or joins the one that is running, and answers before it ends: read the state until checking is false. " +
			"409 " + problemReleaseCheckUnavailable + " when this server does not check for releases, because of its build or because the check is off. Needs settings.write; no API token holds it.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermSettingsWrite, Scope: rbac.ScopeGlobal}, func(ctx context.Context, _ *struct{}) (*ReleaseStateOutput, error) {
		if d.Releases == nil {
			return nil, unavailable()
		}
		if err := d.Releases.CheckNow(ctx); err != nil {
			return nil, unavailable()
		}
		return current(ctx)
	})
}
