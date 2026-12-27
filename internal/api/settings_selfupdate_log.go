// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/ianglennon/tierplan/internal/audit"
	"github.com/ianglennon/tierplan/internal/httpx"
	"github.com/ianglennon/tierplan/internal/rbac"
	"github.com/ianglennon/tierplan/internal/selfupdate/outcome"
)

// What an instance admin is told of an update after it has ended (Phase 52, SELF-09): the dismissal of the bell's entry.

// problemUpdateOutcomeChanged is the 409 of a dismissal of an entry that is not the one the bell has now.
const problemUpdateOutcomeChanged = "update_outcome_changed"

// targetUpdateOutcome is the audit target of a dismissal; its ID is the update's.
const targetUpdateOutcome = "update_outcome"

// DismissSelfUpdateOutcomeInput names the update whose notice is dismissed.
type DismissSelfUpdateOutcomeInput struct {
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	Body      struct {
		// UpdateID may be left out as far as the schema goes: the answer to none is the answer to another one.
		UpdateID string `json:"updateId,omitempty" maxLength:"64" doc:"update.updateId of the update_outcome warning that was shown"`
	}
}

// registerSelfUpdateNotice registers POST /api/settings/self-update/dismiss. It needs the permission that starts an
// update, which no token ever holds (D-01, D-63), and asks for no password.
func registerSelfUpdateNotice(r *httpx.Router, d SettingsDeps) {
	internal := func(what string, err error) error {
		d.Log.Error("settings request failed", "step", what, "error", err)
		return huma.Error500InternalServerError("internal error")
	}
	manage := rbac.Requirement{Perm: rbac.PermSelfUpdateManage, Scope: rbac.ScopeGlobal}

	httpx.Register(r, huma.Operation{
		OperationID: "dismissSelfUpdateOutcome",
		Method:      http.MethodPost,
		Path:        "/api/settings/self-update/dismiss",
		Summary:     "Dismiss the notice of how the last update of TierPlan ended",
		Description: "Takes the update_outcome warning out of the bell, for every instance admin and also after a restart; the next outcome is listed again. " +
			"It changes nothing else: GET /api/settings/self-update, the audit log and the job still say how the update ended. " +
			"409 " + problemUpdateOutcomeChanged + " when updateId is not the update of the last outcome, or there is none, and nothing is dismissed; so a page that shows an older entry never takes a newer one away. " +
			"Dismissing the same one again answers 204 too. Audited as warning.acknowledged. Needs self_update.manage, an instance admin; no API token holds it.",
		DefaultStatus: http.StatusNoContent,
		Tags:          []string{"settings"},
	}, manage, func(ctx context.Context, in *DismissSelfUpdateOutcomeInput) (*struct{}, error) {
		p := httpx.PrincipalFrom(ctx)
		if p == nil {
			return nil, httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
		}
		err := outcome.Dismiss(ctx, outcome.Deps{Store: d.Store, Audit: d.Audit}, in.Body.UpdateID, audit.Entry{
			Actor:      p.AuditActor(),
			Action:     audit.ActionWarningAcknowledged,
			TargetType: targetUpdateOutcome,
			TargetID:   in.Body.UpdateID,
			Result:     audit.ResultSuccess,
			IP:         httpx.ClientIP(ctx),
			UserAgent:  in.UserAgent,
		})
		switch {
		case errors.Is(err, outcome.ErrNotLast):
			return nil, httpx.Problem(http.StatusConflict, problemUpdateOutcomeChanged, "That notice is no longer the last one.")
		case err != nil:
			return nil, internal("dismiss the notice of an update", err)
		}
		return nil, nil
	})
}
