// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/config"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/release"
)

const (
	// problemReleaseCheckUnavailable is the 409 of a server that does not check for TierPlan releases
	// (D-01).
	problemReleaseCheckUnavailable = "release_check_unavailable"
	// problemReleaseCheckOff is the 409 of a check asked for while the check is off (D-20).
	problemReleaseCheckOff = "release_check_off"
	// problemReleaseCheckLocked is the 409 every write to the switch answers with while
	// TIERPLAN_RELEASE_CHECK fixes it (D-19).
	problemReleaseCheckLocked = "release_check_locked"
)

// ReleaseOfferBody is a release that can be installed.
type ReleaseOfferBody struct {
	Version string `json:"version" doc:"The release, with its v, such as v0.5.0"`
}

// ReleaseBlockedBody is a newer release that is not offered.
type ReleaseBlockedBody struct {
	Version string `json:"version" doc:"The release, with its v, such as v0.5.0"`
	Reason  string `json:"reason" doc:"Why it is not offered: incomplete when not all of its images are published, unverified when a signature of it could not be verified"`
}

// ReleaseStateBody is what the server knows of newer TierPlan releases.
type ReleaseStateBody struct {
	Enabled           bool                         `json:"enabled" doc:"Whether the check for new TierPlan releases is on: TIERPLAN_RELEASE_CHECK when it is set, otherwise the stored choice. While false nothing is contacted and no result of an earlier check is told"`
	StoredEnabled     bool                         `json:"storedEnabled" doc:"The choice kept in the database, which TIERPLAN_RELEASE_CHECK overrides without changing and which comes back when the variable is removed"`
	Locked            bool                         `json:"locked" doc:"True while the TIERPLAN_RELEASE_CHECK environment variable fixes the switch"`
	LockVar           string                       `json:"lockVar,omitempty" doc:"The environment variable that fixes the switch; left out when it is not locked"`
	Running           string                       `json:"running" doc:"The running version"`
	UnavailableReason string                       `json:"unavailableReason" doc:"Why this build never checks: not_release for a development, snapshot or edge build and other_source for a build of another source repository; empty when it does check"`
	Offer             Nullable[ReleaseOfferBody]   `json:"offer" doc:"The newest release above the running version whose images all exist and verify; null when there is none, nothing was checked yet or the check is off"`
	Blocked           Nullable[ReleaseBlockedBody] `json:"blocked" doc:"The highest release above the offer, or above the running version when there is no offer, that the last successful check would not offer; null when there is none, nothing was checked yet or the check is off"`
	LastCheckAt       string                       `json:"lastCheckAt,omitempty" format:"date-time" doc:"When the last check ended; absent when there has been none and while the check is off"`
	LastOkAt          string                       `json:"lastOkAt,omitempty" format:"date-time" doc:"When the last check that did not fail ended; absent when there has been none and while the check is off"`
	LastErrorCode     string                       `json:"lastErrorCode" doc:"Why the last check failed: registry_unreachable, registry_refused, rate_limited, unexpected_answer, trust_root_unavailable or timed_out; empty when it did not fail and while the check is off"`
	Checking          bool                         `json:"checking" doc:"True while a check is running; false while the check is off"`
}

// ReleaseStateOutput wraps ReleaseStateBody for huma.
type ReleaseStateOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         ReleaseStateBody
}

// UpdateReleaseSettingsInput turns the release check on or off.
type UpdateReleaseSettingsInput struct {
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	Body      struct {
		Enabled bool `json:"enabled" required:"true" doc:"True to let the server check for new TierPlan releases, false to have it contact nothing for that"`
	}
}

// RegisterReleaseSettings registers GET and PUT /api/settings/releases and POST
// /api/settings/releases/check: whether there is a newer TierPlan, the switch of the check, and
// asking again (REL-01, REL-02, REL-03). All need a global settings permission, which no token ever
// holds (D-25). With no release check in the dependencies the routes are there all the same, so that
// the document is complete, and answer 409.
func RegisterReleaseSettings(r *httpx.Router, d SettingsDeps) {
	if d.Log == nil {
		d.Log = slog.Default()
	}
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
			Enabled:       d.Instance.ReleaseCheckEnabled(),
			StoredEnabled: d.Instance.ReleaseCheckStored(),
			Locked:        d.Instance.ReleaseCheckLocked(),
			Running:       s.Running, UnavailableReason: s.Unavailable,
			LastErrorCode: s.LastErrorCode, Checking: s.Checking,
		}
		if b.Locked {
			b.LockVar = config.EnvReleaseCheck
		}
		if s.Offer != "" {
			b.Offer = Some(ReleaseOfferBody{Version: s.Offer})
		}
		if s.Blocked.Version != "" {
			b.Blocked = Some(ReleaseBlockedBody{Version: s.Blocked.Version, Reason: s.Blocked.Reason})
		}
		if !s.LastCheckAt.IsZero() {
			b.LastCheckAt = s.LastCheckAt.UTC().Format(time.RFC3339Nano)
		}
		if !s.LastOKAt.IsZero() {
			b.LastOkAt = s.LastOKAt.UTC().Format(time.RFC3339Nano)
		}
		return &ReleaseStateOutput{CacheControl: "no-store", Body: b}, nil
	}

	// The stored value and the cache must change together, one writer at a time.
	var mu sync.Mutex

	httpx.Register(r, huma.Operation{
		OperationID: "getReleaseState",
		Method:      http.MethodGet,
		Path:        "/api/settings/releases",
		Summary:     "Get what is known of newer TierPlan releases",
		Description: "The release on offer, when the server last looked, and the switch of the check: enabled is whether it is on, storedEnabled the choice in the database, which " +
			config.EnvReleaseCheck + " overrides without changing, locked whether that variable fixes the switch and lockVar its name. " +
			"While the check is off the answer holds no result of an earlier check. " +
			"409 " + problemReleaseCheckUnavailable + " when the server has no release check. Needs settings.read; no API token holds it.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermSettingsRead, Scope: rbac.ScopeGlobal}, func(ctx context.Context, _ *struct{}) (*ReleaseStateOutput, error) {
		if d.Releases == nil {
			return nil, unavailable()
		}
		return current(ctx)
	})

	httpx.Register(r, huma.Operation{
		OperationID: "updateReleaseSettings",
		Method:      http.MethodPut,
		Path:        "/api/settings/releases",
		Summary:     "Turn the check for new TierPlan releases on or off",
		Description: "While off, the server contacts nothing to look for releases of itself, a check that is running stops at its next request and stores nothing, and no result of an earlier check is told. " +
			"The image update checks are not affected. Takes effect at once. A request for the value already stored answers 200 and is not audited. " +
			"Each change is audited as settings.updated with release_check_from and release_check_to (on or off). " +
			"While " + config.EnvReleaseCheck + " fixes the switch every write is refused with 409 " + problemReleaseCheckLocked +
			", the fixed value included, and nothing is stored or audited. " +
			"409 " + problemReleaseCheckUnavailable + " when the server has no release check. Needs settings.write; no API token holds it.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermSettingsWrite, Scope: rbac.ScopeGlobal}, func(ctx context.Context, in *UpdateReleaseSettingsInput) (*ReleaseStateOutput, error) {
		if d.Releases == nil {
			return nil, unavailable()
		}
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		fail := func(what string, err error) error {
			d.Log.Error("release check settings request failed", "step", what, "error", err)
			return huma.Error500InternalServerError("internal error")
		}
		mu.Lock()
		defer mu.Unlock()

		// Before any comparison, store or audit: the lock refuses every write, the fixed value
		// included, like the write tokens switch.
		if d.Instance.ReleaseCheckLocked() {
			return nil, httpx.Problem(http.StatusConflict, problemReleaseCheckLocked, "Set by the "+config.EnvReleaseCheck+" environment variable.")
		}
		before := d.Instance.ReleaseCheckStored()
		if in.Body.Enabled == before {
			return current(ctx)
		}
		tx, err := d.Store.Write.BeginTx(ctx, nil)
		if err != nil {
			return nil, fail("begin", err)
		}
		defer func() { _ = tx.Rollback() }() // a no-op once committed
		if err := d.Instance.SetReleaseCheck(ctx, tx, d.Store.Q, in.Body.Enabled); err != nil {
			return nil, fail("store the switch", err)
		}
		if err := d.Audit.RecordTx(ctx, tx, audit.Entry{
			Actor: p.AuditActor(), Action: audit.ActionSettingsUpdated, TargetType: targetSettings, TargetID: targetSettings,
			Result: audit.ResultSuccess, IP: httpx.ClientIP(ctx), UserAgent: in.UserAgent,
			Details: map[string]string{"release_check_from": onOff(before), "release_check_to": onOff(in.Body.Enabled)},
		}); err != nil {
			return nil, fail("audit the switch", err)
		}
		if err := tx.Commit(); err != nil {
			return nil, fail("commit", err)
		}
		d.Instance.ApplyReleaseCheck(in.Body.Enabled)
		return current(ctx)
	})

	httpx.Register(r, huma.Operation{
		OperationID:   "checkReleases",
		Method:        http.MethodPost,
		Path:          "/api/settings/releases/check",
		Summary:       "Check for a newer TierPlan release now",
		DefaultStatus: http.StatusAccepted,
		Description: "Starts a check, or joins the one that is running, and answers before it ends: read the state until checking is false. " +
			"409 " + problemReleaseCheckUnavailable + " when this server does not check for releases because of its build, and 409 " + problemReleaseCheckOff + " while the check is off. Needs settings.write; no API token holds it.",
		Tags: []string{"settings"},
	}, rbac.Requirement{Perm: rbac.PermSettingsWrite, Scope: rbac.ScopeGlobal}, func(ctx context.Context, _ *struct{}) (*ReleaseStateOutput, error) {
		if d.Releases == nil {
			return nil, unavailable()
		}
		if _, _, err := d.Releases.CheckNow(ctx); errors.Is(err, release.ErrOff) {
			return nil, httpx.Problem(http.StatusConflict, problemReleaseCheckOff, "The check for new TierPlan releases is off.")
		} else if err != nil {
			return nil, unavailable()
		}
		return current(ctx)
	})
}
