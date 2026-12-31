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
	"github.com/ianglennon/tierplan/internal/rollout"
)

// The three decisions about an update that stopped at a failure (Phase 54, FLEET-02, FLEET-03; D-15, D-49, D-50). A
// request names the run, two of them a row of it, and the caller's password. None names what is to run: that is what the
// update recorded.

// problemRolloutMovedOn is the problem type of a decision that comes too late, and the reason it is audited with.
const problemRolloutMovedOn = "rollout_moved_on"

// RolloutEndBody is all a caller says to end a halted update.
type RolloutEndBody struct {
	RunID string `json:"runId" maxLength:"64" doc:"run.id of GET /api/settings/self-update/rollout"`
	// CurrentPassword has no length limit in the schema, so that a refused one is never part of the answer.
	CurrentPassword string `json:"currentPassword" doc:"The caller's own password, asked for again. At most 1024 bytes"`
}

// RolloutPartBody is all a caller says to decide about one failed part.
type RolloutPartBody struct {
	RunID string `json:"runId" maxLength:"64" doc:"run.id of GET /api/settings/self-update/rollout"`
	RowID string `json:"rowId" maxLength:"64" doc:"The id of a failed row. It stands for every row of its part: its environment and its kind"`
	// CurrentPassword has no length limit in the schema, so that a refused one is never part of the answer.
	CurrentPassword string `json:"currentPassword" doc:"The caller's own password, asked for again. At most 1024 bytes"`
}

// RolloutEndInput is the request to end a halted update.
type RolloutEndInput struct {
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	Body      RolloutEndBody
}

// RolloutPartInput is the request to decide about one failed part.
type RolloutPartInput struct {
	// UserAgent is read only to record it in the audit log; it is not part of the contract.
	UserAgent string `header:"User-Agent" hidden:"true"`
	Body      RolloutPartBody
}

// rolloutDecision is one request of the three: the run, the password it came with and what it is audited as.
type rolloutDecision struct {
	action, runID, password, userAgent string
}

// rolloutDecisionRefusals is what every one of the three says of who may send it and of what it answers.
const rolloutDecisionRefusals = " The password is asked for again. 422 validation_failed with current_password_incorrect on body.currentPassword, " +
	"and 429 rate_limited after too many tries, counted with every other password question. " +
	"503 updating while changes are held for an update. Every try is audited, a refused one too. " +
	"204 when it is written. Needs self_update.manage, an instance admin's permission, and a browser session: no API token can call it, so it takes no Idempotency-Key."

// registerSelfUpdateRolloutActions registers POST /api/settings/self-update/rollout/retry, /skip and /end. They need
// the permission that starts an update, which no token ever holds, and ask for the password again, because each one
// starts updates on hosts (D-15).
func registerSelfUpdateRolloutActions(r *httpx.Router, d SettingsDeps) {
	access := d.Access
	if access.Log == nil {
		access.Log = d.Log
	}
	manage := rbac.Requirement{Perm: rbac.PermSelfUpdateManage, Scope: rbac.ScopeGlobal}
	operation := func(id, path, summary, description string) huma.Operation {
		return huma.Operation{
			OperationID:   id,
			Method:        http.MethodPost,
			Path:          "/api/settings/self-update/rollout/" + path,
			Summary:       summary,
			Description:   description + rolloutDecisionRefusals,
			Tags:          []string{"settings"},
			DefaultStatus: http.StatusNoContent,
		}
	}
	// part is the body of the description that try again and skip share.
	const part = "A part is the proxy, the virtual IP or the agents of one environment, all its nodes together, and rowId names any failed row of it. " +
		"409 " + problemRolloutMovedOn + " when the run is not halted or the row is not a failed one of it; nothing is changed."

	httpx.Register(r, operation("retrySelfUpdateRollout", "retry", "Try a failed part of an update again",
		"Queues the failed rows of a part of a halted update for a new attempt. The update goes on once no failed part is left undecided; rows that are done stay done. "+part),
		manage, func(ctx context.Context, in *RolloutPartInput) (*struct{}, error) {
			q := rolloutDecision{audit.ActionRolloutRetried, in.Body.RunID, in.Body.CurrentPassword, in.UserAgent}
			return nil, decideRollout(ctx, d, access, q, func(runs *rollout.Store, by rollout.By) error {
				return runs.Retry(ctx, q.runID, in.Body.RowID, by)
			})
		})

	httpx.Register(r, operation("skipSelfUpdateRollout", "skip", "Skip a failed part of an update and continue",
		"Records the failed rows of a part of a halted update as skipped after a failure and lets the update go on once no failed part is left undecided. "+
			"The part is not tried again in this update: it stays on the version it has until the next update of TierPlan, or until it is updated by hand. "+part),
		manage, func(ctx context.Context, in *RolloutPartInput) (*struct{}, error) {
			q := rolloutDecision{audit.ActionRolloutSkipped, in.Body.RunID, in.Body.CurrentPassword, in.UserAgent}
			return nil, decideRollout(ctx, d, access, q, func(runs *rollout.Store, by rollout.By) error {
				return runs.Skip(ctx, q.runID, in.Body.RowID, by)
			})
		})

	httpx.Register(r, operation("endSelfUpdateRollout", "end", "End a halted update",
		"Ends a halted update, which cannot be taken up again. Everything it held is released, the parts that were skipped after a failure too, "+
			"and what is not updated yet then updates by itself, in no set order and without stopping at a failure; "+
			"agents in environments with automatic updates off stay as they are. "+
			"409 "+problemRolloutMovedOn+" when the run is not halted; nothing is changed."),
		manage, func(ctx context.Context, in *RolloutEndInput) (*struct{}, error) {
			q := rolloutDecision{audit.ActionRolloutEnded, in.Body.RunID, in.Body.CurrentPassword, in.UserAgent}
			return nil, decideRollout(ctx, d, access, q, func(runs *rollout.Store, by rollout.By) error {
				return runs.End(ctx, q.runID, by)
			})
		})
}

// decideRollout checks the password and then does decide, which writes its change and its audit entry together and wakes
// what carries the update on. A decision that is refused or fails is recorded here, and returned as its problem.
func decideRollout(ctx context.Context, d SettingsDeps, access AccessDeps, q rolloutDecision,
	decide func(runs *rollout.Store, by rollout.By) error,
) error {
	p := httpx.PrincipalFrom(ctx)
	if p == nil {
		return httpx.Problem(http.StatusUnauthorized, "", "Sign in to continue.")
	}
	if len(q.password) > maxTokenPassword {
		return validationProblem("body.currentPassword", "too_long")
	}
	// Before anything is read about the run: a session alone decides nothing and learns nothing.
	if err := checkTokenPassword(ctx, access, p, q.password, q.action, q.userAgent, nil); err != nil {
		return err
	}
	runs := rollout.NewStore(d.Store).WithAudit(d.Audit).WithWake(d.RolloutWake)
	err := decide(runs, rollout.By{Actor: p.AuditActor(), IP: httpx.ClientIP(ctx), UserAgent: q.userAgent})
	if err == nil {
		return nil
	}
	reason, answer := problemRolloutMovedOn, httpx.Problem(http.StatusConflict, problemRolloutMovedOn, "This update has moved on. Nothing was changed.")
	if !errors.Is(err, rollout.ErrMovedOn) {
		d.Log.Error("settings request failed", "step", "decide about a halted update", "action", q.action, "error", err)
		reason, answer = reasonInternalError, huma.Error500InternalServerError("internal error")
	}
	// The row is written whatever becomes of the request.
	if err := recordRefusedDecision(context.WithoutCancel(ctx), d, runs, p, q, reason); err != nil {
		d.Log.Error("settings request failed", "step", "audit a refused decision about an update", "action", q.action, "error", err)
		return huma.Error500InternalServerError("internal error")
	}
	return answer
}

// recordRefusedDecision writes the row of a decision that changed nothing, with the release of the run it named when
// there is one.
func recordRefusedDecision(ctx context.Context, d SettingsDeps, runs *rollout.Store, p *rbac.Principal, q rolloutDecision, reason string) error {
	entry := audit.Entry{
		Actor: p.AuditActor(), Action: q.action, TargetType: audit.TargetTypeTierPlan,
		Result: audit.ResultFailure, Reason: reason, IP: httpx.ClientIP(ctx), UserAgent: q.userAgent,
	}
	if run, found, err := runs.RunByID(ctx, nil, q.runID); err != nil {
		d.Log.Warn("cannot tell which release a refused decision about an update was of", "error", err)
	} else if found {
		entry.TargetID, entry.Details = run.ToVersion, map[string]string{"to": run.ToVersion, "update_id": run.UpdateID}
	}
	return d.Audit.Record(ctx, entry)
}
